package frigate

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Booyaka101/frigate-recap/internal/config"
)

const (
	SkipNoClip          = "has_clip false"
	SkipInProgress      = "event still in progress (no end_time)"
	SkipOutOfWindow     = "starts outside the requested day"
	SkipTimeWindow      = "outside --since/--until time window"
	SkipSeverityFilter  = "outside --severity filter"
	SkipCameraFilter    = "outside --camera filter"
	SkipLabelFilter     = "outside --label filter"
	SkipZoneFilter      = "outside --zone filter"
	SkipLowScore        = "score below --min-score"
	SkipMaxClips        = "exceeded --max-clips budget"
	SkipDownloadFailed  = "clip download failed after retries"
	SkipSnapshotFailed  = "snapshot download failed after retries"
	SkipOverlapSubsumed = "fully covered by previous clip overlap"
	SkipProbeFailed     = "clip could not be probed"
	SkipTooShort        = "clip shorter than the crossfade window"
)

// ErrorKind distinguishes exit-code classes for Frigate client failures.
type ErrorKind int

const (
	ErrAPI ErrorKind = iota
	ErrAuth
	ErrUnreachable
)

// Error represents a one-line Frigate client failure suitable for cron logs.
type Error struct {
	Kind    ErrorKind
	Message string
}

func (e *Error) Error() string { return e.Message }

// RecapEvent normalizes legacy /api/events items and /api/review items.
type RecapEvent struct {
	ID          string
	Camera      string
	Label       string
	Zones       []string
	StartTime   float64
	EndTime     *float64
	HasClip     bool
	HasSnapshot bool
	Score       *float64
	Source      string
	Severity    string
	Objects     []string
	Title       string
	Description string
	SubLabels   []string
	DetectionID string
}

func (e RecapEvent) UsesSnapshot() bool {
	return !e.HasClip && e.HasSnapshot
}

func (e RecapEvent) Duration() *float64 {
	if e.EndTime == nil {
		return nil
	}
	d := math.Max(0, *e.EndTime-e.StartTime)
	return &d
}

// SkippedEvent records an excluded event and its human-readable skip reason.
type SkippedEvent struct {
	Event  RecapEvent
	Reason string
}

