package frigate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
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

// Client talks to Frigate's REST API with retries and OpenAPI route discovery.
type Client struct {
	BaseURL     string
	APIKey      string
	BearerToken string
	HTTP        *http.Client
	Attempts    int
	Sleep       func(context.Context, time.Duration) error

	mu                        sync.Mutex
	openAPIPaths              map[string]any
	openAPIProbed             bool
	clipTemplate              string
	reviewClipTemplate        string
	reviewIDClipTemplate      string
	reviewIDProbed            bool
	snapshotTemplate          string
	recordingSnapshotTemplate string
}

// NewClient constructs a Frigate HTTP client with standard timeouts and retries.
func NewClient(baseURL, apiKey, bearerToken string) *Client {
	return &Client{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		APIKey:      apiKey,
		BearerToken: bearerToken,
		HTTP:        &http.Client{Timeout: 30 * time.Second},
		Attempts:    config.DefaultRetryAttempts,
		Sleep:       config.SleepWithContext,
	}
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

func (c *Client) fetchOpenAPIPathsLocked(ctx context.Context) map[string]any {
	if c.openAPIProbed {
		return c.openAPIPaths
	}
	c.openAPIProbed = true
	c.openAPIPaths = map[string]any{}
	for _, candidate := range openAPICandidates {
		req, err := c.newRequest(ctx, candidate, nil)
		if err != nil {
			continue
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		ct := resp.Header.Get("Content-Type")
		status := resp.StatusCode
		_ = resp.Body.Close()
		if readErr != nil || status != http.StatusOK || !strings.Contains(ct, "json") {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(body, &doc) != nil {
			continue
		}
		if paths, ok := doc["paths"].(map[string]any); ok {
			c.openAPIPaths = paths
			return paths
		}
	}
	return c.openAPIPaths
}

func (c *Client) resolveTemplateLocked(ctx context.Context, match func(string) bool, fallback string, transform func(string) string) string {
	for p := range c.fetchOpenAPIPathsLocked(ctx) {
		if match(p) {
			resolved := p
			if !strings.HasPrefix(resolved, "/api/") {
				resolved = "/api" + resolved
			}
			if transform != nil {
				return transform(resolved)
			}
			return resolved
		}
	}
	return fallback
}

func (c *Client) reviewIDTemplate(ctx context.Context) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.reviewIDProbed {
		c.reviewIDProbed = true
		c.reviewIDClipTemplate = c.resolveTemplateLocked(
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
	}
	return c.reviewIDClipTemplate
}

// ClipURL resolves the event clip route via OpenAPI with a static fallback.
func (c *Client) ClipURL(ctx context.Context, eventID string) string {
	c.mu.Lock()
	if c.clipTemplate == "" {
		c.clipTemplate = c.resolveTemplateLocked(
			ctx,
			func(p string) bool { return strings.HasSuffix(p, "/clip.mp4") && strings.Contains(p, "{event_id}") },
			ClipTemplate,
			nil,
		)
	}
	tmpl := c.clipTemplate
	c.mu.Unlock()
	return strings.ReplaceAll(tmpl, "{event_id}", quotePathSeg(eventID))
}

// ReviewClipURL resolves a review clip route, preferring Frigate 0.18's review-ID endpoint when advertised.
func (c *Client) ReviewClipURL(ctx context.Context, camera string, startTS, endTS float64, reviewID string) string {
	if reviewID != "" {
		if byID := c.reviewIDTemplate(ctx); byID != "" {
			return strings.ReplaceAll(byID, "{review_id}", quotePathSeg(reviewID))
		}
	}
	c.mu.Lock()
	if c.reviewClipTemplate == "" {
		c.reviewClipTemplate = c.resolveTemplateLocked(
			ctx,
			func(p string) bool {
				return strings.HasSuffix(p, "/clip.mp4") &&
					(strings.Contains(p, "{camera}") || strings.Contains(p, "{camera_name}")) &&
					strings.Contains(p, "{start_ts}") && strings.Contains(p, "{end_ts}")
			},
			ReviewClipTemplate,
			func(p string) string { return strings.ReplaceAll(p, "{camera_name}", "{camera}") },
		)
	}
	tmpl := c.reviewClipTemplate
	c.mu.Unlock()
	r := strings.NewReplacer(
		"{camera}", quotePathSeg(camera),
		"{start_ts}", FormatTS(startTS),
		"{end_ts}", FormatTS(endTS),
	)
	return r.Replace(tmpl)
}

// EventClipURL returns the appropriate clip URL for a legacy event or review item.
func (c *Client) EventClipURL(ctx context.Context, event RecapEvent) string {
	if event.Source == "review" && event.EndTime != nil {
		return c.ReviewClipURL(ctx, event.Camera, event.StartTime, *event.EndTime, event.ID)
	}
	return c.ClipURL(ctx, event.ID)
}

// SnapshotURL resolves an event snapshot JPEG route.
func (c *Client) SnapshotURL(ctx context.Context, eventID string) string {
	c.mu.Lock()
	if c.snapshotTemplate == "" {
		c.snapshotTemplate = c.resolveTemplateLocked(
			ctx,
			func(p string) bool { return strings.HasSuffix(p, "/snapshot.jpg") && strings.Contains(p, "{event_id}") },
			SnapshotTemplate,
			nil,
		)
	}
	tmpl := c.snapshotTemplate
	c.mu.Unlock()
	return strings.ReplaceAll(tmpl, "{event_id}", quotePathSeg(eventID))
}

// RecordingSnapshotURL resolves a camera recording-frame snapshot route.
func (c *Client) RecordingSnapshotURL(ctx context.Context, camera string, frameTime float64) string {
	c.mu.Lock()
	if c.recordingSnapshotTemplate == "" {
		c.recordingSnapshotTemplate = c.resolveTemplateLocked(
			ctx,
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
	}
	tmpl := c.recordingSnapshotTemplate
	c.mu.Unlock()
	return strings.NewReplacer(
		"{camera}", quotePathSeg(camera),
		"{frame_time}", FormatTS(frameTime),
	).Replace(tmpl)
}

// EventSnapshotURL returns the snapshot URL for either a legacy event or review item.
func (c *Client) EventSnapshotURL(ctx context.Context, event RecapEvent) string {
	if event.Source == "review" {
		if event.DetectionID != "" {
			return c.SnapshotURL(ctx, event.DetectionID)
		}
		return c.RecordingSnapshotURL(ctx, event.Camera, event.StartTime)
	}
	return c.SnapshotURL(ctx, event.ID)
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

		req, err := c.newRequest(ctx, rawPath, params)
		if err != nil {
			return err
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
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
	return &Error{Kind: ErrUnreachable, Message: fmt.Sprintf("unreachable API: %v", lastErr)}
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
	return c.downloadURL(ctx, c.EventClipURL(ctx, event), destPath)
}

// DownloadEventSnapshot downloads the snapshot image for Ken Burns fallback.
func (c *Client) DownloadEventSnapshot(ctx context.Context, event RecapEvent, destPath string) (bool, error) {
	return c.downloadURL(ctx, c.EventSnapshotURL(ctx, event), destPath)
}
