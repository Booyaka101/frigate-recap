package manifest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Booyaka101/frigate-recap/internal/config"
	"github.com/Booyaka101/frigate-recap/internal/frigate"
)

func TestFilterSummaryAndBuildManifest(t *testing.T) {
	rows := []map[string]any{
		{"day": "2026-12-19", "camera": "front_door", "label": "person", "count": 5.0},
		{"day": "2026-12-20", "camera": "front_door", "label": "person", "count": 2.0},
		{"day": "2026-12-26", "camera": "driveway", "label": "car", "count": 3.0},
		{"day": "2026-12-27", "camera": "front_door", "label": "person", "count": 4.0},
	}
	loc, err := config.ResolveTZ("UTC")
	if err != nil {
		t.Fatal(err)
	}
	start, end, err := config.DateRangeWindow(config.Date{Year: 2026, Month: 12, Day: 20}, config.Date{Year: 2026, Month: 12, Day: 26}, loc, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	kept := FilterSummaryRows(rows, start, end, "", nil)
	evCount, camCount := CountSummary(kept)
	if len(kept) != 2 || evCount != 5 || camCount != 2 {
		t.Fatalf("unexpected summary filter: len=%d ev=%d cam=%d", len(kept), evCount, camCount)
	}

	endDay := config.Date{Year: 2026, Month: 12, Day: 26}
	evEnd := 1797757208.0
	score := 0.91
	outDur := 12.3456
	expDur := 12.3
	wall := 4.56
	doc := BuildManifest(BuildInput{
		Cfg: config.RecapConfig{
			BaseURL:        "http://frigate.test",
			Day:            config.Date{Year: 2026, Month: 12, Day: 20},
			EndDay:         &endDay,
			Source:         "review",
			Severity:       "alert",
			MaxClipSeconds: 15,
			HWAccel:        "auto",
			TZName:         "UTC",
		},
		Included: []frigate.RecapEvent{{
			ID: "r1", Camera: "front_door", Label: "person",
			StartTime: 1797757200, EndTime: &evEnd, HasClip: true, Score: &score,
			Severity: "alert", Title: "A < B",
		}},
		Skipped:          []frigate.SkippedEvent{{Event: frigate.RecapEvent{ID: "s1", Camera: "driveway", Label: "car"}, Reason: frigate.SkipLowScore}},
		Stats:            map[string]any{"events": 1, "cameras": 1, "source": "review"},
		OutputFile:       "out.mp4",
		OutputDuration:   &outDur,
		ExpectedDuration: &expDur,
		ClipSeconds:      map[string]float64{"r1": 8.0},
		TrimStarts:       map[string]float64{"r1": 1.25},
		WallSeconds:      &wall,
		Encoder:          "h264_nvenc",
		HWDecode:         true,
	})
	if doc["date_range"] == nil || doc["hwdecode"] != true {
		t.Fatalf("missing multi-day or hwdecode fields: %+v", doc)
	}
	outPath := filepath.Join(t.TempDir(), "manifest.json")
	if err := Write(outPath, doc); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(raw) {
		t.Fatalf("invalid manifest JSON: %s", raw)
	}
	if bytes.Contains(raw, []byte(`\u003c`)) {
		t.Fatalf("manifest escaped '<': %s", raw)
	}

	// BaseURL userinfo redaction and atomic write overwrite without leftover temp files.
	redDoc := BuildManifest(BuildInput{
		Cfg: config.RecapConfig{
			BaseURL: "https://admin:secret@frigate.lan:8971/",
			Day:     config.Date{Year: 2026, Month: 12, Day: 31},
			TZName:  "America/New_York",
		},
	})
	if redDoc["frigate_url"] != "https://frigate.lan:8971" {
		t.Fatalf("frigate_url leaked credentials: %v", redDoc["frigate_url"])
	}
	tmpDir := t.TempDir()
	target := filepath.Join(tmpDir, "recap.json")
	if err := Write(target, map[string]any{"v": 1}); err != nil {
		t.Fatal(err)
	}
	if err := Write(target, redDoc); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "recap.json" {
		t.Fatalf("unexpected files after atomic write: %v err=%v", entries, err)
	}

	// Non-UTC day key filtering prevents double-counting across two UTC dates.
	ny, err := config.ResolveTZ("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	nyStart, nyEnd, err := config.DateRangeWindow(config.Date{Year: 2026, Month: 12, Day: 31}, config.Date{Year: 2026, Month: 12, Day: 31}, ny, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	nyRows := []map[string]any{
		{"day": "2026-12-31", "camera": "front_door", "label": "person", "count": 3.0},
		{"day": "2027-01-01", "camera": "front_door", "label": "person", "count": 7.0},
	}
	evNY, _ := CountSummary(FilterSummaryRowsInTZ(nyRows, nyStart, nyEnd, ny, "", nil))
	if evNY != 3 {
		t.Fatalf("expected 3 events for NY 2026-12-31, got %d", evNY)
	}
}
