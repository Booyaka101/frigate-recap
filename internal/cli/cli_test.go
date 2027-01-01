package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		"user_without_pass":    {[]string{"--base-url", "http://127.0.0.1:1", "--frigate-user", "admin"}, "error: --frigate-user and --frigate-password must be set together"},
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

func TestCLILoginAuthTLSAndRedaction(t *testing.T) {
	t.Setenv("FRIGATE_URL", "")
	t.Setenv("FRIGATE_USER", "admin")
	t.Setenv("FRIGATE_PASSWORD", "secret")
	t.Setenv("FRIGATE_CA_CERT", "")
	t.Setenv("FRIGATE_INSECURE_TLS", "")

	var gotSummaryTZ string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/login" {
			var creds map[string]string
			_ = json.NewDecoder(r.Body).Decode(&creds)
			if creds["user"] != "admin" || creds["password"] != "secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "frigate_token", Value: "jwt-ok", Path: "/", HttpOnly: true, Secure: true})
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		if ck, err := r.Cookie("frigate_token"); err != nil || ck.Value != "jwt-ok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/events/summary" {
			gotSummaryTZ = r.URL.Query().Get("timezone")
			_, _ = w.Write([]byte(`[{"day":"2026-12-31","camera":"cam","label":"person","count":4},{"day":"2027-01-01","camera":"cam","label":"person","count":9}]`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	caPath := filepath.Join(t.TempDir(), "frigate.pem")
	_ = os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)

	var out, errBuf bytes.Buffer
	missingCA := filepath.Join(t.TempDir(), "missing.pem")
	if code := Run(context.Background(), []string{"--base-url", srv.URL, "--ca-cert", missingCA, "--plan"}, &out, &errBuf); code != ExitError || !strings.Contains(errBuf.String(), "cannot read CA cert") {
		t.Fatalf("missing CA: code=%d stderr=%q", code, errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	urlWithUserinfo := strings.Replace(srv.URL, "https://", "https://u:LEAKPASS@", 1)
	code := Run(context.Background(), []string{"--base-url", urlWithUserinfo, "--ca-cert", caPath, "--tz", "America/New_York", "--day", "2026-12-31", "--plan"}, &out, &errBuf)
	if code != ExitOK {
		t.Fatalf("TLS login plan failed: code=%d stderr=%q", code, errBuf.String())
	}
	if strings.Contains(out.String(), "LEAKPASS") || strings.Contains(errBuf.String(), "LEAKPASS") {
		t.Fatalf("URL userinfo leaked: out=%s err=%s", out.String(), errBuf.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if gotSummaryTZ != "America/New_York" || doc["stats"].(map[string]any)["events"].(float64) != 4 {
		t.Fatalf("expected NY single-day count 4, tz=%q stats=%v", gotSummaryTZ, doc["stats"])
	}

	out.Reset()
	errBuf.Reset()
	if code := Run(context.Background(), []string{"--base-url", srv.URL, "--ca-cert", caPath, "--frigate-password", "wrong", "--day", "2026-12-31", "--plan"}, &out, &errBuf); code != ExitAuthOrNet {
		t.Fatalf("wrong password: code=%d stderr=%q", code, errBuf.String())
	}
}
