package frigate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Booyaka101/frigate-recap/internal/config"
)

const (
	PageSize                  = 500
	MaxPages                  = 40
	ClipTemplate              = "/api/events/{event_id}/clip.mp4"
	ReviewClipTemplate        = "/api/{camera}/start/{start_ts}/end/{end_ts}/clip.mp4"
	SnapshotTemplate          = "/api/events/{event_id}/snapshot.jpg"
	RecordingSnapshotTemplate = "/api/{camera}/recordings/{frame_time}/snapshot.jpg"
)

var openAPICandidates = []string{"/api/openapi.json", "/openapi.json"}

// ClientOptions configures Frigate HTTP authentication, TLS, and logging.
type ClientOptions struct {
	APIKey      string
	BearerToken string
	Username    string
	Password    string
	CACert      string
	InsecureTLS bool
	HTTP        *http.Client
	Log         func(string)
}

// Client talks to Frigate's REST API with retries, cookie login, and OpenAPI route discovery.
type Client struct {
	BaseURL     string
	APIKey      string
	BearerToken string
	Username    string
	Password    string
	HTTP        *http.Client
	Attempts    int
	Sleep       func(context.Context, time.Duration) error
	Log         func(string)

	// Lock ordering: always acquire mu before authMu when both are needed.
	mu                        sync.Mutex
	openAPIPaths              map[string]any
	openAPIProbed             bool
	clipTemplate              string
	reviewClipTemplate        string
	reviewIDClipTemplate      string
	reviewIDProbed            bool
	snapshotTemplate          string
	recordingSnapshotTemplate string

	authMu   sync.Mutex
	authGen  uint64
	loggedIn bool
}

// NewClient constructs a Frigate HTTP client with standard timeouts, cookie jar, and retries.
func NewClient(baseURL, apiKey, bearerToken string) *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		APIKey:      apiKey,
		BearerToken: bearerToken,
		HTTP:        &http.Client{Timeout: 30 * time.Second, Jar: jar},
		Attempts:    config.DefaultRetryAttempts,
		Sleep:       config.SleepWithContext,
	}
}

// NewClientWithOptions constructs a Frigate HTTP client with optional /api/login cookie auth and TLS settings.
func NewClientWithOptions(baseURL string, opts ClientOptions) (*Client, error) {
	if (opts.Username == "") != (opts.Password == "") {
		return nil, fmt.Errorf("Frigate username and password must be set together")
	}
	httpClient := opts.HTTP
	if httpClient == nil {
		tlsCfg, err := config.BuildTLSConfig(opts.CACert, opts.InsecureTLS, "")
		if err != nil {
			return nil, err
		}
		httpClient = &http.Client{Timeout: 30 * time.Second}
		if tlsCfg != nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.TLSClientConfig = tlsCfg
			httpClient.Transport = tr
		}
	}
	if httpClient.Jar == nil {
		jar, _ := cookiejar.New(nil)
		httpClient.Jar = jar
	}
	return &Client{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		APIKey:      opts.APIKey,
		BearerToken: opts.BearerToken,
		Username:    opts.Username,
		Password:    opts.Password,
		HTTP:        httpClient,
		Attempts:    config.DefaultRetryAttempts,
		Sleep:       config.SleepWithContext,
		Log:         opts.Log,
	}, nil
}

func (c *Client) attempts() int {
	if c.Attempts < 1 {
		return 1
	}
	return c.Attempts
}

func (c *Client) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	return config.SleepWithContext(ctx, d)
}

func (c *Client) newRequest(ctx context.Context, rawPath string, params url.Values) (*http.Request, error) {
	full := c.BaseURL + rawPath
	if len(params) > 0 {
		full += "?" + params.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		req.Header.Set("x-api-key", c.APIKey)
	}
	if c.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.BearerToken)
	}
	return req, nil
}

func (c *Client) hasCredentials() bool {
	return c.Username != "" && c.Password != ""
}

func (c *Client) currentAuthGen() uint64 {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	return c.authGen
}