func cleanText(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func asFloatPtr(v any) *float64 {
	if v == nil {
		return nil
	}
	f, ok := config.AsFloat(v)
	if !ok {
		return nil
	}
	return &f
}

func asBool(v any) bool {
	b, ok := v.(bool)
	return ok && b
}

func filterStringSlice(v any, skipFalse bool) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if item == nil || (skipFalse && item == false) {
			continue
		}
		if s := fmt.Sprint(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func asStringSlice(v any) []string { return filterStringSlice(v, true) }

func asNonEmptyStringSlice(v any) []string { return filterStringSlice(v, false) }

func parseSubLabels(v any) []string {
	if v == nil {
		return nil
	}
	if s, ok := v.(string); ok {
		if c := strings.TrimSpace(s); c != "" {
			return []string{c}
		}
		return nil
	}
	items, ok := v.([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	// Frigate encodes single sub_label as [label, score|null].
	if len(items) == 2 {
		if first, ok := items[0].(string); ok {
			_, isNum := config.AsFloat(items[1])
			if items[1] == nil || isNum {
				if c := strings.TrimSpace(first); c != "" {
					return []string{c}
				}
				return nil
			}
		}
	}
	var out []string
	for _, item := range items {
		candidate := item
		if sub, ok := item.([]any); ok && len(sub) > 0 {
			candidate = sub[0]
		}
		if c := cleanText(candidate); c != "" && !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

func extractGenAIMetadata(raw, data map[string]any) (string, string) {
	meta := asMap(data["metadata"])
	title := cleanText(meta["title"])
	desc := firstNonEmpty(
		cleanText(data["description"]),
		cleanText(meta["shortSummary"]),
		cleanText(meta["description"]),
		cleanText(meta["scene"]),
		cleanText(raw["description"]),
	)
	return title, desc
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstPresent(vals ...any) any {
	for _, v := range vals {
		if v != nil && v != "" && v != false {
			if s, ok := v.([]any); ok && len(s) == 0 {
				continue
			}
			return v
		}
	}
	return nil
}

// FromAPI parses a legacy /api/events JSON object.
func FromAPI(raw map[string]any) RecapEvent {
	data := asMap(raw["data"])
	title, desc := extractGenAIMetadata(raw, data)
	label := fmt.Sprint(orDefault(raw["label"], ""))
	start, _ := config.AsFloat(raw["start_time"])
	var objs []string
	if label != "" {
		objs = []string{label}
	}
	return RecapEvent{
		ID:          fmt.Sprint(orDefault(raw["id"], "")),
		Camera:      fmt.Sprint(orDefault(raw["camera"], "")),
		Label:       label,
		Zones:       asStringSlice(raw["zones"]),
		StartTime:   start,
		EndTime:     asFloatPtr(raw["end_time"]),
		HasClip:     asBool(raw["has_clip"]),
		HasSnapshot: asBool(raw["has_snapshot"]),
		Score:       asFloatPtr(data["score"]),
		Source:      "events",
		Objects:     objs,
		Title:       title,
		Description: desc,
		SubLabels:   parseSubLabels(firstPresent(raw["sub_label"], data["sub_label"], data["sub_labels"])),
	}
}

// FromReview parses a /api/review JSON object.
func FromReview(raw map[string]any) RecapEvent {
	data := asMap(raw["data"])
	title, desc := extractGenAIMetadata(raw, data)
	severity := cleanText(raw["severity"])
	objects := asNonEmptyStringSlice(data["objects"])
	rawZones := data["zones"]
	if rawZones == nil {
		rawZones = raw["zones"]
	}
	if z, ok := rawZones.([]any); ok && len(z) == 0 && raw["zones"] != nil {
		rawZones = raw["zones"]
	}
	zones := asNonEmptyStringSlice(rawZones)
	label := ""
	if len(objects) > 0 {
		label = objects[0]
	} else {
		label = firstNonEmpty(fmt.Sprint(orDefault(raw["label"], "")), severity)
	}
	score := asFloatPtr(data["score"])
	if score == nil {
		if data["top_score"] != nil {
			score = asFloatPtr(data["top_score"])
		} else {
			score = asFloatPtr(raw["score"])
		}
	}
	hasClip := true
	if rawClip, exists := raw["has_clip"]; exists && rawClip != nil {
		hasClip = asBool(rawClip)
	}
	detID := ""
	if dets, ok := data["detections"].([]any); ok {
		for _, d := range dets {
			if c := cleanText(d); c != "" {
				detID = c
				break
			}
		}
	}
	hasSnap := asBool(raw["has_snapshot"]) || cleanText(raw["thumb_path"]) != "" || detID != ""
	start, _ := config.AsFloat(raw["start_time"])
	return RecapEvent{
		ID:          fmt.Sprint(orDefault(raw["id"], "")),
		Camera:      fmt.Sprint(orDefault(raw["camera"], "")),
		Label:       label,
		Zones:       zones,
		StartTime:   start,
		EndTime:     asFloatPtr(raw["end_time"]),
		HasClip:     hasClip,
		HasSnapshot: hasSnap,
		Score:       score,
		Source:      "review",
		Severity:    severity,
		Objects:     objects,
		Title:       title,
		Description: desc,
		SubLabels:   parseSubLabels(firstPresent(data["sub_labels"], raw["sub_label"])),
		DetectionID: detID,
	}
}

func orDefault(v any, fallback any) any {
	if v == nil {
		return fallback
	}
	return v
}

func sortChronological(events []RecapEvent) {
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].StartTime != events[j].StartTime {
			return events[i].StartTime < events[j].StartTime
		}
		return events[i].ID < events[j].ID
	})
}

func scoreOrZero(e RecapEvent) float64 {
	if e.Score == nil {
		return 0
	}
	return *e.Score
}

func durationOrZero(e RecapEvent) float64 {
	if d := e.Duration(); d != nil {
		return *d
	}
	return 0
}

// ApplyMaxClips retains at most maxClips events ranked by (alert, score, duration),
// then restores chronological (start_time, id) order.
func ApplyMaxClips(included []RecapEvent, maxClips *int) ([]RecapEvent, []SkippedEvent) {
	if maxClips == nil || len(included) <= *maxClips {
		return included, nil
	}
	ranked := make([]RecapEvent, len(included))
	copy(ranked, included)
	sortChronological(ranked)
	sort.SliceStable(ranked, func(i, j int) bool {
		aAlert := ranked[i].Severity == "alert"
		bAlert := ranked[j].Severity == "alert"
		if aAlert != bAlert {
			return aAlert
		}
		aScore, bScore := scoreOrZero(ranked[i]), scoreOrZero(ranked[j])
		if aScore != bScore {
			return aScore > bScore
		}
		return durationOrZero(ranked[i]) > durationOrZero(ranked[j])
	})
	kept := make([]RecapEvent, *maxClips)
	copy(kept, ranked[:*maxClips])
	sortChronological(kept)

	droppedEvents := make([]RecapEvent, len(ranked)-*maxClips)
	copy(droppedEvents, ranked[*maxClips:])
	sortChronological(droppedEvents)
	dropped := make([]SkippedEvent, len(droppedEvents))
	for i, e := range droppedEvents {
		dropped[i] = SkippedEvent{Event: e, Reason: SkipMaxClips}
	}
	return kept, dropped
}

func inTimeOfDayWindow(ts float64, since, until *config.TimeOfDay, loc *time.Location) bool {
	if since == nil && until == nil {
		return true
	}
	tz := loc
	if tz == nil {
		tz = time.Local
	}
	sec := int64(math.Floor(ts))
	local := time.Unix(sec, 0).In(tz)
	tod := local.Hour()*3600 + local.Minute()*60 + local.Second()
	if since != nil && until != nil {
		s, u := since.TotalSeconds(), until.TotalSeconds()
		if s < u {
			return tod >= s && tod < u
		}
		return tod >= s || tod < u
	}
	if since != nil {
		return tod >= since.TotalSeconds()
	}
	return tod < until.TotalSeconds()
}

// SelectOptions configures client-side event filtering.
type SelectOptions struct {
	WindowStart      float64
	WindowEnd        float64
	Camera           string
	Labels           []string
	Zone             string
	MinScore         *float64
	Source           string
	Severity         string
	MaxClips         *int
	SnapshotFallback bool
	SinceTime        *config.TimeOfDay
	UntilTime        *config.TimeOfDay
	TZ               *time.Location
	ApplyTimeFilter  bool
}

// SelectEvents applies every filter client-side, deduplicating by id and sorting by (start_time, id).
func SelectEvents(rawEvents []map[string]any, opts SelectOptions) ([]RecapEvent, []SkippedEvent) {
	var included []RecapEvent
	var skipped []SkippedEvent
	seen := make(map[string]struct{}, len(rawEvents))
	parser := FromAPI
	if opts.Source == "review" {
		parser = FromReview
	}

	for _, raw := range rawEvents {
		event := parser(raw)
		if _, dup := seen[event.ID]; dup {
			continue
		}
		seen[event.ID] = struct{}{}

		eventLabels := event.Objects
		if len(eventLabels) == 0 && event.Label != "" {
			eventLabels = []string{event.Label}
		}

		switch {
		case !(opts.WindowStart <= event.StartTime && event.StartTime < opts.WindowEnd):
			skipped = append(skipped, SkippedEvent{event, SkipOutOfWindow})
		case opts.ApplyTimeFilter && !inTimeOfDayWindow(event.StartTime, opts.SinceTime, opts.UntilTime, opts.TZ):
			skipped = append(skipped, SkippedEvent{event, SkipTimeWindow})
		case opts.Source == "review" && opts.Severity != "" && opts.Severity != "all" && event.Severity != opts.Severity:
			skipped = append(skipped, SkippedEvent{event, SkipSeverityFilter})
		case opts.Camera != "" && event.Camera != opts.Camera:
			skipped = append(skipped, SkippedEvent{event, SkipCameraFilter})
		case len(opts.Labels) > 0 && !anyOverlap(opts.Labels, eventLabels):
			skipped = append(skipped, SkippedEvent{event, SkipLabelFilter})
		case opts.Zone != "" && !slices.Contains(event.Zones, opts.Zone):
			skipped = append(skipped, SkippedEvent{event, SkipZoneFilter})
		case !event.HasClip && !(opts.SnapshotFallback && event.HasSnapshot):
			skipped = append(skipped, SkippedEvent{event, SkipNoClip})
		case event.EndTime == nil && event.HasClip:
			skipped = append(skipped, SkippedEvent{event, SkipInProgress})
		case opts.MinScore != nil && (event.Score == nil || *event.Score < *opts.MinScore):
			skipped = append(skipped, SkippedEvent{event, SkipLowScore})
		default:
			included = append(included, event)
		}
	}

	sortChronological(included)
	included, budgetSkipped := ApplyMaxClips(included, opts.MaxClips)
	skipped = append(skipped, budgetSkipped...)
	return included, skipped
}

func anyOverlap(want, have []string) bool {
	return slices.ContainsFunc(want, func(w string) bool {
		return slices.Contains(have, w)
	})
}

// FormatTS trims trailing fractional zeros matching Frigate URL templates.
func FormatTS(v float64) string {
	s := fmt.Sprintf("%.3f", v)
	s = strings.TrimRight(s, "0")
	return strings.TrimRight(s, ".")
}
