package render

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Booyaka101/frigate-recap/internal/cards"
	"github.com/Booyaka101/frigate-recap/internal/config"
	"github.com/Booyaka101/frigate-recap/internal/frigate"
	"github.com/Booyaka101/frigate-recap/internal/normalize"
)

func TestDrawtextFilterAndSummaryBaseline(t *testing.T) {
	in := `08:12 front_door - person | Bob's package (100%) C:\dir`
	wantEsc := `08\:12 front_door - person | Bob\'s package (100\%) C\:\\dir`
	if got := EscapeDrawtext(in); got != wantEsc {
		t.Fatalf("EscapeDrawtext:\ngot:  %q\nwant: %q", got, wantEsc)
	}
	wantFilter := `drawtext=fontfile='C\:/Windows/Fonts/arial.ttf':textfile='C\:/tmp/Bob'\\\''s dir/lower_0000.txt':expansion=none:fontcolor=white:fontsize=36:box=1:boxcolor=black@0.45:boxborderw=14:x=(w-text_w)/2:y=h-text_h-40`
	if got := DrawtextFilter(`C:\Windows\Fonts\arial.ttf`, `C:\tmp\Bob's dir\lower_0000.txt`); got != wantFilter {
		t.Fatalf("DrawtextFilter:\ngot:  %q\nwant: %q", got, wantFilter)
	}
	minScore := 0.75
	maxClips := 20
	gotSummary := FilterSummaryLine(config.RecapConfig{
		Source:   "review",
		Severity: "alert",
		Camera:   "front_door",
		Labels:   []string{"person", "car"},
		Zone:     "steps",
		MinScore: &minScore,
		MaxClips: &maxClips,
	})
	wantSummary := "filtered: source=review, severity=alert, camera=front_door, labels=person,car, zone=steps, min_score=0.75, max_clips=20"
	if gotSummary != wantSummary {
		t.Fatalf("FilterSummaryLine:\ngot:  %q\nwant: %q", gotSummary, wantSummary)
	}
}