func (c *Client) redactError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	var pairs []string
	redactedBase := config.RedactBaseURL(c.BaseURL)
	if c.BaseURL != "" && redactedBase != "" && redactedBase != c.BaseURL {
		pairs = append(pairs, c.BaseURL, redactedBase)
	}
	if u, parseErr := url.Parse(c.BaseURL); parseErr == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok && pw != "" {
			pairs = append(pairs, pw, "[REDACTED]")
		}
		if user := u.User.Username(); user != "" {
			pairs = append(pairs, user, "[REDACTED]")
		}
	}
	for _, secret := range []string{c.Password, c.BearerToken, c.APIKey} {
		if secret != "" {
			pairs = append(pairs, secret, "[REDACTED]")
		}
	}
	if len(pairs) > 0 {
		msg = strings.NewReplacer(pairs...).Replace(msg)
	}
	return msg
}

// ensureJar attaches a CookieJar if a caller swapped Client.HTTP after construction.
func (c *Client) ensureJar() {
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if c.HTTP != nil && c.HTTP.Jar == nil {
		jar, _ := cookiejar.New(nil)
		c.HTTP.Jar = jar
	}
}

func (c *Client) login(ctx context.Context, failedGen uint64, force bool) error {
	if !c.hasCredentials() {
		return nil
	}
	c.ensureJar()
	c.authMu.Lock()
	defer c.authMu.Unlock()
	if force {
		if c.authGen != failedGen {
			return nil
		}
	} else if c.loggedIn {
		return nil
	}
	payload, err := json.Marshal(map[string]string{
		"user":     c.Username,
		"password": c.Password,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/login", bytes.NewReader(payload))
	if err != nil {
		return &Error{Kind: ErrUnreachable, Message: fmt.Sprintf("unreachable API: %s", c.redactError(err))}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &Error{Kind: ErrUnreachable, Message: fmt.Sprintf("unreachable API: %s", c.redactError(err))}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	status := resp.StatusCode
	_ = resp.Body.Close()
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return &Error{Kind: ErrAuth, Message: fmt.Sprintf("auth failed: HTTP %d", status)}
	}
	if status < 200 || status >= 300 {
		return &Error{Kind: ErrAPI, Message: fmt.Sprintf("login failed: HTTP %d", status)}
	}
	c.loggedIn = true
	c.authGen++
	return nil
}

func (c *Client) doAuthedRequest(ctx context.Context, rawPath string, params url.Values, headers map[string]string) (*http.Response, error) {
	if err := c.login(ctx, 0, false); err != nil {
		return nil, err
	}
	reauthed := false
	for {
		gen := c.currentAuthGen()
		req, err := c.newRequest(ctx, rawPath, params)
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && c.hasCredentials() && !reauthed {
			_ = resp.Body.Close()
			reauthed = true
			if err := c.login(ctx, gen, true); err != nil {
				return nil, err
			}
			continue
		}
		return resp, nil
	}
}

func (c *Client) fetchOpenAPIPathsLocked(ctx context.Context) (map[string]any, bool, error) {
	if c.openAPIProbed {
		return c.openAPIPaths, true, nil
	}
	definitive := true
	for _, candidate := range openAPICandidates {
		resp, err := c.doAuthedRequest(ctx, candidate, nil, nil)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			var fe *Error
			if errors.As(err, &fe) {
				return nil, false, fe
			}
			definitive = false
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		ct := resp.Header.Get("Content-Type")
		status := resp.StatusCode
		_ = resp.Body.Close()
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return nil, false, &Error{Kind: ErrAuth, Message: fmt.Sprintf("auth failed: HTTP %d", status)}
		}
		if readErr != nil || status == http.StatusTooManyRequests || status >= 500 {
			definitive = false
			continue
		}
		if status != http.StatusOK || !strings.Contains(ct, "json") {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(body, &doc) != nil {
			continue
		}
		if paths, ok := doc["paths"].(map[string]any); ok {
			c.openAPIPaths = paths
			c.openAPIProbed = true
			return paths, true, nil
		}
	}
	if definitive {
		c.openAPIPaths = map[string]any{}
		c.openAPIProbed = true
		return c.openAPIPaths, true, nil
	}
	return map[string]any{}, false, nil
}

func (c *Client) resolveTemplateLocked(ctx context.Context, match func(string) bool, fallback string, transform func(string) string) (string, bool, error) {
	paths, cacheable, err := c.fetchOpenAPIPathsLocked(ctx)
	if err != nil {
		return fallback, false, err
	}
	keys := make([]string, 0, len(paths))
	for p := range paths {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	for _, p := range keys {
		if match(p) {
			resolved := p
			if !strings.HasPrefix(resolved, "/api/") {
				resolved = "/api" + resolved
			}
			if transform != nil {
				return transform(resolved), cacheable, nil
			}
			return resolved, cacheable, nil
		}
	}
	return fallback, cacheable, nil
}

func (c *Client) reviewIDTemplate(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.reviewIDProbed {
		tmpl, cacheable, err := c.resolveTemplateLocked(
			ctx,
			func(p string) bool {
				return strings.HasSuffix(p, "/clip.mp4") &&
					strings.Contains(p, "/review/") &&
					(strings.Contains(p, "{review_id}") || strings.Contains(p, "{id}")) &&
					strings.Count(p, "{") == 1 && strings.Count(p, "}") == 1
			},
			"",
			func(p string) string { return strings.ReplaceAll(p, "{id}", "{review_id}") },
		)
		if err != nil {
			return "", err
		}
		if cacheable {
			c.reviewIDProbed = true
			c.reviewIDClipTemplate = tmpl
		}
		return tmpl, nil
	}
	return c.reviewIDClipTemplate, nil
}

func (c *Client) cachedTemplate(ctx context.Context, slot *string, match func(string) bool, fallback string, transform func(string) string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if *slot == "" {
		tmpl, cacheable, err := c.resolveTemplateLocked(ctx, match, fallback, transform)
		if err != nil {
			return fallback, err
		}
		if cacheable {
			*slot = tmpl
		}
		return tmpl, nil
	}
	return *slot, nil
}

func (c *Client) eventIDTemplateURL(ctx context.Context, slot *string, suffix, fallback, eventID string) (string, error) {
	tmpl, err := c.cachedTemplate(
		ctx,
		slot,
		func(p string) bool { return strings.HasSuffix(p, suffix) && strings.Contains(p, "{event_id}") },
		fallback,
		nil,
	)
	return strings.ReplaceAll(tmpl, "{event_id}", quotePathSeg(eventID)), err
}

func (c *Client) clipURL(ctx context.Context, eventID string) (string, error) {
	return c.eventIDTemplateURL(ctx, &c.clipTemplate, "/clip.mp4", ClipTemplate, eventID)
}

// ClipURL resolves the event clip route via OpenAPI with a static fallback.
func (c *Client) ClipURL(ctx context.Context, eventID string) string {
	u, _ := c.clipURL(ctx, eventID)
	return u
}

func (c *Client) reviewClipURL(ctx context.Context, camera string, startTS, endTS float64, reviewID string) (string, error) {
	if reviewID != "" {
		byID, err := c.reviewIDTemplate(ctx)
		if err != nil {
			return "", err
		}
		if byID != "" {
			return strings.ReplaceAll(byID, "{review_id}", quotePathSeg(reviewID)), nil
		}
	}
	tmpl, err := c.cachedTemplate(
		ctx,
		&c.reviewClipTemplate,
		func(p string) bool {
			return strings.HasSuffix(p, "/clip.mp4") &&
				(strings.Contains(p, "{camera}") || strings.Contains(p, "{camera_name}")) &&
				strings.Contains(p, "{start_ts}") && strings.Contains(p, "{end_ts}")
		},
		ReviewClipTemplate,
		func(p string) string { return strings.ReplaceAll(p, "{camera_name}", "{camera}") },
	)
	r := strings.NewReplacer(
		"{camera}", quotePathSeg(camera),
		"{start_ts}", FormatTS(startTS),
		"{end_ts}", FormatTS(endTS),
	)
	return r.Replace(tmpl), err
}

// ReviewClipURL resolves a review clip route, preferring Frigate 0.18's review-ID endpoint when advertised.
func (c *Client) ReviewClipURL(ctx context.Context, camera string, startTS, endTS float64, reviewID string) string {
	u, _ := c.reviewClipURL(ctx, camera, startTS, endTS, reviewID)
	return u
}

func (c *Client) eventClipURL(ctx context.Context, event RecapEvent) (string, error) {
	if event.Source == "review" && event.EndTime != nil {
		return c.reviewClipURL(ctx, event.Camera, event.StartTime, *event.EndTime, event.ID)
	}
	return c.clipURL(ctx, event.ID)
}

// EventClipURL returns the appropriate clip URL for a legacy event or review item.
func (c *Client) EventClipURL(ctx context.Context, event RecapEvent) string {
	u, _ := c.eventClipURL(ctx, event)
	return u
}

func (c *Client) snapshotURL(ctx context.Context, eventID string) (string, error) {
	return c.eventIDTemplateURL(ctx, &c.snapshotTemplate, "/snapshot.jpg", SnapshotTemplate, eventID)
}

// SnapshotURL resolves an event snapshot JPEG route.
func (c *Client) SnapshotURL(ctx context.Context, eventID string) string {
	u, _ := c.snapshotURL(ctx, eventID)
	return u
}

func (c *Client) recordingSnapshotURL(ctx context.Context, camera string, frameTime float64) (string, error) {
	tmpl, err := c.cachedTemplate(
		ctx,
		&c.recordingSnapshotTemplate,
		func(p string) bool {
			return strings.Contains(p, "/recordings/") &&
				(strings.Contains(p, "{camera}") || strings.Contains(p, "{camera_name}")) &&
				strings.Contains(p, "{frame_time}") && strings.Contains(p, "snapshot")
		},
		RecordingSnapshotTemplate,
		func(p string) string {
			return strings.NewReplacer(
				"{camera_name}", "{camera}",
				"{format}", "jpg",
				"{extension}", "jpg",
			).Replace(p)
		},
	)
	return strings.NewReplacer(
		"{camera}", quotePathSeg(camera),
		"{frame_time}", FormatTS(frameTime),
	).Replace(tmpl), err
}

// RecordingSnapshotURL resolves a camera recording-frame snapshot route.
func (c *Client) RecordingSnapshotURL(ctx context.Context, camera string, frameTime float64) string {
	u, _ := c.recordingSnapshotURL(ctx, camera, frameTime)
	return u
}

func (c *Client) eventSnapshotURL(ctx context.Context, event RecapEvent) (string, error) {
	if event.Source == "review" {
		if event.DetectionID != "" {
			return c.snapshotURL(ctx, event.DetectionID)
		}
		return c.recordingSnapshotURL(ctx, event.Camera, event.StartTime)
	}
	return c.snapshotURL(ctx, event.ID)
}

// EventSnapshotURL returns the snapshot URL for either a legacy event or review item.
func (c *Client) EventSnapshotURL(ctx context.Context, event RecapEvent) string {
	u, _ := c.eventSnapshotURL(ctx, event)
	return u
}

func (c *Client) doWithRetry(
	ctx context.Context,
	rawPath string,
	params url.Values,
	headers map[string]string,
	stopOn4xx bool,
	handle func(*http.Response) (bool, error),
) error {
	var lastErr error
	var nextDelay float64
	hasNextDelay := false
	maxAttempts := c.attempts()

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			wait := time.Duration(config.DefaultRetryBackoffSecond * float64(attempt) * float64(time.Second))
			if hasNextDelay {
				wait = time.Duration(nextDelay * float64(time.Second))
			}
			if err := c.sleep(ctx, wait); err != nil {
				return err
			}
		}
		hasNextDelay = false

		resp, err := c.doAuthedRequest(ctx, rawPath, params, headers)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var fe *Error
			if errors.As(err, &fe) {
				return fe
			}
			lastErr = err
			continue
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			_ = resp.Body.Close()
			return &Error{Kind: ErrAuth, Message: fmt.Sprintf("auth failed: HTTP %d", resp.StatusCode)}
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			_ = resp.Body.Close()
			lastErr = &Error{Kind: ErrAPI, Message: fmt.Sprintf("HTTP %d from %s", resp.StatusCode, rawPath)}
			if attempt+1 < maxAttempts {
				if d, ok := config.ParseRetryAfter(resp.Header.Get("Retry-After"), 30); ok {
					nextDelay = d
					hasNextDelay = true
				}
			}
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			if stopOn4xx {
				return &Error{Kind: ErrAPI, Message: fmt.Sprintf("HTTP %d from %s", resp.StatusCode, rawPath)}
			}
			return &Error{Kind: ErrAPI, Message: fmt.Sprintf("HTTP %d", resp.StatusCode)}
		}

		retry, err := handle(resp)
		_ = resp.Body.Close()
		if !retry {
			return err
		}
		lastErr = err
	}
	var fe *Error
	if errors.As(lastErr, &fe) {
		return fe
	}
	return &Error{Kind: ErrUnreachable, Message: fmt.Sprintf("unreachable API: %s", c.redactError(lastErr))}
}

