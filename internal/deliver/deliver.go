package deliver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/Booyaka101/frigate-recap/internal/config"
)

const (
	DefaultTelegramAPIBase = "https://api.telegram.org"
	TelegramCaptionLimit   = 1024
	DiscordContentLimit    = 2000
)

// Error represents a one-line delivery failure.
type Error struct {
	Message string
	Config  bool
}

func (e *Error) Error() string { return e.Message }

// Header represents a single HTTP request header pair.
type Header struct {
	Key   string
	Value string
}

// Target describes one configured chat or webhook destination.
type Target struct {
	Kind    string // telegram | discord | webhook
	URL     string
	Label   string
	Headers []Header
	ChatID  string
	Secrets []string
}

// Result records the outcome of delivering to one target.
type Result struct {
	Target     string `json:"target"`
	OK         bool   `json:"ok"`
	StatusCode *int   `json:"status_code"`
	BytesSent  int64  `json:"bytes_sent"`
	Error      string `json:"error"`
}

// MarshalJSON preserves explicit JSON null for error and status_code matching Python.
func (r Result) MarshalJSON() ([]byte, error) {
	var errVal *string
	if r.Error != "" {
		e := r.Error
		errVal = &e
	}
	return json.Marshal(struct {
		Target     string  `json:"target"`
		OK         bool    `json:"ok"`
		StatusCode *int    `json:"status_code"`
		BytesSent  int64   `json:"bytes_sent"`
		Error      *string `json:"error"`
	}{
		Target:     r.Target,
		OK:         r.OK,
		StatusCode: r.StatusCode,
		BytesSent:  r.BytesSent,
		Error:      errVal,
	})
}

// RedactURL returns only scheme://host[:port], stripping credentials, path, and query.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return "[REDACTED]"
	}
	host := u.Hostname()
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" {
		return fmt.Sprintf("%s://%s:%s", u.Scheme, host, port)
	}
	return fmt.Sprintf("%s://%s", u.Scheme, host)
}

func appendUnique(dst []string, items ...string) []string {
	seen := make(map[string]struct{}, len(dst))
	for _, s := range dst {
		seen[s] = struct{}{}
	}
	for _, item := range items {
		if item == "" {
			continue
		}
		if _, ok := seen[item]; !ok {
			seen[item] = struct{}{}
			dst = append(dst, item)
		}
	}
	return dst
}

// URLSecrets collects credential, path, query, and webhook token segments from a URL for redaction.
func URLSecrets(raw string) []string {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return []string{raw}
	}
	items := []string{raw}
	var parts []string
	if u.User != nil {
		parts = append(parts, u.User.Username())
		if pw, ok := u.User.Password(); ok {
			parts = append(parts, pw)
		}
	}
	parts = append(parts, u.RawQuery, u.Fragment)
	for _, part := range parts {
		if part == "" {
			continue
		}
		items = appendUnique(items, part)
		if decoded, err := url.QueryUnescape(part); err == nil && decoded != "" && decoded != part {
			items = appendUnique(items, decoded)
		}
	}
	if u.RawQuery != "" {
		if q, err := url.ParseQuery(u.RawQuery); err == nil {
			for _, vals := range q {
				for _, v := range vals {
					if len(v) >= 4 {
						items = appendUnique(items, v)
					}
				}
			}
		}
	}
	if u.Path != "" && u.Path != "/" {
		items = appendUnique(items, u.Path)
		segs := strings.Split(u.Path, "/")
		filtered := segs[:0]
		for _, s := range segs {
			if s != "" {
				filtered = append(filtered, s)
			}
		}
		for i, seg := range filtered {
			if seg == "webhooks" {
				for _, tok := range filtered[i+2:] {
					if len(tok) >= 4 {
						items = appendUnique(items, tok)
					}
				}
				break
			}
		}
	}
	return items
}

// RedactSecrets replaces every secret substring with [REDACTED], longest first.
func RedactSecrets(text string, secrets []string) string {
	var ordered []string
	for _, s := range secrets {
		if s != "" {
			ordered = append(ordered, s)
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		return len(ordered[i]) > len(ordered[j])
	})
	out := text
	for _, s := range ordered {
		out = strings.ReplaceAll(out, s, "[REDACTED]")
	}
	return out
}

func hasInvalidTokenChar(token string) bool {
	return strings.ContainsFunc(token, func(r rune) bool {
		return unicode.IsSpace(r) || r == '/' || r == '?' || r == '#'
	})
}