func TestOverlapTrimAndHWDecodeFallback(t *testing.T) {
	t0 := float64(time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC).Unix())
	mk := func(id, cam string, off, dur float64) frigate.RecapEvent {
		end := t0 + off + dur
		return frigate.RecapEvent{ID: id, Camera: cam, Label: "person", StartTime: t0 + off, EndTime: &end, HasClip: true, HasSnapshot: true}
	}
	segs, skipped := PlanSegments(
		[]frigate.RecapEvent{
			mk("e1", "front_door", 0, 10),
			mk("e2", "front_door", 12, 8),
			mk("e3", "driveway", 12, 6),
			mk("e4", "front_door", 14, 4),
		},
		15, 1.5, 1.5, time.UTC, false, true, 5, 3,
	)
	var trims []float64
	for _, s := range segs {
		if s.Kind == "clip" {
			trims = append(trims, s.TrimStart)
		}
	}
	if len(trims) != 3 || trims[0] != 0 || trims[1] != 3 || trims[2] != 0 {
		t.Fatalf("unexpected trims: %v", trims)
	}
	if len(skipped) != 1 || skipped[0].Event.ID != "e4" || skipped[0].Reason != frigate.SkipOverlapSubsumed {
		t.Fatalf("unexpected skipped: %+v", skipped)
	}

	// Verify per-clip hwdecode fallback to software decode in RenderRecap.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/events":
			if r.URL.Query().Get("offset") != "0" {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"id": "e1", "camera": "front_door", "label": "person",
				"start_time": t0, "end_time": t0 + 5, "has_clip": true, "has_snapshot": true,
				"data": map[string]any{"score": 0.9},
			}})
		case "/api/events/summary":
			_, _ = w.Write([]byte(`[]`))
		case "/api/events/e1/clip.mp4":
			w.Header().Set("Content-Length", "4")
			_, _ = w.Write([]byte("clip"))
		}
	}))
	defer srv.Close()

	var normCmds [][]string
	var logs []string
	encHW, _ := normalize.EncoderForMode("nvenc", "", true)
	cfg := config.RecapConfig{
		BaseURL: srv.URL, Day: config.Date{Year: 2026, Month: 12, Day: 20}, TZName: "UTC",
		Source: "events", MaxClipSeconds: 15, TitleSeconds: 1.5, EndSeconds: 1.5, XfadeSeconds: 0.4,
		HWAccel: "nvenc", HWDecode: true, OutDir: t.TempDir(), FontPath: cards.ResolveFont(""),
	}
	if cfg.FontPath == "" {
		t.Skip("no TrueType font installed")
	}
	doc, err := RenderRecap(context.Background(), cfg, frigate.NewClient(srv.URL, "", ""), Options{
		Log: func(s string) { logs = append(logs, s) },
		ProbeHWAccel: func(context.Context, string, string, string, bool, func(string)) (normalize.VideoEncoder, error) {
			return encHW, nil
		},
		ProbeClip: func(_ context.Context, _, p string) (normalize.ClipInfo, error) {
			return normalize.ClipInfo{Path: p, Duration: 5, Width: 1280, Height: 720, HasAudio: false}, nil
		},
		FFmpegVersion: func(context.Context, string) string { return "ffmpeg test" },
		RunCmd: func(_ context.Context, argv []string, what string) error {
			if strings.HasPrefix(what, "normalize") {
				normCmds = append(normCmds, argv)
				for _, a := range argv {
					if a == "-hwaccel" {
						return &normalize.RenderError{Message: "hwdecode unsupported codec"}
					}
				}
			}
			return os.WriteFile(argv[len(argv)-1], []byte("fake-mp4"), 0o644)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if doc["hwdecode"] != true || len(normCmds) != 2 {
		t.Fatalf("expected hwdecode retry, got doc[hwdecode]=%v normCmds=%d", doc["hwdecode"], len(normCmds))
	}
	if !strings.Contains(strings.Join(logs, "\n"), "retrying with software decode") {
		t.Fatalf("missing fallback log: %v", logs)
	}
}

func TestEndToEndFFmpegPipeline(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not on PATH")
	}
	font := cards.ResolveFont("")
	if font == "" {
		t.Skip("no TrueType font available")
	}

	tmp := t.TempDir()
	clipPath := filepath.Join(tmp, "fixture.mp4")
	cmd := exec.Command(ffmpeg, "-y", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=duration=3:size=640x360:rate=30",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-t", "3", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "96k", clipPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate fixture: %v %s", err, out)
	}
	clipBytes, _ := os.ReadFile(clipPath)

	snapPath := filepath.Join(tmp, "snap.jpg")
	img := image.NewRGBA(image.Rect(0, 0, 640, 360))
	for y := 0; y < 360; y++ {
		for x := 0; x < 640; x++ {
			img.Set(x, y, color.RGBA{R: 30, G: 80, B: 140, A: 255})
		}
	}
	sf, _ := os.Create(snapPath)
	_ = jpeg.Encode(sf, img, nil)
	_ = sf.Close()
	snapBytes, _ := os.ReadFile(snapPath)

	t1 := float64(time.Date(2026, 12, 20, 9, 10, 0, 0, time.UTC).Unix())
	t2 := float64(time.Date(2026, 12, 26, 17, 45, 0, 0, time.UTC).Unix())
	items := []map[string]any{
		{
			"id": "rev-1", "camera": "front_door", "severity": "alert",
			"start_time": t1, "end_time": t1 + 3, "has_clip": true, "has_snapshot": true,
			"data": map[string]any{"objects": []any{"person"}, "metadata": map[string]any{"title": "Courier arrives"}},
		},
		{
			"id": "rev-snap", "camera": "driveway", "severity": "alert",
			"start_time": t2, "end_time": t2 + 3, "has_clip": false, "has_snapshot": true,
			"data": map[string]any{"objects": []any{"car"}, "detections": []any{"det-1"}},
		},
	}

	var reqMu sync.Mutex
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/openapi.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"paths":{"/review/{review_id}/clip.mp4":{"get":{}},"/events/{event_id}/snapshot.jpg":{"get":{}}}}`))
		case "/api/review":
			if r.URL.Query().Get("before") == "" || strings.HasPrefix(r.URL.Query().Get("before"), "1798329600") {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(items)
				return
			}
			_, _ = w.Write([]byte(`[]`))
		case "/api/review/rev-1/clip.mp4":
			reqMu.Lock()
			requested = append(requested, r.URL.Path)
			reqMu.Unlock()
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(clipBytes)
		case "/api/events/det-1/snapshot.jpg":
			reqMu.Lock()
			requested = append(requested, r.URL.Path)
			reqMu.Unlock()
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(snapBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	outDir := filepath.Join(tmp, "out")
	endDay := config.Date{Year: 2026, Month: 12, Day: 26}
	maxMB := 45.0
	cfg := config.RecapConfig{
		BaseURL: srv.URL, Day: config.Date{Year: 2026, Month: 12, Day: 20}, EndDay: &endDay,
		TZName: "UTC", Source: "review", Severity: "alert",
		MaxClipSeconds: 15, MaxSizeMB: &maxMB, SnapshotFallback: true, SnapshotSeconds: 2.0,
		OutDir: outDir, FontPath: font, FFmpeg: ffmpeg, FFprobe: ffprobe, HWAccel: "none",
		TitleSeconds: 1.5, EndSeconds: 1.5, XfadeSeconds: 0.4,
	}
	doc, err := RenderRecap(context.Background(), cfg, frigate.NewClient(srv.URL, "", ""), Options{Log: func(string) {}})
	if err != nil {
		t.Fatalf("RenderRecap e2e failed: %v", err)
	}
	mp4 := filepath.Join(outDir, "recap-2026-12-20_to_2026-12-26.mp4")
	info, err := normalize.ProbeClip(context.Background(), ffprobe, mp4)
	if err != nil || info.Width != 1920 || info.Height != 1080 || !info.HasAudio {
		t.Fatalf("unexpected output clip: %+v err=%v", info, err)
	}
	if doc["day"] != "2026-12-20 to 2026-12-26" {
		t.Fatalf("unexpected manifest day: %v", doc["day"])
	}
	reqMu.Lock()
	gotRoutes := append([]string(nil), requested...)
	reqMu.Unlock()
	sort.Strings(gotRoutes)
	wantRoutes := []string{"/api/events/det-1/snapshot.jpg", "/api/review/rev-1/clip.mp4"}
	if !slices.Equal(gotRoutes, wantRoutes) {
		t.Fatalf("unexpected requested routes: %v", gotRoutes)
	}
}

func TestNonUTCSummaryRedactionPartCleanupAndSplitErrors(t *testing.T) {
	ny, err := config.ResolveTZ("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	t0 := float64(time.Date(2026, 12, 31, 20, 0, 0, 0, ny).Unix())
	var summaryTZ string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/events":
			if r.URL.Query().Get("offset") != "0" {
				_, _ = w.Write([]byte(`[]`))
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": "e1", "camera": "cam_a", "label": "person", "start_time": t0, "end_time": t0 + 4, "has_clip": true},
				{"id": "e2", "camera": "cam_b", "label": "car", "start_time": t0 + 10, "end_time": t0 + 14, "has_clip": true},
			})
		case "/api/events/summary":
			mu.Lock()
			summaryTZ = r.URL.Query().Get("timezone")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"day": "2026-12-31", "camera": "cam_a", "label": "person", "count": 2.0},
				{"day": "2026-12-31", "camera": "cam_b", "label": "car", "count": 1.0},
				{"day": "2027-01-01", "camera": "cam_a", "label": "person", "count": 9.0},
			})
		case "/api/events/e1/clip.mp4", "/api/events/e2/clip.mp4":
			_, _ = w.Write([]byte("clip"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	font := cards.ResolveFont("")
	if font == "" {
		t.Skip("no TrueType font installed")
	}

	// Non-UTC EventSummary query & exact single-day count + redacted plan base_url.
	redactedBase := strings.Replace(srv.URL, "http://", "http://user:TOPSECRET@", 1)
	cfg := config.RecapConfig{
		BaseURL: redactedBase, Day: config.Date{Year: 2026, Month: 12, Day: 31}, TZName: "America/New_York",
		Source: "events", MaxClipSeconds: 15, TitleSeconds: 1.5, EndSeconds: 1.5, XfadeSeconds: 0.4,
		HWAccel: "none", OutDir: t.TempDir(), FontPath: font,
	}
	plan, err := PlanRecap(context.Background(), cfg, frigate.NewClient(srv.URL, "", ""), Options{})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotTZ := summaryTZ
	mu.Unlock()
	if gotTZ != "America/New_York" {
		t.Fatalf("expected timezone=America/New_York, got %q", gotTZ)
	}
	stats := plan["stats"].(map[string]any)
	if stats["events"] != 3 {
		t.Fatalf("expected single-day NY count=3 (not double-counted), got %v", stats)
	}
	if strings.Contains(plan["base_url"].(string), "TOPSECRET") {
		t.Fatalf("plan leaked credentials: %v", plan["base_url"])
	}

	// Stale .part MP4 removed when final concat fails.
	failDir := t.TempDir()
	cfg.OutDir = failDir
	var logMu sync.Mutex
	var logs []string
	_, err = RenderRecap(context.Background(), cfg, frigate.NewClient(srv.URL, "", ""), Options{
		Log: func(s string) {
			logMu.Lock()
			logs = append(logs, s)
			logMu.Unlock()
		},
		ProbeClip: func(_ context.Context, _, p string) (normalize.ClipInfo, error) {
			return normalize.ClipInfo{Path: p, Duration: 4, Width: 1280, Height: 720}, nil
		},
		FFmpegVersion: func(context.Context, string) string { return "test" },
		RunCmd: func(_ context.Context, argv []string, what string) error {
			dst := argv[len(argv)-1]
			if err := os.WriteFile(dst, []byte("partial"), 0o644); err != nil {
				return err
			}
			if what == "final concat" {
				return &normalize.RenderError{Message: "boom"}
			}
			return nil
		},
	})
	if err == nil {
		t.Fatal("expected final concat failure")
	}
	if strings.Contains(strings.Join(logs, "\n"), "TOPSECRET") {
		t.Fatalf("render logs leaked credentials: %v", logs)
	}
	entries, _ := os.ReadDir(failDir)
	if len(entries) != 0 {
		t.Fatalf("stale .part file left behind: %v", entries)
	}

	// Split-by-camera aggregates multiple post-render errors with errors.Join.
	badHook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer badHook.Close()
	hookURL := badHook.URL + "/hook"
	cfg.OutDir = t.TempDir()
	cfg.SplitByCamera = true
	cfg.DeliverWebhook = &hookURL
	_, err = RenderRecap(context.Background(), cfg, frigate.NewClient(srv.URL, "", ""), Options{
		Log: func(string) {},
		ProbeClip: func(_ context.Context, _, p string) (normalize.ClipInfo, error) {
			return normalize.ClipInfo{Path: p, Duration: 4, Width: 1280, Height: 720}, nil
		},
		FFmpegVersion: func(context.Context, string) string { return "test" },
		RunCmd: func(_ context.Context, argv []string, _ string) error {
			return os.WriteFile(argv[len(argv)-1], []byte("fake"), 0o644)
		},
	})
	if err == nil {
		t.Fatal("expected joined post-render error")
	}
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &joined) || len(joined.Unwrap()) != 2 {
		t.Fatalf("expected 2 joined postErrors, got %T: %v", err, err)
	}
}