func (c *Client) getJSON(ctx context.Context, rawPath string, params url.Values) (any, error) {
	var parsed any
	err := c.doWithRetry(ctx, rawPath, params, nil, true, func(resp *http.Response) (bool, error) {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return true, err
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			ct := resp.Header.Get("Content-Type")
			if ct == "" {
				ct = "no content-type"
			}
			return false, &Error{Kind: ErrAPI, Message: fmt.Sprintf("unexpected response from %s: not JSON (%s)", rawPath, ct)}
		}
		return false, nil
	})
	return parsed, err
}

func (c *Client) paginate(
	ctx context.Context,
	rawPath string,
	buildParams func(int, float64) url.Values,
	initialOffset int,
	initialBefore float64,
	advance func(int, float64, []any, []map[string]any) (int, float64, bool),
	onNoFresh func([]any, []map[string]any) string,
	noun string,
) ([]map[string]any, string, error) {
	var items []map[string]any
	seen := map[string]struct{}{}
	offset := initialOffset
	before := initialBefore
	note := ""

	for pageNum := 0; pageNum < MaxPages; pageNum++ {
		raw, err := c.getJSON(ctx, rawPath, buildParams(offset, before))
		if err != nil {
			return nil, "", err
		}
		page, ok := raw.([]any)
		if !ok {
			return nil, "", &Error{Kind: ErrAPI, Message: fmt.Sprintf("unexpected %s response: expected a JSON array", rawPath)}
		}
		if len(page) == 0 {
			return items, note, nil
		}
		var fresh []map[string]any
		for _, elem := range page {
			obj, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			id := fmt.Sprint(orDefault(obj["id"], ""))
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			fresh = append(fresh, obj)
		}
		items = append(items, fresh...)
		if len(fresh) == 0 {
			return items, onNoFresh(page, items), nil
		}
		var more bool
		offset, before, more = advance(offset, before, page, fresh)
		if !more {
			return items, note, nil
		}
	}
	return items, fmt.Sprintf("stopped after %d pages (%d %s)", MaxPages, len(items), noun), nil
}