// ResolveTargets validates and builds configured delivery targets.
// When strict is false (--plan), redacted placeholder labels are returned without failing.
func ResolveTargets(deliverTelegram, deliverDiscord bool, deliverWebhook *string, env map[string]string, strict bool) ([]Target, error) {
	var targets []Target

	if deliverTelegram {
		token := strings.TrimSpace(config.EnvLookup(env, "TELEGRAM_BOT_TOKEN"))
		chatID := strings.TrimSpace(config.EnvLookup(env, "TELEGRAM_CHAT_ID"))
		apiBase := strings.TrimSpace(config.EnvLookup(env, "TELEGRAM_API_BASE"))
		if apiBase == "" {
			apiBase = DefaultTelegramAPIBase
		}
		apiBase = strings.TrimRight(apiBase, "/")
		if strict {
			var missing []string
			if token == "" {
				missing = append(missing, "TELEGRAM_BOT_TOKEN")
			}
			if chatID == "" {
				missing = append(missing, "TELEGRAM_CHAT_ID")
			}
			if len(missing) > 0 {
				return nil, &Error{Config: true, Message: "--deliver-telegram requires " + strings.Join(missing, " and ")}
			}
			if hasInvalidTokenChar(token) {
				return nil, &Error{Config: true, Message: "TELEGRAM_BOT_TOKEN contains invalid characters"}
			}
			if !config.IsHTTPURL(apiBase) {
				return nil, &Error{Config: true, Message: "TELEGRAM_API_BASE must be an http(s) URL"}
			}
		}
		label := "telegram:<unconfigured>"
		if chatID != "" {
			label = "telegram:" + chatID
		}
		targetURL := ""
		var secrets []string
		if token != "" {
			targetURL = apiBase + "/bot" + token + "/sendVideo"
			secrets = appendUnique(secrets, URLSecrets(targetURL)...)
			secrets = appendUnique(secrets, "bot"+token, token)
		}
		secrets = appendUnique(secrets, URLSecrets(apiBase)...)
		targets = append(targets, Target{
			Kind:    "telegram",
			URL:     targetURL,
			Label:   label,
			ChatID:  chatID,
			Secrets: secrets,
		})
	}

	if deliverDiscord {
		webhookURL := strings.TrimSpace(config.EnvLookup(env, "DISCORD_WEBHOOK_URL"))
		if strict {
			if webhookURL == "" {
				return nil, &Error{Config: true, Message: "--deliver-discord requires DISCORD_WEBHOOK_URL"}
			}
			if !config.IsHTTPURL(webhookURL) {
				return nil, &Error{Config: true, Message: "DISCORD_WEBHOOK_URL must be an http(s) URL"}
			}
		}
		label := "discord:<unconfigured>"
		if webhookURL != "" {
			label = RedactURL(webhookURL)
		}
		targets = append(targets, Target{
			Kind:    "discord",
			URL:     webhookURL,
			Label:   label,
			Secrets: URLSecrets(webhookURL),
		})
	}

	if deliverWebhook != nil {
		webhookURL := strings.TrimSpace(*deliverWebhook)
		if webhookURL == "" {
			webhookURL = strings.TrimSpace(config.EnvLookup(env, "FRIGATE_RECAP_WEBHOOK_URL"))
		}
		webhookToken := strings.TrimSpace(config.EnvLookup(env, "FRIGATE_RECAP_WEBHOOK_TOKEN"))
		if strict {
			if webhookURL == "" {
				return nil, &Error{Config: true, Message: "--deliver-webhook requires a URL argument or FRIGATE_RECAP_WEBHOOK_URL"}
			}
			if !config.IsHTTPURL(webhookURL) {
				return nil, &Error{Config: true, Message: "webhook URL must be an http(s) URL"}
			}
		}
		label := "webhook:<unconfigured>"
		if webhookURL != "" {
			label = RedactURL(webhookURL)
		}
		var headers []Header
		secrets := URLSecrets(webhookURL)
		if webhookToken != "" {
			headers = append(headers, Header{Key: "Authorization", Value: "Bearer " + webhookToken})
			secrets = appendUnique(secrets, "Bearer "+webhookToken, webhookToken)
		}
		targets = append(targets, Target{
			Kind:    "webhook",
			URL:     webhookURL,
			Label:   label,
			Headers: headers,
			Secrets: secrets,
		})
	}

	return targets, nil
}

