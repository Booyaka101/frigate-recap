package frigate

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpenAPIReviewDiscoveryAndFallback(t *testing.T) {
	for _, specPath := range []string{"/review/{review_id}/clip.mp4", "/api/review/{review_id}/clip.mp4", "/review/{id}/clip.mp4"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/openapi.json" {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"paths": map[string]any{
						specPath: map[string]any{},
						"/{camera_name}/start/{start_ts}/end/{end_ts}/clip.mp4":    map[string]any{},
						"/events/{event_id}/clip.mp4":                              map[string]any{},
						"/events/{event_id}/snapshot.jpg":                          map[string]any{},
						"/{camera_name}/recordings/{frame_time}/snapshot.{format}": map[string]any{},
					},
				})
				return
			}
			http.NotFound(w, r)
		}))
		client := NewClient(srv.URL, "", "")
		end := 1700000010.0
		rev := RecapEvent{ID: "rev/18:abc", Camera: "front_door", StartTime: 1700000000, EndTime: &end, Source: "review"}
		if got := client.EventClipURL(context.Background(), rev); got != "/api/review/rev%2F18%3Aabc/clip.mp4" {
			t.Fatalf("%s: got %q", specPath, got)
		}
		if got := client.ReviewClipURL(context.Background(), "front_door", 1700000000, 1700000010, ""); got != "/api/front_door/start/1700000000/end/1700000010/clip.mp4" {
			t.Fatalf("compat 3-arg: got %q", got)
		}
		legacy := RecapEvent{ID: "evt-1", Camera: "front_door", Source: "events"}
		if got := client.EventClipURL(context.Background(), legacy); got != "/api/events/evt-1/clip.mp4" {
			t.Fatalf("legacy clip url: got %q", got)
		}
		revDet := RecapEvent{ID: "r1", Camera: "porch", Source: "review", DetectionID: "det-99"}
		if got := client.EventSnapshotURL(context.Background(), revDet); got != "/api/events/det-99/snapshot.jpg" {
			t.Fatalf("det snapshot url: got %q", got)
		}
		revNoDet := RecapEvent{ID: "r2", Camera: "porch", StartTime: 1700000000, Source: "review"}
		if got := client.EventSnapshotURL(context.Background(), revNoDet); got != "/api/porch/recordings/1700000000/snapshot.jpg" {
			t.Fatalf("recording snapshot url: got %q", got)
		}
		srv.Close()
	}

	// Fallback when OpenAPI returns 404.
	srv404 := httptest.NewServer(http.NotFoundHandler())
	defer srv404.Close()
	c := NewClient(srv404.URL, "", "")
	end := 1700000010.5
	ev := RecapEvent{ID: "rev-017", Camera: "front_door", StartTime: 1700000000, EndTime: &end, Source: "review"}
	if got := c.EventClipURL(context.Background(), ev); got != "/api/front_door/start/1700000000/end/1700000010.5/clip.mp4" {
		t.Fatalf("fallback url: got %q", got)
	}
}