// Events fetches legacy /api/events items with start_time in (after, before).
func (c *Client) Events(ctx context.Context, after, before float64, camera string, labels []string, zone string, minScore *float64) ([]map[string]any, string, error) {
	base := url.Values{}
	base.Set("after", fmt.Sprintf("%.3f", after))
	base.Set("before", fmt.Sprintf("%.3f", before))
	if camera != "" {
		base.Set("camera", camera)
	}
	if len(labels) > 0 {
		base.Set("label", strings.Join(labels, ","))
	}
	if zone != "" {
		base.Set("zone", zone)
	}
	if minScore != nil {
		base.Set("min_score", config.FormatCompactFloat(*minScore))
	}
	return c.paginate(
		ctx,
		"/api/events",
		func(offset int, _ float64) url.Values {
			p := cloneValues(base)
			p.Set("limit", strconv.Itoa(PageSize))
			p.Set("offset", strconv.Itoa(offset))
			return p
		},
		0, 0,
		func(offset int, _ float64, page []any, _ []map[string]any) (int, float64, bool) {
			return offset + len(page), 0, true
		},
		func(_ []any, items []map[string]any) string {
			return fmt.Sprintf("server ignored offset paging; results capped at %d events", len(items))
		},
		"events",
	)
}

// Reviews fetches /api/review items with start_time in (after, before).
func (c *Client) Reviews(ctx context.Context, after, before float64, camera string, labels []string, severity string) ([]map[string]any, string, error) {
	base := url.Values{}
	base.Set("after", fmt.Sprintf("%.3f", after))
	if camera != "" {
		base.Set("cameras", camera)
	}
	if len(labels) > 0 {
		base.Set("labels", strings.Join(labels, ","))
	}
	if severity != "" && severity != "all" {
		base.Set("severity", severity)
	}
	return c.paginate(
		ctx,
		"/api/review",
		func(_ int, curBefore float64) url.Values {
			p := cloneValues(base)
			formatted := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.6f", curBefore), "0"), ".")
			if !strings.Contains(formatted, ".") {
				formatted += ".000"
			}
			p.Set("before", formatted)
			p.Set("limit", strconv.Itoa(PageSize))
			return p
		},
		0, before,
		func(_ int, curBefore float64, _ []any, fresh []map[string]any) (int, float64, bool) {
			found := false
			var oldest float64
			for _, raw := range fresh {
				if raw["start_time"] == nil {
					continue
				}
				t, ok := config.AsFloat(raw["start_time"])
				if !ok {
					continue
				}
				if !found || t < oldest {
					oldest = t
					found = true
				}
			}
			if !found || oldest <= after || oldest >= curBefore {
				return 0, 0, false
			}
			return 0, oldest, true
		},
		func(page []any, items []map[string]any) string {
			if len(page) >= PageSize {
				return fmt.Sprintf("server ignored before paging; results capped at %d review items", len(items))
			}
			return ""
		},
		"review items",
	)
}

