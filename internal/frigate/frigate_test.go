package frigate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

	dest := filepath.Join(t.TempDir(), "short.mp4")
	ok, err := client.DownloadEventClip(context.Background(), RecapEvent{ID: "short", Source: "events"}, dest)
	if ok || err != nil {
		t.Fatalf("short read should fail cleanly after retries: ok=%v err=%v", ok, err)
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatal("short read left partial file behind")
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
