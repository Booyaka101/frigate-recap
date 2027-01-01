package deliver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResolveValidationAndRedaction(t *testing.T) {
	if got := RedactURL("https://user:pass@discord.com/api/webhooks/123/SECRET?wait=true#frag"); got != "https://discord.com" {
		t.Fatalf("RedactURL = %q", got)
	}
	env := map[string]string{
		"TELEGRAM_BOT_TOKEN": "123:bad/token",
		"TELEGRAM_CHAT_ID":   "999",
	}
	if _, err := ResolveTargets(true, false, nil, env, true); err == nil {
		t.Fatal("expected invalid token rejected")
	}
	// Non-strict (--plan) succeeds with redacted placeholders.
	planTargets, err := ResolveTargets(true, true, strPtr(""), map[string]string{}, false)
	if err != nil || len(planTargets) != 3 {
		t.Fatalf("non-strict targets: %+v err=%v", planTargets, err)
	}
	secrets := URLSecrets("https://discord.com/api/webhooks/123456/ABCDEFGH?token=MYQUERYSECRET")
	redacted := RedactSecrets("failed ABCDEFGH and MYQUERYSECRET", secrets)
	if strings.Contains(redacted, "ABCDEFGH") || strings.Contains(redacted, "MYQUERYSECRET") {
		t.Fatalf("secret leaked: %q", redacted)
	}
}

func TestDeliverRetryAndTelegramOKFalse(t *testing.T) {
	video := filepath.Join(t.TempDir(), "recap.mp4")
	if err := os.WriteFile(video, []byte("mp4bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	var tgHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "sendVideo"):
			if tgHits.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = w.Write([]byte(`{"ok":false,"description":"chat not found"}`))
		case strings.Contains(r.URL.Path, "discord"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	targets, err := ResolveTargets(true, true, nil, map[string]string{
		"TELEGRAM_BOT_TOKEN":  "111:SECRETTOK",
		"TELEGRAM_CHAT_ID":    "42",
		"TELEGRAM_API_BASE":   srv.URL,
		"DISCORD_WEBHOOK_URL": srv.URL + "/api/webhooks/123/DISCORDSECRET",
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	manifest := map[string]any{
		"day":      "2026-12-26",
		"included": []any{map[string]any{"id": "1"}},
		"output":   map[string]any{"duration_seconds": 12.3},
	}
	var slept []time.Duration
	results := DeliverRecap(context.Background(), targets, video, manifest, Options{
		Attempts: 2,
		Sleep: func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		},
		Log: func(string) {},
	})
	if len(results) != 2 || results[0].OK || !strings.Contains(results[0].Error, "chat not found") || strings.Contains(results[0].Error, "SECRETTOK") {
		t.Fatalf("unexpected telegram result: %+v", results[0])
	}
	if !results[1].OK || results[1].BytesSent != 8 {
		t.Fatalf("unexpected discord result: %+v", results[1])
	}
	if len(slept) != 1 || slept[0] != time.Second {
		t.Fatalf("unexpected retry sleep: %v", slept)
	}
}

func TestTelegram429JSONRetryAfter(t *testing.T) {
	video := filepath.Join(t.TempDir(), "recap.mp4")
	if err := os.WriteFile(video, []byte("mp4bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch hits.Add(1) {
		case 1:
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Too Many Requests","parameters":{"retry_after":3}}`))
		case 2:
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"parameters":{"retry_after":99}}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer srv.Close()

	targets, err := ResolveTargets(true, false, nil, map[string]string{
		"TELEGRAM_BOT_TOKEN": "111:SECRETTOK",
		"TELEGRAM_CHAT_ID":   "42",
		"TELEGRAM_API_BASE":  srv.URL,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	var slept []time.Duration
	results := DeliverRecap(context.Background(), targets, video, map[string]any{"day": "2026-12-31"}, Options{
		Attempts: 3,
		Sleep: func(_ context.Context, d time.Duration) error {
			slept = append(slept, d)
			return nil
		},
		Log: func(string) {},
	})
	if len(results) != 1 || !results[0].OK {
		t.Fatalf("expected telegram success after retries, got %+v", results)
	}
	if len(slept) != 2 || slept[0] != 3*time.Second || slept[1] != 30*time.Second {
		t.Fatalf("unexpected retry sleeps: %v", slept)
	}
}

func strPtr(s string) *string { return &s }