// EventSummary fetches /api/events/summary rows.
func (c *Client) EventSummary(ctx context.Context, timezone string) ([]map[string]any, error) {
	var params url.Values
	if timezone != "" {
		params = url.Values{"timezone": {timezone}}
	}
	raw, err := c.getJSON(ctx, "/api/events/summary", params)
	if err != nil {
		return nil, err
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, &Error{Kind: ErrAPI, Message: "unexpected /api/events/summary response: expected a JSON array"}
	}
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out, nil
}

func (c *Client) downloadURL(ctx context.Context, rawURL, destPath string) (bool, error) {
	// identity: the Content-Length short-read check compares raw bytes.
	headers := map[string]string{"Accept-Encoding": "identity"}
	err := c.doWithRetry(ctx, rawURL, nil, headers, false, func(resp *http.Response) (bool, error) {
		f, err := os.Create(destPath)
		if err != nil {
			return false, err
		}
		written, copyErr := io.Copy(f, resp.Body)
		closeErr := f.Close()
		if copyErr != nil {
			_ = os.Remove(destPath)
			return true, copyErr
		}
		if closeErr != nil {
			_ = os.Remove(destPath)
			return false, closeErr
		}
		declared := strings.TrimSpace(resp.Header.Get("Content-Length"))
		if declared != "" && isAllDigits(declared) {
			want, err := strconv.ParseInt(declared, 10, 64)
			if err == nil && written != want {
				_ = os.Remove(destPath)
				return true, &Error{Kind: ErrAPI, Message: fmt.Sprintf("short read: got %d of %s bytes", written, declared)}
			}
		}
		return false, nil
	})
	if err == nil {
		return true, nil
	}
	var fe *Error
	if errors.As(err, &fe) && fe.Kind == ErrAuth {
		return false, err
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if c.Log != nil {
		c.Log(fmt.Sprintf("download failed for %s: %s", rawURL, c.redactError(err)))
	}
	return false, nil
}

func quotePathSeg(s string) string {
	// Match Python urllib.parse.quote(s, safe="") so ':' and spaces encode uniformly.
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func cloneValues(src url.Values) url.Values {
	dst := make(url.Values, len(src)+2)
	for k, v := range src {
		dst[k] = append([]string(nil), v...)
	}
	return dst
}

// DownloadEventClip downloads the clip for either a legacy event or review item.
func (c *Client) DownloadEventClip(ctx context.Context, event RecapEvent, destPath string) (bool, error) {
	u, err := c.eventClipURL(ctx, event)
	if err != nil {
		return false, err
	}
	return c.downloadURL(ctx, u, destPath)
}

// DownloadEventSnapshot downloads the snapshot image for Ken Burns fallback.
func (c *Client) DownloadEventSnapshot(ctx context.Context, event RecapEvent, destPath string) (bool, error) {
	u, err := c.eventSnapshotURL(ctx, event)
	if err != nil {
		return false, err
	}
	return c.downloadURL(ctx, u, destPath)
}
