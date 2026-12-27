package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Booyaka101/frigate-recap/internal/config"
)

func TestCLIVersionErrorsAndAuthExitCodes(t *testing.T) {
	t.Setenv("FRIGATE_URL", "")
	t.Setenv("TELEGRAM_BOT_TOKEN", "")
	t.Setenv("TELEGRAM_CHAT_ID", "")

	var out, errBuf bytes.Buffer
	if code := Run(context.Background(), []string{"--version"}, &out, &errBuf); code != ExitOK || out.String() != "frigate-recap "+config.Version+"\n" {
		t.Fatalf("version: code=%d out=%q err=%q", code, out.String(), errBuf.String())
	}

	errCases := map[string]struct {
		args []string
		want string
	}{
		"severity_with_events": {[]string{"--base-url", "http://127.0.0.1:1", "--severity", "alert"}, "error: --severity can only be used with --source review"},
		"bad_min_score":        {[]string{"--base-url", "http://127.0.0.1:1", "--min-score", "1.5"}, "error: --min-score must be between 0.0 and 1.0"},
		"bad_max_clip":         {[]string{"--base-url", "http://127.0.0.1:1", "--max-clip-seconds", "0"}, "error: --max-clip-seconds must be positive"},
		"bad_max_clips":        {[]string{"--base-url", "http://127.0.0.1:1", "--max-clips", "0"}, "error: --max-clips must be a positive integer"},
		"bad_max_size":         {[]string{"--base-url", "http://127.0.0.1:1", "--max-size-mb", "nan"}, "error: --max-size-mb must be positive"},
		"bad_snap_secs":        {[]string{"--base-url", "http://127.0.0.1:1", "--snapshot-seconds", "0.1"}, "error: --snapshot-seconds must be at least 0.5"},
		"day_and_days":         {[]string{"--base-url", "http://127.0.0.1:1", "--day", "2026-10-04", "--days", "3"}, "error: --day cannot be combined with --from, --to, or --days"},
		"from_without_to":      {[]string{"--base-url", "http://127.0.0.1:1", "--from", "2026-10-01"}, "error: --from and --to must be used together"},
		"range_over_31":        {[]string{"--base-url", "http://127.0.0.1:1", "--from", "2026-09-01", "--to", "2026-10-05"}, "error: date range spans 35 days (maximum is 31)"},
		"same_since_until":     {[]string{"--base-url", "http://127.0.0.1:1", "--since", "08:00", "--until", "08:00"}, "error: --since and --until must not be identical"},
		"missing_telegram":     {[]string{"--base-url", "http://127.0.0.1:1", "--deliver-telegram"}, "error: --deliver-telegram requires TELEGRAM_BOT_TOKEN and TELEGRAM_CHAT_ID"},
		"bare_webhook_missing": {[]string{"--base-url", "http://127.0.0.1:1", "--deliver-webhook", "--day", "2026-10-04"}, "error: --deliver-webhook requires a URL argument or FRIGATE_RECAP_WEBHOOK_URL"},
	}
	for name, tc := range errCases {
		out.Reset()
		errBuf.Reset()
		code := Run(context.Background(), tc.args, &out, &errBuf)
		if code != ExitError || strings.TrimSpace(errBuf.String()) != tc.want {
			t.Fatalf("%s: code=%d stderr=%q want=%q", name, code, errBuf.String(), tc.want)
		}
	}

	// Auth failure -> exit 2.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/events":
			w.WriteHeader(http.StatusUnauthorized)
		case "/api/events/summary":
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()
	out.Reset()
	errBuf.Reset()
	if code := Run(context.Background(), []string{"--base-url", srv.URL, "--day", "2026-10-04", "--plan"}, &out, &errBuf); code != ExitAuthOrNet || strings.TrimSpace(errBuf.String()) != "auth failed: HTTP 401" {
		t.Fatalf("auth case: code=%d stderr=%q", code, errBuf.String())
	}

	// Valid plan JSON with --deliver-webhook bare placeholder.
	srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srvOK.Close()
	out.Reset()
	errBuf.Reset()
	code := Run(context.Background(), []string{"--base-url", srvOK.URL, "--day", "2026-10-04", "--tz", "UTC", "--deliver-webhook", "--plan"}, &out, &errBuf)
	if code != ExitOK {
		t.Fatalf("plan failed: code=%d stderr=%q", code, errBuf.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("invalid plan JSON: %v\n%s", err, out.String())
	}
	if doc["tool_version"] != config.Version || doc["day"] != "2026-10-04" {
		t.Fatalf("unexpected plan header: %v", doc)
	}
}
