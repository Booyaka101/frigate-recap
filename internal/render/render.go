package render

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Booyaka101/frigate-recap/internal/cards"
	"github.com/Booyaka101/frigate-recap/internal/config"
	"github.com/Booyaka101/frigate-recap/internal/deliver"
	"github.com/Booyaka101/frigate-recap/internal/frigate"
	"github.com/Booyaka101/frigate-recap/internal/manifest"
	"github.com/Booyaka101/frigate-recap/internal/mqtt"
	"github.com/Booyaka101/frigate-recap/internal/normalize"
)

const (
	DownloadWorkers = 4
	CaptionMaxChars = 60
	MaxGraphLength  = 30000
)

// CommandRunner executes ffmpeg commands; overridable in unit tests.
type CommandRunner func(ctx context.Context, argv []string, what string) error

// Options injects optional test hooks and logging into PlanRecap / RenderRecap.
type Options struct {
	Log           func(string)
	KeepWork      bool
	RunCmd        CommandRunner
	ProbeClip     func(ctx context.Context, ffprobe, path string) (normalize.ClipInfo, error)
	ProbeHWAccel  func(ctx context.Context, ffmpeg, mode, vaapiDevice string, hwdecode bool, logFn func(string)) (normalize.VideoEncoder, error)
	FFmpegVersion func(ctx context.Context, ffmpeg string) string
	DeliveryOpts  deliver.Options
	DeliveryEnv   map[string]string
	MQTTEnv       map[string]string
	MQTTTimeout   time.Duration
}

func (o Options) logFn() func(string) {
	if o.Log != nil {
		return o.Log
	}
	return func(s string) { fmt.Println(s) }
}

func (o Options) runCmd(ctx context.Context, argv []string, what string) error {
	if o.RunCmd != nil {
		return o.RunCmd(ctx, argv, what)
	}
	return defaultRunCmd(ctx, argv, what)
}

func (o Options) probeClip(ctx context.Context, ffprobe, path string) (normalize.ClipInfo, error) {
	if o.ProbeClip != nil {
		return o.ProbeClip(ctx, ffprobe, path)
	}
	return normalize.ProbeClip(ctx, ffprobe, path)
}

func (o Options) probeHWAccel(ctx context.Context, cfg config.RecapConfig, logFn func(string)) (normalize.VideoEncoder, error) {
	if o.ProbeHWAccel != nil {
		return o.ProbeHWAccel(ctx, cfg.FFmpeg, cfg.HWAccel, cfg.VAAPIDevice, cfg.HWDecode, logFn)
	}
	return normalize.ProbeHWAccel(ctx, cfg.FFmpeg, cfg.HWAccel, cfg.VAAPIDevice, cfg.HWDecode, "", logFn, nil)
}

func (o Options) ffmpegVersion(ctx context.Context, ffmpeg string) string {
	if o.FFmpegVersion != nil {
		return o.FFmpegVersion(ctx, ffmpeg)
	}
	return FFmpegVersion(ctx, ffmpeg)
}

func defaultRunCmd(ctx context.Context, argv []string, what string) error {
	pctx, cancel := context.WithTimeout(ctx, 1800*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, argv[0], argv[1:]...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(pctx.Err(), context.DeadlineExceeded) {
			return &normalize.RenderError{Message: what + " timed out"}
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			detail := fmt.Sprintf("exit %d", ee.ExitCode())
			if s := strings.TrimSpace(stderr.String()); s != "" {
				lines := strings.Split(s, "\n")
				detail = strings.TrimSpace(lines[len(lines)-1])
			}
			return &normalize.RenderError{Message: fmt.Sprintf("%s failed: %s", what, detail)}
		}
		return &normalize.RenderError{Message: fmt.Sprintf("cannot run %q for %s: %v", argv[0], what, err)}
	}
	return nil
}

// FFmpegVersion returns the first line of `ffmpeg -version`, or "unknown".
func FFmpegVersion(ctx context.Context, ffmpeg string) string {
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(pctx, ffmpeg, "-version").Output()
	if err != nil || len(out) == 0 {
		return "unknown"
	}
	line, _, _ := strings.Cut(string(out), "\n")
	if trimmed := strings.TrimSpace(line); trimmed != "" {
		return trimmed
	}
	return "unknown"
}

// SanitizeCaption normalizes a GenAI title/description or sub-label into one line <= maxChars runes.
func SanitizeCaption(text string, maxChars int) string {
	cleaned := config.StripControlChars(text)
	runes := []rune(cleaned)
	if len(runes) <= maxChars {
		return cleaned
	}
	if maxChars <= 3 {
		return string(runes[:maxChars])
	}
	return strings.TrimRight(string(runes[:maxChars-3]), " \t\n\r") + "..."
}

// EscapeDrawtext escapes ffmpeg drawtext special characters (\, :, ', %).
func EscapeDrawtext(text string) string {
	return strings.NewReplacer(
		`\`, `\\`,
		`:`, `\:`,
		`'`, `\'`,
		`%`, `\%`,
	).Replace(text)
}