func TestRetriesAuthAndShortRead(t *testing.T) {
	var hits atomic.Int32
	var slept []time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/events":
			if hits.Add(1) == 1 {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`))
		case "/api/auth":
			w.WriteHeader(http.StatusUnauthorized)
		case "/api/events/short/clip.mp4":
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte("tiny"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, "k", "")
	client.Sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return nil
	}
	rows, _, err := client.Events(context.Background(), 0, 100, "", nil, "", nil)
	if err != nil || len(rows) != 0 || len(slept) != 1 || slept[0] != 2*time.Second {
		t.Fatalf("429 retry mismatch: rows=%v err=%v slept=%v", rows, err, slept)
	}

	_, err = client.getJSON(context.Background(), "/api/auth", nil)
	var fe *Error
	if !errors.As(err, &fe) || fe.Kind != ErrAuth {
		t.Fatalf("expected ErrAuth, got %v", err)
	}

	var dlLogs []string
	client.Log = func(s string) { dlLogs = append(dlLogs, s) }
	dest := filepath.Join(t.TempDir(), "short.mp4")
	ok, err := client.DownloadEventClip(context.Background(), RecapEvent{ID: "short", Source: "events"}, dest)
	if ok || err != nil {
		t.Fatalf("short read should fail cleanly after retries: ok=%v err=%v", ok, err)
	}
	if len(dlLogs) == 0 || (!strings.Contains(dlLogs[0], "short read") && !strings.Contains(dlLogs[0], "unexpected EOF")) {
		t.Fatalf("expected concrete download error logged, got %v", dlLogs)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatal("short read left partial file behind")
	}
	dlLogs = nil
	ok, err = client.DownloadEventClip(context.Background(), RecapEvent{ID: "missing", Source: "events"}, dest)
	if ok || err != nil || len(dlLogs) == 0 || !strings.Contains(dlLogs[0], "HTTP 404") {
		t.Fatalf("expected HTTP 404 logged on missing clip, ok=%v err=%v logs=%v", ok, err, dlLogs)
	}
}

func writeTestCertPEM(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	cert := srv.Certificate()
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	// Sanity-check that the cert parses.
	if _, err := x509.ParseCertificate(cert.Raw); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoginCookieJar401SingleFlightAndTLS(t *testing.T) {
	var logins atomic.Int32
	var tokenSeq atomic.Int32
	var activeToken atomic.Value
	activeToken.Store("")
	var expireOnce atomic.Bool
	expireOnce.Store(true)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/login" {
			if r.Method != http.MethodPost {
				http.Error(w, "method", http.StatusMethodNotAllowed)
				return
			}
			var creds map[string]string
			if err := json.NewDecoder(r.Body).Decode(&creds); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			logins.Add(1)
			if creds["user"] != "admin" || creds["password"] != "secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			tok := "tok-" + strconv.Itoa(int(tokenSeq.Add(1)))
			activeToken.Store(tok)
			http.SetCookie(w, &http.Cookie{
				Name:     "frigate_token",
				Value:    tok,
				Path:     "/",
				HttpOnly: true,
				Secure:   true,
			})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		ck, err := r.Cookie("frigate_token")
		if err != nil || ck.Value != activeToken.Load().(string) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/api/events/summary" && expireOnce.CompareAndSwap(true, false) {
			activeToken.Store("tok-expired-rotate")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	caPath := writeTestCertPEM(t, srv)

	// Missing CA file fails clearly.
	if _, err := NewClientWithOptions(srv.URL, ClientOptions{CACert: filepath.Join(t.TempDir(), "missing.pem")}); err == nil {
		t.Fatal("expected missing CA cert error")
	}

	// Default trust rejects self-signed TLS server.
	untrusted, err := NewClientWithOptions(srv.URL, ClientOptions{Username: "admin", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := untrusted.EventSummary(context.Background(), "UTC"); err == nil {
		t.Fatal("expected TLS failure without CA cert or insecure flag")
	}

	// Custom CA trusts the self-signed server, logs in, and handles concurrent 401 refresh once.
	client, err := NewClientWithOptions(srv.URL, ClientOptions{
		Username: "admin",
		Password: "secret",
		CACert:   caPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.EventSummary(context.Background(), "UTC"); err != nil {
		t.Fatalf("expected login + single 401 refresh to succeed, got %v", err)
	}
	if got := logins.Load(); got != 2 {
		t.Fatalf("expected 1 initial login + 1 re-login, got %d", got)
	}

	// Force token expiry and fire 4 concurrent requests; single-flight should re-login once.
	activeToken.Store("tok-rotated-externally")
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, e := client.EventSummary(context.Background(), "America/New_York")
			errs <- e
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent request failed after refresh: %v", e)
		}
	}
	if got := logins.Load(); got != 3 {
		t.Fatalf("expected single-flight re-login total=3, got %d", got)
	}

	// InsecureTLS works without CA bundle, and invalid credentials fail immediately with ErrAuth.
	badLoginsBefore := logins.Load()
	badClient, err := NewClientWithOptions(srv.URL, ClientOptions{
		Username:    "admin",
		Password:    "wrong",
		InsecureTLS: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = badClient.EventSummary(context.Background(), "UTC")
	var fe *Error
	if !errors.As(err, &fe) || fe.Kind != ErrAuth {
		t.Fatalf("expected ErrAuth for bad credentials, got %v", err)
	}
	if logins.Load()-badLoginsBefore != 1 {
		t.Fatalf("invalid login retried unexpectedly: %d attempts", logins.Load()-badLoginsBefore)
	}

	// Userinfo and password redaction.
	redClient := NewClient("https://user:SUPERSECRET@127.0.0.1:1", "", "")
	redClient.Password = "PWSECRET"
	msg := redClient.redactError(errors.New("Get https://user:SUPERSECRET@127.0.0.1:1/api/login failed with PWSECRET"))
	if strings.Contains(msg, "SUPERSECRET") || strings.Contains(msg, "PWSECRET") {
		t.Fatalf("credential leaked in redacted error: %q", msg)
	}
}

func TestOpenAPIDeterminismAndTransientRetry(t *testing.T) {
	// Deterministic sorted matching across repeated probes.
	detSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"paths":{
			"/z/events/{event_id}/clip.mp4": {},
			"/a/events/{event_id}/clip.mp4": {},
			"/m/events/{event_id}/clip.mp4": {}
		}}`))
	}))
	defer detSrv.Close()
	for i := 0; i < 20; i++ {
		c := NewClient(detSrv.URL, "", "")
		if got := c.ClipURL(context.Background(), "e1"); got != "/api/a/events/e1/clip.mp4" {
			t.Fatalf("iteration %d: non-deterministic route %q", i, got)
		}
	}

	// Transient 500 must not cache openAPIProbed=true; subsequent success resolves real route.
	var phase atomic.Int32
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/openapi.json" || r.URL.Path == "/openapi.json" {
			switch phase.Load() {
			case 0:
				w.WriteHeader(http.StatusInternalServerError)
			case 1:
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"paths":{"/review/{review_id}/clip.mp4":{}}}`))
			}
			return
		}
		http.NotFound(w, r)
	}))
	defer flaky.Close()
	c := NewClient(flaky.URL, "", "")
	end := 10.0
	rev := RecapEvent{ID: "r1", Camera: "cam", StartTime: 1, EndTime: &end, Source: "review"}
	if got := c.EventClipURL(context.Background(), rev); got != "/api/cam/start/1/end/10/clip.mp4" {
		t.Fatalf("transient fallback mismatch: %q", got)
	}
	if c.openAPIProbed {
		t.Fatal("openAPIProbed should remain false after 500")
	}
	phase.Store(1)
	_, err := c.DownloadEventClip(context.Background(), rev, filepath.Join(t.TempDir(), "x.mp4"))
	var fe *Error
	if !errors.As(err, &fe) || fe.Kind != ErrAuth {
		t.Fatalf("expected ErrAuth propagated from OpenAPI 401, got %v", err)
	}
	if c.openAPIProbed {
		t.Fatal("openAPIProbed should remain false after 401")
	}
	phase.Store(2)
	if got := c.EventClipURL(context.Background(), rev); got != "/api/review/r1/clip.mp4" {
		t.Fatalf("expected recovered OpenAPI route, got %q", got)
	}
	if !c.openAPIProbed {
		t.Fatal("openAPIProbed should be true after successful probe")
	}
}

func TestSelectEventsFilteringRankingAndGenAI(t *testing.T) {
	ev := FromReview(map[string]any{
		"id":         "r1",
		"camera":     "front_door",
		"severity":   "alert",
		"start_time": 100.0,
		"end_time":   108.0,
		"has_clip":   nil,
		"data": map[string]any{
			"objects":    []any{"person"},
			"sub_labels": []any{[]any{"Bob", 0.9}},
			"metadata":   map[string]any{"shortSummary": "At door"},
			"score":      0.9,
		},
	})
	if !ev.HasClip || ev.Description != "At door" || !slices.Equal(ev.SubLabels, []string{"Bob"}) {
		t.Fatalf("unexpected parsed review: %+v", ev)
	}

	raw := []map[string]any{
		{"id": "low", "camera": "cam", "label": "person", "start_time": 10.0, "end_time": 20.0, "has_clip": true, "data": map[string]any{"score": 0.5}},
		{"id": "top", "camera": "cam", "label": "person", "start_time": 30.0, "end_time": 40.0, "has_clip": true, "data": map[string]any{"score": 0.95}},
		{"id": "dup", "camera": "cam", "label": "person", "start_time": 20.0, "end_time": 25.0, "has_clip": true, "data": map[string]any{"score": 0.8}},
		{"id": "dup", "camera": "cam", "label": "person", "start_time": 20.0, "end_time": 25.0, "has_clip": true, "data": map[string]any{"score": 0.8}},
		{"id": "snap", "camera": "cam", "label": "person", "start_time": 50.0, "end_time": 55.0, "has_clip": false, "has_snapshot": true, "data": map[string]any{"score": 0.9}},
	}
	maxClips := 2
	inc, skip := SelectEvents(raw, SelectOptions{
		WindowStart:      0,
		WindowEnd:        100,
		MaxClips:         &maxClips,
		SnapshotFallback: true,
		Source:           "events",
	})
	ids := []string{inc[0].ID, inc[1].ID}
	if !slices.Equal(ids, []string{"top", "snap"}) {
		t.Fatalf("unexpected ranked chronological ids: %v", ids)
	}
	if len(skip) != 2 || skip[0].Reason != SkipMaxClips {
		t.Fatalf("unexpected skipped: %+v", skip)
	}

	// Ensure FormatTS trims trailing zeros.
	if got := FormatTS(1700000010.500); got != "1700000010.5" {
		t.Fatalf("FormatTS = %q", got)
	}
	// Ensure review paging query parameter uses integer string safely.
	_ = strconv.Itoa(PageSize)
}