// BuildCaption renders a concise one-line summary for Telegram and Discord delivery.
func BuildCaption(manifest map[string]any) string {
	day, _ := manifest["day"].(string)
	if day == "" {
		day = "unknown"
	}
	included, _ := manifest["included"].([]any)
	if included == nil {
		if typed, ok := manifest["included"].([]map[string]any); ok {
			for range typed {
				included = append(included, nil)
			}
		}
	}
	skippedCount := sliceLen(manifest["skipped"])
	if len(included) == 0 {
		noun := "quiet day"
		if manifest["date_range"] != nil {
			noun = "quiet period"
		}
		return fmt.Sprintf("Frigate Recap %s: %s (no events)", day, noun)
	}
	clipNoun := "clips"
	if len(included) == 1 {
		clipNoun = "clip"
	}
	parts := []string{fmt.Sprintf("Frigate Recap %s: %d %s", day, len(included), clipNoun)}
	if out, ok := manifest["output"].(map[string]any); ok {
		if dur, ok := config.AsFloat(out["duration_seconds"]); ok {
			parts = append(parts, fmt.Sprintf("(%.1fs)", dur))
		}
	}
	var cams []string
	if perCam, ok := manifest["per_camera"].(map[string]any); ok {
		keys := make([]string, 0, len(perCam))
		for k := range perCam {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if counts, ok := perCam[k].(map[string]any); ok {
				if inc, ok := toInt(counts["included"]); ok && inc > 0 {
					cams = append(cams, fmt.Sprintf("%s (%d)", k, inc))
				}
			}
		}
	}
	if len(cams) > 0 {
		shown := cams
		if len(shown) > 5 {
			shown = append(append([]string(nil), cams[:5]...), fmt.Sprintf("+%d more", len(cams)-5))
		}
		parts = append(parts, "from "+strings.Join(shown, ", "))
	}
	caption := strings.Join(parts, " ")
	if skippedCount > 0 {
		caption += fmt.Sprintf(", %d skipped", skippedCount)
	}
	return caption
}

// BuildWebhookSummary extracts a secret-free manifest summary for webhooks and MQTT.
func BuildWebhookSummary(manifest map[string]any) map[string]any {
	perCam := manifest["per_camera"]
	if perCam == nil {
		perCam = map[string]any{}
	}
	perLabel := manifest["per_label"]
	if perLabel == nil {
		perLabel = map[string]any{}
	}
	output := manifest["output"]
	if output == nil {
		output = map[string]any{}
	}
	summary := map[string]any{
		"day":            manifest["day"],
		"timezone":       manifest["timezone"],
		"stats":          manifest["stats"],
		"included_count": sliceLen(manifest["included"]),
		"skipped_count":  sliceLen(manifest["skipped"]),
		"per_camera":     perCam,
		"per_label":      perLabel,
		"output":         output,
	}
	if dr := manifest["date_range"]; dr != nil {
		summary["date_range"] = dr
	}
	if enc, ok := manifest["encoder"].(string); ok && enc != "" {
		summary["encoder"] = enc
	}
	return summary
}

func sliceLen(v any) int {
	switch s := v.(type) {
	case []any:
		return len(s)
	case []map[string]any:
		return len(s)
	default:
		return 0
	}
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func truncateRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}

func requestFields(t Target, caption string, manifest map[string]any) (map[string]string, string) {
	switch t.Kind {
	case "telegram":
		return map[string]string{
			"chat_id":            t.ChatID,
			"caption":            truncateRunes(caption, TelegramCaptionLimit),
			"supports_streaming": "true",
		}, "video"
	case "discord":
		b, _ := json.Marshal(map[string]string{"content": truncateRunes(caption, DiscordContentLimit)})
		return map[string]string{"payload_json": string(b)}, "files[0]"
	default:
		b, _ := json.Marshal(BuildWebhookSummary(manifest))
		return map[string]string{"summary": caption, "manifest": string(b)}, "file"
	}
}

func parseTelegramRetryAfter(body []byte, capSec float64) (float64, bool) {
	var parsed struct {
		Parameters struct {
			RetryAfter *float64 `json:"retry_after"`
		} `json:"parameters"`
	}
	if json.Unmarshal(body, &parsed) != nil || parsed.Parameters.RetryAfter == nil {
		return 0, false
	}
	return config.ClampRetryAfter(*parsed.Parameters.RetryAfter, capSec)
}

func checkResponseError(t Target, status int, body []byte) string {
	var parsed map[string]any
	_ = json.Unmarshal(body, &parsed)
	if status < 200 || status >= 300 {
		detail := ""
		if parsed != nil {
			if t.Kind == "telegram" {
				if d, ok := parsed["description"].(string); ok && d != "" {
					detail = d
				}
			} else if t.Kind == "discord" {
				if m, ok := parsed["message"].(string); ok && m != "" {
					detail = m
				}
			}
		}
		if detail != "" {
			return fmt.Sprintf("HTTP %d: %s", status, detail)
		}
		return fmt.Sprintf("HTTP %d", status)
	}
	if t.Kind == "telegram" && parsed != nil {
		if okVal, exists := parsed["ok"].(bool); exists && !okVal {
			if desc, ok := parsed["description"].(string); ok && desc != "" {
				return desc
			}
			return "Telegram API returned ok=false"
		}
	}
	return ""
}

// Options configures DeliverRecap for tests and production callers.
type Options struct {
	Client   *http.Client
	Attempts int
	Sleep    func(context.Context, time.Duration) error
	Log      func(string)
}

