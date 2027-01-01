package manifest

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"github.com/Booyaka101/frigate-recap/internal/config"
	"github.com/Booyaka101/frigate-recap/internal/frigate"
)

const SchemaVersion = 1

// DayKeysForWindowInTZ returns the YYYY-MM-DD keys overlapped by [start, end) in loc (UTC when nil).
func DayKeysForWindowInTZ(start, end float64, loc *time.Location) map[string]struct{} {
	tz := loc
	if tz == nil {
		tz = time.UTC
	}
	first := time.Unix(int64(math.Floor(start)), 0).In(tz)
	last := time.Unix(int64(math.Floor(end-0.001)), 0).In(tz)
	firstDay := config.Date{Year: first.Year(), Month: first.Month(), Day: first.Day()}
	lastDay := config.Date{Year: last.Year(), Month: last.Month(), Day: last.Day()}
	keys := map[string]struct{}{}
	for cur := firstDay; !cur.After(lastDay); cur = cur.AddDays(1) {
		keys[cur.String()] = struct{}{}
	}
	return keys
}

// DayKeysForWindow returns the UTC YYYY-MM-DD keys overlapped by [start, end).
func DayKeysForWindow(start, end float64) map[string]struct{} {
	return DayKeysForWindowInTZ(start, end, time.UTC)
}

// FilterSummaryRowsInTZ filters /api/events/summary rows against day keys in loc (UTC when nil), camera, and labels.
func FilterSummaryRowsInTZ(rows []map[string]any, start, end float64, loc *time.Location, camera string, labels []string) []map[string]any {
	keys := DayKeysForWindowInTZ(start, end, loc)
	var out []map[string]any
	for _, row := range rows {
		day, _ := row["day"].(string)
		if _, ok := keys[day]; !ok {
			continue
		}
		if camera != "" {
			if c, _ := row["camera"].(string); c != camera {
				continue
			}
		}
		if len(labels) > 0 {
			lbl, _ := row["label"].(string)
			if !slices.Contains(labels, lbl) {
				continue
			}
		}
		out = append(out, row)
	}
	return out
}

// FilterSummaryRows filters /api/events/summary rows against the UTC day keys, camera, and labels.
func FilterSummaryRows(rows []map[string]any, start, end float64, camera string, labels []string) []map[string]any {
	return FilterSummaryRowsInTZ(rows, start, end, time.UTC, camera, labels)
}

// CountSummary totals event counts and distinct cameras across summary rows.
func CountSummary(rows []map[string]any) (int, int) {
	events := 0
	cams := map[string]struct{}{}
	for _, row := range rows {
		switch c := row["count"].(type) {
		case float64:
			events += int(c)
		case int:
			events += c
		case int64:
			events += int(c)
		}
		cam, _ := row["camera"].(string)
		cams[cam] = struct{}{}
	}
	return events, len(cams)
}

// BuildFilters creates the JSON filters object shared by manifests and render plans.
func BuildFilters(cfg config.RecapConfig) map[string]any {
	var sev any
	if s := cfg.EffectiveSeverity(); s != "" {
		sev = s
	}
	var cam any
	if cfg.Camera != "" {
		cam = cfg.Camera
	}
	labels := cfg.Labels
	if labels == nil {
		labels = []string{}
	}
	var zone any
	if cfg.Zone != "" {
		zone = cfg.Zone
	}
	filters := map[string]any{
		"source":           cfg.Source,
		"severity":         sev,
		"camera":           cam,
		"labels":           labels,
		"zone":             zone,
		"min_score":        cfg.MinScore,
		"max_clip_seconds": cfg.MaxClipSeconds,
		"max_clips":        cfg.MaxClips,
		"max_size_mb":      cfg.MaxSizeMB,
	}
	if cfg.SinceTime != nil {
		filters["since"] = cfg.SinceTime.String()
	}
	if cfg.UntilTime != nil {
		filters["until"] = cfg.UntilTime.String()
	}
	if cfg.TrimOverlaps {
		filters["trim_overlaps"] = true
	}
	if cfg.SnapshotFallback {
		filters["snapshot_fallback"] = true
	}
	return filters
}

// BuildInput bundles all inputs for BuildManifest.
type BuildInput struct {
	Cfg              config.RecapConfig
	Included         []frigate.RecapEvent
	Skipped          []frigate.SkippedEvent
	Stats            map[string]any
	OutputFile       string
	OutputDuration   *float64
	ExpectedDuration *float64
	Note             string
	Versions         map[string]string
	ClipSeconds      map[string]float64
	TrimStarts       map[string]float64
	WallSeconds      *float64
	Encoder          string
	HWDecode         bool
}