// EscapeFilterPath escapes a font or textfile path for ffmpeg's two-pass filter parser.
func EscapeFilterPath(raw string) string {
	norm := strings.ReplaceAll(raw, `\`, `/`)
	norm = strings.ReplaceAll(norm, `'`, `'\\\''`)
	return strings.ReplaceAll(norm, `:`, `\:`)
}

// DrawtextFilter constructs the burned-in lower-third drawtext filter string.
func DrawtextFilter(fontPath, textfilePath string) string {
	return fmt.Sprintf(
		"drawtext=fontfile='%s':textfile='%s':expansion=none:fontcolor=white:fontsize=36:box=1:boxcolor=black@0.45:boxborderw=14:x=(w-text_w)/2:y=h-text_h-40",
		EscapeFilterPath(fontPath),
		EscapeFilterPath(textfilePath),
	)
}

// LowerThird builds the lower-third text burned onto one clip or snapshot segment.
func LowerThird(ev frigate.RecapEvent, loc *time.Location, includeDate, escape bool) string {
	tz := loc
	if tz == nil {
		tz = time.Local
	}
	when := time.Unix(int64(math.Floor(ev.StartTime)), 0).In(tz)
	stamp := when.Format("15:04")
	if includeDate {
		stamp = when.Format("01-02 15:04")
	}
	base := fmt.Sprintf("%s %s - %s", stamp, config.StripControlChars(ev.Camera), config.StripControlChars(ev.Label))
	rawCaption := ev.Title
	if rawCaption == "" {
		rawCaption = ev.Description
	}
	if rawCaption == "" && len(ev.SubLabels) > 0 {
		rawCaption = strings.Join(ev.SubLabels, ", ")
	}
	text := base
	if rawCaption != "" {
		if capText := SanitizeCaption(rawCaption, CaptionMaxChars); capText != "" {
			text = base + " | " + capText
		}
	}
	if escape {
		return EscapeDrawtext(text)
	}
	return text
}

// FilterSummaryLine renders active filters as a single title-card annotation line.
func FilterSummaryLine(cfg config.RecapConfig) string {
	var parts []string
	if cfg.Source == "review" {
		parts = append(parts, "source=review")
		if sev := cfg.EffectiveSeverity(); sev != "" && sev != "all" {
			parts = append(parts, "severity="+sev)
		}
	}
	if cfg.SinceTime != nil && cfg.UntilTime != nil {
		parts = append(parts, "window="+cfg.SinceTime.String()+"-"+cfg.UntilTime.String())
	} else if cfg.SinceTime != nil {
		parts = append(parts, "since="+cfg.SinceTime.String())
	} else if cfg.UntilTime != nil {
		parts = append(parts, "until="+cfg.UntilTime.String())
	}
	if cfg.Camera != "" {
		parts = append(parts, "camera="+cfg.Camera)
	}
	if len(cfg.Labels) > 0 {
		parts = append(parts, "labels="+strings.Join(cfg.Labels, ","))
	}
	if cfg.Zone != "" {
		parts = append(parts, "zone="+cfg.Zone)
	}
	if cfg.MinScore != nil {
		parts = append(parts, "min_score="+config.FormatCompactFloat(*cfg.MinScore))
	}
	if cfg.MaxClips != nil {
		parts = append(parts, "max_clips="+strconv.Itoa(*cfg.MaxClips))
	}
	if len(parts) == 0 {
		return ""
	}
	return "filtered: " + strings.Join(parts, ", ")
}

// Segment describes one planned segment in chronological render order.
type Segment struct {
	Kind               string
	Duration           float64
	DurationIsEstimate bool
	LowerThird         string
	HasLowerThird      bool
	Event              *frigate.RecapEvent
	TrimStart          float64
	Media              string // clip | snapshot
}

func (s Segment) ToMap() map[string]any {
	var lt any
	if s.HasLowerThird {
		lt = s.LowerThird
	}
	m := map[string]any{
		"kind":                 s.Kind,
		"duration":             config.RoundDecimals(s.Duration, 3),
		"duration_is_estimate": s.DurationIsEstimate,
		"lower_third":          lt,
	}
	if s.Event != nil {
		m["event_id"] = s.Event.ID
		m["camera"] = s.Event.Camera
		m["label"] = s.Event.Label
		m["start_time"] = s.Event.StartTime
		if s.Event.Severity != "" {
			m["severity"] = s.Event.Severity
		}
		if s.Media == "snapshot" {
			m["media"] = "snapshot"
		}
		if s.TrimStart > 0 {
			m["trim_start_seconds"] = config.RoundDecimals(s.TrimStart, 3)
		}
	}
	return m
}

func overlapTrimForEvent(ev frigate.RecapEvent, lastEndByCam map[string]float64, preCapture float64) float64 {
	prevEnd, ok := lastEndByCam[ev.Camera]
	if !ok {
		return 0
	}
	if preCapture < 0 {
		preCapture = 0
	}
	clipStart := ev.StartTime - preCapture
	if prevEnd <= clipStart {
		return 0
	}
	return prevEnd - clipStart
}

// PlanSegments creates the chronological segment list with estimated event-clock durations.
func PlanSegments(
	included []frigate.RecapEvent,
	maxClipSeconds, titleSeconds, endSeconds float64,
	loc *time.Location,
	includeDate, trimOverlaps bool,
	preCaptureSeconds, snapshotSeconds float64,
) ([]Segment, []frigate.SkippedEvent) {
	if len(included) == 0 {
		return []Segment{{Kind: "quiet", Duration: config.QuietSeconds}}, nil
	}
	segments := []Segment{{Kind: "title", Duration: titleSeconds}}
	var skipped []frigate.SkippedEvent
	lastEnd := map[string]float64{}

	for i := range included {
		ev := included[i]
		if ev.UsesSnapshot() {
			evCopy := ev
			segments = append(segments, Segment{
				Kind:          "clip",
				Duration:      snapshotSeconds,
				LowerThird:    LowerThird(ev, loc, includeDate, false),
				HasLowerThird: true,
				Event:         &evCopy,
				Media:         "snapshot",
			})
			continue
		}
		durPtr := ev.Duration()
		if durPtr == nil {
			skipped = append(skipped, frigate.SkippedEvent{Event: ev, Reason: frigate.SkipProbeFailed})
			continue
		}
		dur := *durPtr
		trimStart := 0.0
		if trimOverlaps {
			trimStart = overlapTrimForEvent(ev, lastEnd, preCaptureSeconds)
			if trimStart > 0 {
				remaining := (dur + preCaptureSeconds) - trimStart
				if remaining < config.MinClipSeconds {
					skipped = append(skipped, frigate.SkippedEvent{Event: ev, Reason: frigate.SkipOverlapSubsumed})
					continue
				}
				if remaining < dur {
					dur = remaining
				}
			}
		}
		clipped := math.Min(dur, maxClipSeconds)
		if clipped < config.MinClipSeconds {
			skipped = append(skipped, frigate.SkippedEvent{Event: ev, Reason: frigate.SkipTooShort})
			continue
		}
		if ev.EndTime != nil {
			if prev, ok := lastEnd[ev.Camera]; !ok || *ev.EndTime > prev {
				lastEnd[ev.Camera] = *ev.EndTime
			}
		}
		evCopy := ev
		segments = append(segments, Segment{
			Kind:               "clip",
			Duration:           clipped,
			DurationIsEstimate: true,
			LowerThird:         LowerThird(ev, loc, includeDate, false),
			HasLowerThird:      true,
			Event:              &evCopy,
			TrimStart:          trimStart,
			Media:              "clip",
		})
	}
	if len(segments) == 1 {
		return []Segment{{Kind: "quiet", Duration: config.QuietSeconds}}, skipped
	}
	segments = append(segments, Segment{Kind: "end", Duration: endSeconds})
	return segments, skipped
}

// TotalDuration returns the combined runtime after subtracting crossfade overlap joins.
func TotalDuration(durations []float64, xfade float64) float64 {
	if len(durations) == 0 {
		return 0
	}
	sum := 0.0
	for _, d := range durations {
		sum += d
	}
	joins := len(durations) - 1
	total := sum - float64(joins)*xfade
	if total < 0 {
		return 0
	}
	return total
}

// XfadeGraphs builds the video xfade and audio acrossfade filter graphs.
func XfadeGraphs(durations []float64, xfade float64) (string, string, error) {
	if len(durations) < 2 {
		return "", "", &normalize.RenderError{Message: "xfade needs at least two segments"}
	}
	var vParts, aParts []string
	prevV, prevA := "[0:v]", "[0:a]"
	consumed := durations[0]
	for i := 1; i < len(durations); i++ {
		offset := consumed - xfade
		if offset <= 0 {
			return "", "", &normalize.RenderError{
				Message: fmt.Sprintf("crossfade offset %.3fs is not positive; segments too short", offset),
			}
		}
		outV := fmt.Sprintf("[v%d]", i)
		outA := fmt.Sprintf("[a%d]", i)
		if i == len(durations)-1 {
			outV = "[vout]"
			outA = "[aout]"
		}
		vParts = append(vParts, fmt.Sprintf("%s[%d:v]xfade=transition=fade:duration=%.3f:offset=%.3f%s", prevV, i, xfade, offset, outV))
		aParts = append(aParts, fmt.Sprintf("%s[%d:a]acrossfade=d=%.3f%s", prevA, i, xfade, outA))
		prevV, prevA = outV, outA
		consumed = consumed + durations[i] - xfade
	}
	return strings.Join(vParts, ";"), strings.Join(aParts, ";"), nil
}

// CardCommand builds the ffmpeg argv converting a card PNG into a silent MP4 segment.
func CardCommand(ffmpeg, pngPath, dst string, seconds float64, enc normalize.VideoEncoder) []string {
	cmd := []string{ffmpeg, "-y", "-nostdin", "-v", "error"}
	cmd = append(cmd, enc.InputArgs()...)
	cmd = append(cmd,
		"-loop", "1", "-framerate", "30", "-i", pngPath,
		"-f", "lavfi", "-i", fmt.Sprintf("anullsrc=channel_layout=stereo:sample_rate=%d", config.OutSampleRate),
		"-t", fmt.Sprintf("%.3f", seconds),
	)
	if suffix := enc.FilterSuffix(); suffix != "" {
		cmd = append(cmd, "-vf", suffix)
	}
	cmd = append(cmd, "-map", "0:v:0", "-map", "1:a:0")
	cmd = append(cmd, enc.VideoArgs("fast", nil)...)
	cmd = append(cmd,
		"-c:a", "aac", "-b:a", "192k", "-ar", strconv.Itoa(config.OutSampleRate), "-ac", "2",
		"-movflags", "+faststart",
		"-f", "mp4",
		dst,
	)
	return cmd
}

// FinalCommand builds the ffmpeg argv concatenating segments with xfade/acrossfade.
func FinalCommand(ffmpeg string, segmentPaths []string, graph, outPath string, videoBitrateBPS *int, enc normalize.VideoEncoder) []string {
	cmd := []string{ffmpeg, "-y", "-nostdin", "-v", "error"}
	cmd = append(cmd, enc.InputArgs()...)
	for _, p := range segmentPaths {
		cmd = append(cmd, "-i", p)
	}
	cmd = append(cmd, "-filter_complex", enc.ApplyToGraph(graph), "-map", "[vout]", "-map", "[aout]")
	cmd = append(cmd, enc.VideoArgs("final", videoBitrateBPS)...)
	cmd = append(cmd,
		"-c:a", "aac", "-b:a", "192k", "-ar", strconv.Itoa(config.OutSampleRate), "-ac", "2",
		"-movflags", "+faststart",
		// staging name ends in .part, which ffmpeg cannot infer a muxer from
		"-f", "mp4",
		outPath,
	)
	return cmd
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || strings.ContainsRune("@%_+=:,./-", rune(c))) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func displayCommand(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = shellQuote(a)
	}
	return strings.Join(parts, " ")
}

func fetchSourceItems(ctx context.Context, client *frigate.Client, cfg config.RecapConfig) ([]map[string]any, string, error) {
	start, end, err := cfg.Window()
	if err != nil {
		return nil, "", err
	}
	if cfg.Source == "review" {
		return client.Reviews(ctx, start, end, cfg.Camera, cfg.Labels, cfg.EffectiveSeverity())
	}
	return client.Events(ctx, start, end, cfg.Camera, cfg.Labels, cfg.Zone, cfg.MinScore)
}

func selectForCfg(rawEvents []map[string]any, cfg config.RecapConfig) ([]frigate.RecapEvent, []frigate.SkippedEvent, error) {
	start, end, err := cfg.Window()
	if err != nil {
		return nil, nil, err
	}
	loc, err := cfg.TZ()
	if err != nil {
		return nil, nil, err
	}
	inc, skip := frigate.SelectEvents(rawEvents, frigate.SelectOptions{
		WindowStart:      start,
		WindowEnd:        end,
		Camera:           cfg.Camera,
		Labels:           cfg.Labels,
		Zone:             cfg.Zone,
		MinScore:         cfg.MinScore,
		Source:           cfg.Source,
		Severity:         cfg.EffectiveSeverity(),
		MaxClips:         cfg.MaxClips,
		SnapshotFallback: cfg.SnapshotFallback,
		SinceTime:        cfg.SinceTime,
		UntilTime:        cfg.UntilTime,
		TZ:               loc,
		ApplyTimeFilter:  cfg.IsMultiDay() && (cfg.SinceTime != nil || cfg.UntilTime != nil),
	})
	return inc, skip, nil
}

func uniqueCameraSlugs(cameras []string) map[string]string {
	used := map[string]int{}
	slugs := make(map[string]string, len(cameras))
	for _, cam := range cameras {
		base := config.SafeSlug(cam)
		used[base]++
		if used[base] == 1 {
			slugs[cam] = base
		} else {
			slugs[cam] = fmt.Sprintf("%s_%d", base, used[base])
		}
	}
	return slugs
}

func fetchStats(ctx context.Context, client *frigate.Client, cfg config.RecapConfig, included []frigate.RecapEvent, summaryRows []map[string]any, hasSummary bool) map[string]any {
	distinctCams := func() int {
		set := map[string]struct{}{}
		for _, e := range included {
			set[e.Camera] = struct{}{}
		}
		return len(set)
	}
	if cfg.Source == "review" {
		return map[string]any{"events": len(included), "cameras": distinctCams(), "source": "review"}
	}
	if cfg.SinceTime != nil || cfg.UntilTime != nil {
		return map[string]any{"events": len(included), "cameras": distinctCams(), "source": "events"}
	}
	rows := summaryRows
	tzName := config.EffectiveTZName(cfg.TZName)
	if !hasSummary {
		fetched, err := client.EventSummary(ctx, tzName)
		if err != nil {
			return map[string]any{"events": len(included), "cameras": distinctCams(), "source": "events"}
		}
		rows = fetched
	}
	start, end, err := cfg.Window()
	if err != nil {
		return map[string]any{"events": len(included), "cameras": distinctCams(), "source": "events"}
	}
	summaryLoc := time.UTC
	if tzName != "" {
		if loc, err := config.ResolveTZ(tzName); err == nil && loc != nil {
			summaryLoc = loc
		}
	}
	filtered := manifest.FilterSummaryRowsInTZ(rows, start, end, summaryLoc, cfg.Camera, cfg.Labels)
	evCount, camCount := manifest.CountSummary(filtered)
	return map[string]any{"events": evCount, "cameras": camCount, "source": "summary"}
}

func planCommands(ctx context.Context, cfg config.RecapConfig, segments []Segment, videoGraph, audioGraph string, client *frigate.Client, videoBitrateBPS *int, enc normalize.VideoEncoder, videoName string) []string {
	var commands []string
	work := "<workdir>"
	font := cards.ResolveFont(cfg.FontPath)
	if font == "" {
		font = "<font>"
	}
	for i, seg := range segments {
		switch seg.Kind {
		case "clip":
			dst := fmt.Sprintf("%s/seg_%04d.mp4", work, i)
			extra := DrawtextFilter(font, fmt.Sprintf("%s/lower_%04d.txt", work, i))
			if seg.Media == "snapshot" {
				src := client.EventSnapshotURL(ctx, *seg.Event)
				commands = append(commands, displayCommand(normalize.SnapshotCommand(cfg.FFmpeg, src, dst, seg.Duration, extra, enc)))
			} else {
				src := client.EventClipURL(ctx, *seg.Event)
				commands = append(commands, displayCommand(normalize.NormalizeCommand(cfg.FFmpeg, src, dst, seg.Duration, true, extra, enc, seg.TrimStart)))
			}
		case "title", "end", "quiet":
			pngPath := fmt.Sprintf("%s/%s.png", work, seg.Kind)
			dst := fmt.Sprintf("%s/seg_%04d.mp4", work, i)
			if seg.Kind == "quiet" {
				dst = fmt.Sprintf("%s/%s", work, videoName)
			}
			commands = append(commands, displayCommand(CardCommand(cfg.FFmpeg, pngPath, dst, seg.Duration, enc)))
		}
	}
	if videoGraph != "" {
		paths := make([]string, len(segments))
		for i := range segments {
			paths[i] = fmt.Sprintf("%s/seg_%04d.mp4", work, i)
		}
		commands = append(commands, displayCommand(FinalCommand(cfg.FFmpeg, paths, videoGraph+";"+audioGraph, fmt.Sprintf("%s/%s", work, videoName), videoBitrateBPS, enc)))
	}
	return commands
}

func planSingle(ctx context.Context, cfg config.RecapConfig, client *frigate.Client, enc normalize.VideoEncoder, rawEvents []map[string]any, pagingNote string, summaryRows []map[string]any, hasSummary bool, videoNameOverride string, opts Options) (map[string]any, error) {
	included, skipped, err := selectForCfg(rawEvents, cfg)
	if err != nil {
		return nil, err
	}
	loc, _ := cfg.TZ()
	stats := fetchStats(ctx, client, cfg, included, summaryRows, hasSummary)
	segments, planSkipped := PlanSegments(included, cfg.MaxClipSeconds, cfg.TitleSeconds, cfg.EndSeconds, loc, cfg.IsMultiDay(), cfg.TrimOverlaps, cfg.PreCaptureSeconds, cfg.SnapshotSeconds)
	skipped = append(skipped, planSkipped...)

	durations := make([]float64, len(segments))
	for i, s := range segments {
		durations[i] = s.Duration
	}
	plannedDur := TotalDuration(durations, cfg.XfadeSeconds)
	var videoGraph, audioGraph string
	if len(segments) >= 2 {
		videoGraph, audioGraph, err = XfadeGraphs(durations, cfg.XfadeSeconds)
		if err != nil {
			return nil, err
		}
	}

	var videoBitrateBPS *int
	var bitrateWarning string
	if cfg.MaxSizeMB != nil && len(segments) >= 2 {
		bps, warn, err := normalize.ComputeVideoBitrate(*cfg.MaxSizeMB, plannedDur, config.AudioBitrateBPS)
		if err != nil {
			return nil, err
		}
		videoBitrateBPS = &bps
		bitrateWarning = warn
	}

	deliveryTargets, err := deliver.ResolveTargets(cfg.DeliverTelegram, cfg.DeliverDiscord, cfg.DeliverWebhook, opts.DeliveryEnv, false)
	if err != nil {
		return nil, err
	}
	mqttTarget, err := mqtt.ResolveTarget(cfg.MQTTBroker, cfg.MQTTTopic, cfg.MQTTRetain, cfg.MQTTHADiscovery, opts.MQTTEnv)
	if err != nil {
		return nil, err
	}
	if mqttTarget != nil && mqttTarget.UseTLS && mqttTarget.CACert == "" && cfg.CACert != "" {
		if _, err := config.BuildTLSConfig(cfg.CACert, mqttTarget.InsecureTLS, mqttTarget.Host); err != nil {
			return nil, &mqtt.Error{Config: true, Message: err.Error()}
		}
		mqttTarget.CACert = cfg.CACert
	}

	videoName := videoNameOverride
	if videoName == "" {
		videoName = cfg.VideoName()
	}
	var fontVal any
	if f := cards.ResolveFont(cfg.FontPath); f != "" {
		fontVal = f
	}
	segMaps := make([]map[string]any, len(segments))
	for i, s := range segments {
		segMaps[i] = s.ToMap()
	}
	skipMaps := make([]map[string]any, len(skipped))
	for i, sk := range skipped {
		skipMaps[i] = map[string]any{
			"id":     sk.Event.ID,
			"camera": sk.Event.Camera,
			"label":  sk.Event.Label,
			"reason": sk.Reason,
		}
	}
	var noteVal any
	if pagingNote != "" {
		noteVal = pagingNote
	}
	var vgVal, agVal any
	if videoGraph != "" {
		vgVal, agVal = videoGraph, audioGraph
	}
	joins := len(segments) - 1
	if joins < 0 {
		joins = 0
	}

	plan := map[string]any{
		"tool_version":      config.Version,
		"day":               cfg.DateLabel(),
		"base_url":          config.RedactBaseURL(cfg.BaseURL),
		"encoder":           enc.Name,
		"hwaccel_requested": cfg.HWAccel,
		"filters":           manifest.BuildFilters(cfg),
		"stats":             stats,
		"font":              fontVal,
		"segments":          segMaps,
		"xfade_seconds":     cfg.XfadeSeconds,
		"joins":             joins,
		"total_duration":    config.RoundDecimals(plannedDur, 3),
		"skipped":           skipMaps,
		"paging_note":       noteVal,
		"video_graph":       vgVal,
		"audio_graph":       agVal,
		"commands":          planCommands(ctx, cfg, segments, videoGraph, audioGraph, client, videoBitrateBPS, enc, videoName),
		"duration_basis":    "event end-start from the API; rendered clips may run longer when pre/post capture applies",
		"note":              "plan only: nothing was written and nothing was rendered",
	}
	if cfg.IsMultiDay() {
		plan["date_range"] = map[string]any{
			"from": cfg.Day.String(),
			"to":   cfg.EffectiveEndDay().String(),
			"days": cfg.DayCount(),
		}
	}
	if enc.HWDecode {
		plan["hwdecode"] = true
	}
	if videoBitrateBPS != nil {
		plan["video_bitrate_bps"] = *videoBitrateBPS
	}
	if bitrateWarning != "" {
		plan["bitrate_warning"] = bitrateWarning
	}
	if len(deliveryTargets) > 0 {
		labels := make([]string, len(deliveryTargets))
		for i, t := range deliveryTargets {
			labels[i] = t.Label
		}
		plan["delivery_targets"] = labels
	}
	if mqttTarget != nil {
		plan["mqtt_target"] = mqttTarget.Label()
	}
	return plan, nil
}

// PlanRecap fetches data and returns the dry-run render plan without touching disk or ffmpeg render.
func PlanRecap(ctx context.Context, cfg config.RecapConfig, client *frigate.Client, opts Options) (map[string]any, error) {
	enc, err := opts.probeHWAccel(ctx, cfg, nil)
	if err != nil {
		return nil, err
	}
	rawEvents, pagingNote, err := fetchSourceItems(ctx, client, cfg)
	if err != nil {
		return nil, err
	}
	if !cfg.SplitByCamera {
		return planSingle(ctx, cfg, client, enc, rawEvents, pagingNote, nil, false, "", opts)
	}
	included, _, err := selectForCfg(rawEvents, cfg)
	if err != nil {
		return nil, err
	}
	cameras := sortedUniqueCameras(included)
	if len(cameras) == 0 {
		return planSingle(ctx, cfg, client, enc, rawEvents, pagingNote, nil, false, "", opts)
	}
	summaryRows, hasSummary := maybeFetchSummary(ctx, client, cfg)
	slugs := uniqueCameraSlugs(cameras)
	camPlans := make(map[string]any, len(cameras))
	for _, cam := range cameras {
		camCfg := cfg
		camCfg.Camera = cam
		camCfg.SplitByCamera = false
		videoName := fmt.Sprintf("recap-%s-%s.mp4", cfg.DateSlug(), slugs[cam])
		p, err := planSingle(ctx, camCfg, client, enc, rawEvents, pagingNote, summaryRows, hasSummary, videoName, opts)
		if err != nil {
			return nil, err
		}
		camPlans[cam] = p
	}
	res := map[string]any{
		"tool_version":      config.Version,
		"day":               cfg.DateLabel(),
		"split_by_camera":   true,
		"encoder":           enc.Name,
		"hwaccel_requested": cfg.HWAccel,
		"cameras":           camPlans,
		"note":              "plan only: nothing was written and nothing was rendered",
	}
	if enc.HWDecode {
		res["hwdecode"] = true
	}
	return res, nil
}

func sortedUniqueCameras(events []frigate.RecapEvent) []string {
	set := map[string]struct{}{}
	for _, e := range events {
		set[e.Camera] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func maybeFetchSummary(ctx context.Context, client *frigate.Client, cfg config.RecapConfig) ([]map[string]any, bool) {
	if cfg.Source == "review" {
		return nil, false
	}
	rows, err := client.EventSummary(ctx, config.EffectiveTZName(cfg.TZName))
	if err != nil {
		return nil, false
	}
	return rows, true
}

func downloadAll(ctx context.Context, client *frigate.Client, included []frigate.RecapEvent, workdir string, logFn func(string)) (map[string]string, error) {
	results := make(map[string]string, len(included))
	if len(included) == 0 {
		return results, nil
	}
	workers := DownloadWorkers
	if len(included) < workers {
		workers = len(included)
	}
	noun := "items"
	if len(included) == 1 {
		noun = "item"
	}
	msg := fmt.Sprintf("downloading %d %s", len(included), noun)
	if workers > 1 {
		msg += fmt.Sprintf(", %d at a time", workers)
	}
	logFn(msg)

	type job struct {
		index int
		event frigate.RecapEvent
	}
	jobs := make(chan job)
	dlCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var mu sync.Mutex
	var firstErr error
	doneCount := 0
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				if dlCtx.Err() != nil {
					return
				}
				var dest string
				var ok bool
				var err error
				kind := "clip"
				if j.event.UsesSnapshot() {
					kind = "snapshot"
					dest = filepath.Join(workdir, fmt.Sprintf("snap_%04d.jpg", j.index))
					ok, err = client.DownloadEventSnapshot(dlCtx, j.event, dest)
				} else {
					dest = filepath.Join(workdir, fmt.Sprintf("clip_%04d.mp4", j.index))
					ok, err = client.DownloadEventClip(dlCtx, j.event, dest)
				}
				mu.Lock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
						cancel()
					}
					mu.Unlock()
					return
				}
				if ok {
					results[j.event.ID] = dest
				}
				doneCount++
				n := doneCount
				mu.Unlock()
				if ok {
					logFn(fmt.Sprintf("downloaded %d/%d: %s/%s (%s)", n, len(included), j.event.Camera, j.event.Label, kind))
				}
			}
		}()
	}

sendLoop:
	for i, ev := range included {
		select {
		case <-dlCtx.Done():
			break sendLoop
		case jobs <- job{index: i, event: ev}:
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return results, nil
}

func promote(stagingPath, outPath string) error {
	if err := os.Rename(stagingPath, outPath); err != nil {
		return &normalize.RenderError{Message: fmt.Sprintf("cannot finalize %s (file locked?): %v", filepath.Base(outPath), err)}
	}
	return nil
}

func sortedKV(m map[string]int) []cards.KVCount {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]cards.KVCount, len(keys))
	for i, k := range keys {
		out[i] = cards.KVCount{Key: k, Count: m[k]}
	}
	return out
}

func renderSingle(
	ctx context.Context,
	cfg config.RecapConfig,
	client *frigate.Client,
	enc normalize.VideoEncoder,
	rawEvents []map[string]any,
	pagingNote string,
	deliveryTargets []deliver.Target,
	mqttTarget *mqtt.Target,
	summaryRows []map[string]any,
	hasSummary bool,
	cameraSlug string,
	opts Options,
) (map[string]any, error) {
	logFn := opts.logFn()
	if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
		return nil, &normalize.RenderError{Message: fmt.Sprintf("cannot create output dir %s: %v", cfg.OutDir, err)}
	}
	suffix := ""
	if cameraSlug != "" {
		suffix = "-" + config.SafeSlug(cameraSlug)
	}
	videoName := fmt.Sprintf("recap-%s%s.mp4", cfg.DateSlug(), suffix)
	manifestName := fmt.Sprintf("recap-%s%s.json", cfg.DateSlug(), suffix)
	outPath := filepath.Join(cfg.OutDir, videoName)
	stagingPath := filepath.Join(cfg.OutDir, videoName+".part")
	manifestPath := filepath.Join(cfg.OutDir, manifestName)
	promoted := false
	defer func() {
		if !promoted {
			_ = os.Remove(stagingPath)
		}
	}()

	started := time.Now()
	included, skipped, err := selectForCfg(rawEvents, cfg)
	if err != nil {
		return nil, err
	}
	noun := "events"
	if cfg.Source == "review" {
		noun = "review items"
	}
	camNote := ""
	if cameraSlug != "" {
		camNote = fmt.Sprintf(" [%s]", cameraSlug)
	}
	logFn(fmt.Sprintf("%s%s: %d fetched, %d usable, %d filtered out", noun, camNote, len(rawEvents), len(included), len(skipped)))

	stats := fetchStats(ctx, client, cfg, included, summaryRows, hasSummary)
	note := pagingNote
	font := cards.ResolveFont(cfg.FontPath)
	loc, _ := cfg.TZ()

	workdir, err := os.MkdirTemp("", fmt.Sprintf("frigate-recap-%s%s-", cfg.DateSlug(), suffix))
	if err != nil {
		return nil, &normalize.RenderError{Message: fmt.Sprintf("cannot create temp dir: %v", err)}
	}
	defer func() {
		if opts.KeepWork {
			logFn("workdir kept: " + workdir)
		} else {
			_ = os.RemoveAll(workdir)
		}
	}()

	var endDay *config.Date
	if cfg.IsMultiDay() {
		ed := cfg.EffectiveEndDay()
		endDay = &ed
	}
	var kept []frigate.RecapEvent
	clipSeconds := map[string]float64{}
	trimStarts := map[string]float64{}
	titlePNG := filepath.Join(workdir, "title.png")
	endPNG := filepath.Join(workdir, "end.png")

	writeQuiet := func() (float64, float64, error) {
		if err := cards.DrawQuietCard(titlePNG, cfg.Day, font, endDay); err != nil {
			return 0, 0, err
		}
		if err := opts.runCmd(ctx, CardCommand(cfg.FFmpeg, titlePNG, stagingPath, config.QuietSeconds, enc), "quiet-day card"); err != nil {
			return 0, 0, err
		}
		info, err := opts.probeClip(ctx, cfg.FFprobe, stagingPath)
		if err != nil {
			return 0, 0, err
		}
		if err := promote(stagingPath, outPath); err != nil {
			return 0, 0, err
		}
		promoted = true
		return info.Duration, config.QuietSeconds, nil
	}

	var finalDuration, expectedDuration float64
	if len(included) == 0 {
		logFn(fmt.Sprintf("no usable %s; writing a %.0fs quiet-day card", noun, config.QuietSeconds))
		finalDuration, expectedDuration, err = writeQuiet()
		if err != nil {
			return nil, err
		}
	} else {
		evCount, _ := stats["events"].(int)
		camCount, _ := stats["cameras"].(int)
		if err := cards.DrawTitleCard(titlePNG, cfg.Day, evCount, camCount, font, FilterSummaryLine(cfg), endDay); err != nil {
			return nil, err
		}
		downloads, err := downloadAll(ctx, client, included, workdir, logFn)
		if err != nil {
			return nil, err
		}

		var segmentPaths []string
		lastEndByCam := map[string]float64{}
		for i, ev := range included {
			dlPath, ok := downloads[ev.ID]
			if !ok {
				reason := frigate.SkipDownloadFailed
				if ev.UsesSnapshot() {
					reason = frigate.SkipSnapshotFailed
				}
				skipped = append(skipped, frigate.SkippedEvent{Event: ev, Reason: reason})
				logFn(fmt.Sprintf("clip %s (%s/%s): %s; skipped", ev.ID, ev.Camera, ev.Label, reason))
				continue
			}

			text := LowerThird(ev, loc, cfg.IsMultiDay(), false)
			textfile := filepath.Join(workdir, fmt.Sprintf("lower_%04d.txt", i))
			if err := os.WriteFile(textfile, []byte(text), 0o644); err != nil {
				return nil, &normalize.RenderError{Message: fmt.Sprintf("cannot write lower-third text: %v", err)}
			}
			extra := DrawtextFilter(font, textfile)
			segPath := filepath.Join(workdir, fmt.Sprintf("seg_%04d.mp4", i))

			if ev.UsesSnapshot() {
				if !cards.ValidateImage(dlPath) {
					skipped = append(skipped, frigate.SkippedEvent{Event: ev, Reason: frigate.SkipSnapshotFailed})
					logFn(fmt.Sprintf("snapshot %s: unreadable image; skipped", ev.ID))
					continue
				}
				dur := cfg.SnapshotSeconds
				if err := opts.runCmd(ctx, normalize.SnapshotCommand(cfg.FFmpeg, dlPath, segPath, dur, extra, enc), fmt.Sprintf("snapshot %s/%s", ev.Camera, ev.Label)); err != nil {
					return nil, err
				}
				segmentPaths = append(segmentPaths, segPath)
				kept = append(kept, ev)
				clipSeconds[ev.ID] = dur
				logFn(fmt.Sprintf("clip %d/%d: %s (%.1fs, snapshot)", len(kept), len(included), text, dur))
				continue
			}

			info, err := opts.probeClip(ctx, cfg.FFprobe, dlPath)
			if err != nil {
				skipped = append(skipped, frigate.SkippedEvent{Event: ev, Reason: frigate.SkipProbeFailed})
				logFn(fmt.Sprintf("clip %s: %s; skipped", ev.ID, err))
				continue
			}

			trimStart := 0.0
			if cfg.TrimOverlaps {
				evLen := 0.0
				if d := ev.Duration(); d != nil {
					evLen = *d
				}
				extraDur := info.Duration - evLen
				if extraDur < 0 {
					extraDur = 0
				}
				actualPre := math.Min(cfg.PreCaptureSeconds, extraDur)
				trimStart = overlapTrimForEvent(ev, lastEndByCam, actualPre)
				if trimStart > 0 && (info.Duration-trimStart) < config.MinClipSeconds {
					skipped = append(skipped, frigate.SkippedEvent{Event: ev, Reason: frigate.SkipOverlapSubsumed})
					logFn(fmt.Sprintf("clip %s: %s; skipped", ev.ID, frigate.SkipOverlapSubsumed))
					continue
				}
			}

			available := math.Max(0, info.Duration-trimStart)
			dur := math.Min(available, cfg.MaxClipSeconds)
			if dur < config.MinClipSeconds {
				skipped = append(skipped, frigate.SkippedEvent{Event: ev, Reason: frigate.SkipTooShort})
				logFn(fmt.Sprintf("clip %s: %.2fs is shorter than the crossfade window; skipped", ev.ID, dur))
				continue
			}

			what := fmt.Sprintf("normalize %s/%s", ev.Camera, ev.Label)
			cmd := normalize.NormalizeCommand(cfg.FFmpeg, dlPath, segPath, dur, info.HasAudio, extra, enc, trimStart)
			if err := opts.runCmd(ctx, cmd, what); err != nil {
				var re *normalize.RenderError
				if !errors.As(err, &re) || !enc.HWDecode {
					return nil, err
				}
				logFn(fmt.Sprintf("clip %s: hwdecode failed; retrying with software decode", ev.ID))
				fallback := normalize.NormalizeCommand(cfg.FFmpeg, dlPath, segPath, dur, info.HasAudio, extra, enc.WithoutHWDecode(), trimStart)
				if err := opts.runCmd(ctx, fallback, what); err != nil {
					return nil, err
				}
			}

			if ev.EndTime != nil {
				if prev, ok := lastEndByCam[ev.Camera]; !ok || *ev.EndTime > prev {
					lastEndByCam[ev.Camera] = *ev.EndTime
				}
			}
			segmentPaths = append(segmentPaths, segPath)
			kept = append(kept, ev)
			clipSeconds[ev.ID] = dur
			trimTag := ""
			if trimStart > 0 {
				trimStarts[ev.ID] = trimStart
				trimTag = fmt.Sprintf(", trimmed %.1fs overlap", trimStart)
			}
			logFn(fmt.Sprintf("clip %d/%d: %s (%.1fs%s)", len(kept), len(included), text, dur, trimTag))
		}

		if len(segmentPaths) == 0 {
			logFn(fmt.Sprintf("every clip failed; writing a %.0fs quiet-day card instead", config.QuietSeconds))
			if note != "" {
				note += "; "
			}
			note += "all clips failed to render; quiet-day card written"
			finalDuration, expectedDuration, err = writeQuiet()
			if err != nil {
				return nil, err
			}
		} else {
			perCam := map[string]int{}
			perLabel := map[string]int{}
			for _, ev := range kept {
				perCam[ev.Camera]++
				perLabel[ev.Label]++
			}
			if err := cards.DrawEndCard(endPNG, cfg.Day, len(kept), len(skipped), sortedKV(perCam), sortedKV(perLabel), font, endDay); err != nil {
				return nil, err
			}
			titleSeg := filepath.Join(workdir, "seg_title.mp4")
			endSeg := filepath.Join(workdir, "seg_end.mp4")
			allSegs := make([]string, 0, len(segmentPaths)+2)
			allSegs = append(allSegs, titleSeg)
			allSegs = append(allSegs, segmentPaths...)
			allSegs = append(allSegs, endSeg)

			if err := opts.runCmd(ctx, CardCommand(cfg.FFmpeg, titlePNG, titleSeg, cfg.TitleSeconds, enc), "title card"); err != nil {
				return nil, err
			}
			if err := opts.runCmd(ctx, CardCommand(cfg.FFmpeg, endPNG, endSeg, cfg.EndSeconds, enc), "end card"); err != nil {
				return nil, err
			}
			durations := make([]float64, len(allSegs))
			for i, p := range allSegs {
				info, err := opts.probeClip(ctx, cfg.FFprobe, p)
				if err != nil {
					return nil, err
				}
				durations[i] = info.Duration
			}
			expectedDuration = TotalDuration(durations, cfg.XfadeSeconds)
			vg, ag, err := XfadeGraphs(durations, cfg.XfadeSeconds)
			if err != nil {
				return nil, err
			}
			graph := vg + ";" + ag
			if len(graph) > MaxGraphLength {
				return nil, &normalize.RenderError{
					Message: fmt.Sprintf("filter graph is %d chars, too long for one command; narrow the day with --camera, --label or --max-clip-seconds", len(graph)),
				}
			}
			var videoBitrateBPS *int
			if cfg.MaxSizeMB != nil {
				bps, warn, err := normalize.ComputeVideoBitrate(*cfg.MaxSizeMB, expectedDuration, config.AudioBitrateBPS)
				if err != nil {
					return nil, err
				}
				if warn != "" {
					logFn(warn)
					if note != "" {
						note += "; "
					}
					note += warn
				}
				videoBitrateBPS = &bps
			}
			if err := opts.runCmd(ctx, FinalCommand(cfg.FFmpeg, allSegs, graph, stagingPath, videoBitrateBPS, enc), "final concat"); err != nil {
				return nil, err
			}
			outInfo, err := opts.probeClip(ctx, cfg.FFprobe, stagingPath)
			if err != nil {
				return nil, err
			}
			finalDuration = outInfo.Duration
			if err := promote(stagingPath, outPath); err != nil {
				return nil, err
			}
			promoted = true
		}
	}

	srcName, _ := stats["source"].(string)
	logFn(fmt.Sprintf("wrote %s (%.1fs, stats source: %s)", outPath, finalDuration, srcName))
	elapsed := time.Since(started).Seconds()
	doc := manifest.BuildManifest(manifest.BuildInput{
		Cfg:              cfg,
		Included:         kept,
		Skipped:          skipped,
		Stats:            stats,
		OutputFile:       outPath,
		OutputDuration:   &finalDuration,
		ExpectedDuration: &expectedDuration,
		Note:             note,
		Versions:         map[string]string{"frigate_recap": config.Version, "ffmpeg": opts.ffmpegVersion(ctx, cfg.FFmpeg)},
		ClipSeconds:      clipSeconds,
		TrimStarts:       trimStarts,
		WallSeconds:      &elapsed,
		Encoder:          enc.Name,
		HWDecode:         enc.HWDecode,
	})

	var failedTargets []string
	if len(deliveryTargets) > 0 {
		dOpts := opts.DeliveryOpts
		if dOpts.Log == nil {
			dOpts.Log = logFn
		}
		results := deliver.DeliverRecap(ctx, deliveryTargets, outPath, doc, dOpts)
		doc["delivery"] = results
		for _, r := range results {
			if !r.OK {
				failedTargets = append(failedTargets, r.Target)
			}
		}
	}

	mqttErrMsg := ""
	if mqttTarget != nil {
		res := mqtt.PublishManifest(ctx, mqttTarget, doc, cameraSlug, opts.MQTTTimeout, logFn)
		doc["mqtt"] = res
		if !res.OK {
			mqttErrMsg = res.Error
			if mqttErrMsg == "" {
				mqttErrMsg = "MQTT publish failed"
			}
		}
	}

	if err := manifest.Write(manifestPath, doc); err != nil {
		return nil, &normalize.RenderError{Message: fmt.Sprintf("cannot write manifest %s: %v", manifestPath, err)}
	}
	logFn("wrote " + manifestPath)
	if len(failedTargets) > 0 {
		return nil, &deliver.Error{Message: "delivery failed for " + strings.Join(failedTargets, ", ")}
	}
	if mqttErrMsg != "" {
		return nil, &mqtt.Error{Message: "MQTT publish failed: " + mqttErrMsg}
	}
	logFn(fmt.Sprintf("done: %d clips, %d skipped, %.0fs wall", len(kept), len(skipped), elapsed))
	return doc, nil
}

// RenderRecap validates targets/encoder, fetches items, renders MP4(s), delivers, and publishes MQTT.
func RenderRecap(ctx context.Context, cfg config.RecapConfig, client *frigate.Client, opts Options) (map[string]any, error) {
	logFn := opts.logFn()
	deliveryTargets, err := deliver.ResolveTargets(cfg.DeliverTelegram, cfg.DeliverDiscord, cfg.DeliverWebhook, opts.DeliveryEnv, true)
	if err != nil {
		return nil, err
	}
	mqttTarget, err := mqtt.ResolveTarget(cfg.MQTTBroker, cfg.MQTTTopic, cfg.MQTTRetain, cfg.MQTTHADiscovery, opts.MQTTEnv)
	if err != nil {
		return nil, err
	}
	if mqttTarget != nil && mqttTarget.UseTLS && mqttTarget.CACert == "" && cfg.CACert != "" {
		if _, err := config.BuildTLSConfig(cfg.CACert, mqttTarget.InsecureTLS, mqttTarget.Host); err != nil {
			return nil, &mqtt.Error{Config: true, Message: err.Error()}
		}
		mqttTarget.CACert = cfg.CACert
	}
	enc, err := opts.probeHWAccel(ctx, cfg, logFn)
	if err != nil {
		return nil, err
	}

	spanKind := "day"
	if cfg.IsMultiDay() {
		spanKind = "range"
	}
	hwNote := ""
	if enc.HWDecode {
		hwNote = "+hwdecode"
	}
	logFn(fmt.Sprintf("frigate-recap %s  %s %s  encoder %s%s  server %s", config.Version, spanKind, cfg.DateLabel(), enc.Name, hwNote, config.RedactBaseURL(cfg.BaseURL)))

	rawEvents, pagingNote, err := fetchSourceItems(ctx, client, cfg)
	if err != nil {
		return nil, err
	}
	if !cfg.SplitByCamera {
		return renderSingle(ctx, cfg, client, enc, rawEvents, pagingNote, deliveryTargets, mqttTarget, nil, false, "", opts)
	}
	included, _, err := selectForCfg(rawEvents, cfg)
	if err != nil {
		return nil, err
	}
	cameras := sortedUniqueCameras(included)
	if len(cameras) == 0 {
		return renderSingle(ctx, cfg, client, enc, rawEvents, pagingNote, deliveryTargets, mqttTarget, nil, false, "", opts)
	}
	summaryRows, hasSummary := maybeFetchSummary(ctx, client, cfg)
	slugs := uniqueCameraSlugs(cameras)
	camManifests := make(map[string]any, len(cameras))
	var postErrors []error
	for _, cam := range cameras {
		camCfg := cfg
		camCfg.Camera = cam
		camCfg.SplitByCamera = false
		m, err := renderSingle(ctx, camCfg, client, enc, rawEvents, pagingNote, deliveryTargets, mqttTarget, summaryRows, hasSummary, slugs[cam], opts)
		if err != nil {
			var de *deliver.Error
			var me *mqtt.Error
			if errors.As(err, &de) || errors.As(err, &me) {
				// Keep rendering remaining cameras even if one camera's delivery/MQTT fails.
				postErrors = append(postErrors, err)
				continue
			}
			return nil, err
		}
		camManifests[cam] = m
	}
	if len(postErrors) > 0 {
		return nil, errors.Join(postErrors...)
	}
	return map[string]any{
		"split_by_camera":   true,
		"day":               cfg.DateLabel(),
		"encoder":           enc.Name,
		"hwaccel_requested": cfg.HWAccel,
		"cameras":           camManifests,
	}, nil
}