func deliverOne(ctx context.Context, client *http.Client, target Target, videoPath, caption string, manifest map[string]any, attempts int, sleepFn func(context.Context, time.Duration) error) Result {
	info, err := os.Stat(videoPath)
	if err != nil {
		return Result{Target: target.Label, OK: false, Error: RedactSecrets(err.Error(), target.Secrets)}
	}
	fileSize := info.Size()
	fields, fileField := requestFields(target, caption, manifest)
	maxAttempts := attempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var lastStatus *int
	lastErr := "delivery failed"
	var nextDelay float64
	hasNextDelay := false

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			wait := time.Duration(config.DefaultRetryBackoffSecond * float64(attempt) * float64(time.Second))
			if hasNextDelay {
				wait = time.Duration(nextDelay * float64(time.Second))
			}
			if err := sleepFn(ctx, wait); err != nil {
				return Result{Target: target.Label, OK: false, Error: "interrupted"}
			}
		}
		hasNextDelay = false

		pr, pw := io.Pipe()
		mw := multipart.NewWriter(pw)
		writeErrCh := make(chan error, 1)
		go func() {
			var werr error
			for k, v := range fields {
				if werr = mw.WriteField(k, v); werr != nil {
					break
				}
			}
			if werr == nil {
				h := make(textproto.MIMEHeader)
				h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, fileField, filepath.Base(videoPath)))
				h.Set("Content-Type", "video/mp4")
				part, err := mw.CreatePart(h)
				if err != nil {
					werr = err
				} else if f, err := os.Open(videoPath); err != nil {
					werr = err
				} else {
					_, werr = io.Copy(part, f)
					_ = f.Close()
				}
			}
			if cerr := mw.Close(); werr == nil {
				werr = cerr
			}
			_ = pw.CloseWithError(werr)
			writeErrCh <- werr
		}()

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, target.URL, pr)
		if reqErr != nil {
			_ = pr.Close()
			<-writeErrCh
			lastStatus = nil
			lastErr = RedactSecrets(reqErr.Error(), target.Secrets)
			continue
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		for _, hdr := range target.Headers {
			req.Header.Set(hdr.Key, hdr.Value)
		}

		resp, err := client.Do(req)
		_ = pr.Close()
		writeErr := <-writeErrCh
		if err != nil {
			lastStatus = nil
			lastErr = RedactSecrets(err.Error(), target.Secrets)
			continue
		}
		if writeErr != nil {
			_ = resp.Body.Close()
			lastStatus = nil
			lastErr = RedactSecrets(writeErr.Error(), target.Secrets)
			continue
		}

		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		status := resp.StatusCode
		retryAfter := resp.Header.Get("Retry-After")
		_ = resp.Body.Close()

		lastStatus = &status
		if status == http.StatusTooManyRequests || status >= 500 {
			lastErr = fmt.Sprintf("HTTP %d", status)
			if attempt+1 < maxAttempts {
				if d, ok := config.ParseRetryAfter(retryAfter, 30); ok {
					nextDelay = d
					hasNextDelay = true
				} else if target.Kind == "telegram" && status == http.StatusTooManyRequests {
					if d, ok := parseTelegramRetryAfter(body, 30); ok {
						nextDelay = d
						hasNextDelay = true
					}
				}
			}
			continue
		}
		if errMsg := checkResponseError(target, status, body); errMsg != "" {
			return Result{Target: target.Label, OK: false, StatusCode: lastStatus, Error: RedactSecrets(errMsg, target.Secrets)}
		}
		return Result{Target: target.Label, OK: true, StatusCode: lastStatus, BytesSent: fileSize}
	}

	return Result{Target: target.Label, OK: false, StatusCode: lastStatus, Error: RedactSecrets(lastErr, target.Secrets)}
}

// DeliverRecap uploads the rendered MP4 to every configured target.
func DeliverRecap(ctx context.Context, targets []Target, videoPath string, manifest map[string]any, opts Options) []Result {
	if len(targets) == 0 {
		return nil
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: 120 * time.Second}
	}
	attempts := opts.Attempts
	if attempts == 0 {
		attempts = config.DefaultRetryAttempts
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = config.SleepWithContext
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(s string) { fmt.Println(s) }
	}
	caption := BuildCaption(manifest)
	results := make([]Result, 0, len(targets))
	for _, target := range targets {
		res := deliverOne(ctx, client, target, videoPath, caption, manifest, attempts, sleepFn)
		results = append(results, res)
		if res.OK {
			code := 0
			if res.StatusCode != nil {
				code = *res.StatusCode
			}
			logFn(fmt.Sprintf("delivered to %s (HTTP %d, %d bytes)", res.Target, code, res.BytesSent))
		} else {
			logFn(fmt.Sprintf("delivery failed for %s: %s", res.Target, res.Error))
		}
	}
	return results
}