// BuildManifest constructs the schema v1 recap manifest JSON document.
func BuildManifest(in BuildInput) map[string]any {
	perCam := map[string]map[string]int{}
	perLabel := map[string]int{}
	ensureCam := func(name string) map[string]int {
		m, ok := perCam[name]
		if !ok {
			m = map[string]int{"included": 0, "skipped": 0}
			perCam[name] = m
		}
		return m
	}
	for _, ev := range in.Included {
		ensureCam(ev.Camera)["included"]++
		perLabel[ev.Label]++
	}
	for _, sk := range in.Skipped {
		ensureCam(sk.Event.Camera)["skipped"]++
	}

	sortedCam := make(map[string]any, len(perCam))
	camNames := make([]string, 0, len(perCam))
	for k := range perCam {
		camNames = append(camNames, k)
	}
	sort.Strings(camNames)
	for _, name := range camNames {
		sortedCam[name] = perCam[name]
	}

	sortedLbl := make(map[string]any, len(perLabel))
	lblNames := make([]string, 0, len(perLabel))
	for k := range perLabel {
		lblNames = append(lblNames, k)
	}
	sort.Strings(lblNames)
	for _, name := range lblNames {
		sortedLbl[name] = perLabel[name]
	}

	incList := make([]map[string]any, 0, len(in.Included))
	for _, ev := range in.Included {
		zones := ev.Zones
		if zones == nil {
			zones = []string{}
		}
		var durVal any
		if d := ev.Duration(); d != nil {
			durVal = config.RoundDecimals(*d, 3)
		}
		var clipVal any
		if cs, ok := in.ClipSeconds[ev.ID]; ok {
			clipVal = config.RoundDecimals(cs, 3)
		}
		item := map[string]any{
			"id":               ev.ID,
			"camera":           ev.Camera,
			"label":            ev.Label,
			"zones":            zones,
			"start_time":       ev.StartTime,
			"end_time":         ev.EndTime,
			"duration_seconds": durVal,
			"clip_seconds":     clipVal,
			"score":            ev.Score,
		}
		if ev.UsesSnapshot() {
			item["media"] = "snapshot"
		}
		if ts := in.TrimStarts[ev.ID]; ts > 0 {
			item["trim_start_seconds"] = config.RoundDecimals(ts, 3)
		}
		if ev.Severity != "" {
			item["severity"] = ev.Severity
		}
		if ev.Title != "" {
			item["title"] = ev.Title
		}
		if ev.Description != "" {
			item["description"] = ev.Description
		}
		if len(ev.SubLabels) > 0 {
			item["sub_labels"] = ev.SubLabels
		}
		incList = append(incList, item)
	}

	skipList := make([]map[string]any, 0, len(in.Skipped))
	for _, sk := range in.Skipped {
		skipList = append(skipList, map[string]any{
			"id":     sk.Event.ID,
			"camera": sk.Event.Camera,
			"label":  sk.Event.Label,
			"reason": sk.Reason,
		})
	}

	var outDur, expDur, wall any
	if in.OutputDuration != nil {
		outDur = config.RoundDecimals(*in.OutputDuration, 3)
	}
	if in.ExpectedDuration != nil {
		expDur = config.RoundDecimals(*in.ExpectedDuration, 3)
	}
	if in.WallSeconds != nil {
		wall = config.RoundDecimals(*in.WallSeconds, 1)
	}
	encoder := in.Encoder
	if encoder == "" {
		encoder = "libx264"
	}

	doc := map[string]any{
		"schema_version":    SchemaVersion,
		"generated_at":      time.Now().UTC().Format(time.RFC3339),
		"frigate_url":       config.RedactBaseURL(in.Cfg.BaseURL),
		"day":               in.Cfg.DateLabel(),
		"timezone":          orLocal(in.Cfg.TZName),
		"encoder":           encoder,
		"hwaccel_requested": in.Cfg.HWAccel,
		"filters":           BuildFilters(in.Cfg),
		"stats":             in.Stats,
		"wall_seconds":      wall,
		"included":          incList,
		"skipped":           skipList,
		"per_camera":        sortedCam,
		"per_label":         sortedLbl,
		"output": map[string]any{
			"file":                      in.OutputFile,
			"duration_seconds":          outDur,
			"expected_duration_seconds": expDur,
			"width":                     config.OutWidth,
			"height":                    config.OutHeight,
			"fps":                       config.OutFPS,
		},
	}
	if in.Cfg.IsMultiDay() {
		doc["date_range"] = map[string]any{
			"from": in.Cfg.Day.String(),
			"to":   in.Cfg.EffectiveEndDay().String(),
			"days": in.Cfg.DayCount(),
		}
	}
	if in.HWDecode {
		doc["hwdecode"] = true
	}
	if len(in.Versions) > 0 {
		doc["versions"] = in.Versions
	}
	if in.Note != "" {
		doc["note"] = in.Note
	}
	return doc
}

func orLocal(tz string) string {
	if tz == "" {
		return "local"
	}
	return tz
}

// Write atomically serializes manifest data as indented UTF-8 JSON with unescaped HTML characters.
func Write(path string, data map[string]any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".manifest-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
