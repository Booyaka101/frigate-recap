package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Booyaka101/frigate-recap/internal/config"
	"github.com/Booyaka101/frigate-recap/internal/deliver"
	"github.com/Booyaka101/frigate-recap/internal/frigate"
	"github.com/Booyaka101/frigate-recap/internal/mqtt"
	"github.com/Booyaka101/frigate-recap/internal/render"
)

const (
	ExitOK          = 0
	ExitError       = 1
	ExitAuthOrNet   = 2
	ExitInterrupted = 130
)

type optVal[T any] struct {
	val    T
	set    bool
	parse  func(string) (T, error)
	format func(T) string
}

func (o *optVal[T]) String() string {
	if !o.set || o.format == nil {
		return ""
	}
	return o.format(o.val)
}

func (o *optVal[T]) Set(v string) error {
	parsed, err := o.parse(v)
	if err != nil {
		return err
	}
	o.val = parsed
	o.set = true
	return nil
}

func newOptString() optVal[string] {
	return optVal[string]{
		parse:  func(s string) (string, error) { return s, nil },
		format: func(s string) string { return s },
	}
}

func newOptInt() optVal[int] {
	return optVal[int]{
		parse: func(s string) (int, error) {
			n, err := strconv.Atoi(s)
			if err != nil {
				return 0, fmt.Errorf("invalid integer %q", s)
			}
			return n, nil
		},
		format: strconv.Itoa,
	}
}

func newOptFloat() optVal[float64] {
	return optVal[float64]{
		parse: func(s string) (float64, error) {
			f, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return 0, fmt.Errorf("invalid float %q", s)
			}
			return f, nil
		},
		format: func(f float64) string { return strconv.FormatFloat(f, 'g', -1, 64) },
	}
}

type optBool struct {
	optVal[bool]
}

func (o *optBool) IsBoolFlag() bool { return true }

func newOptBool() optBool {
	return optBool{optVal: optVal[bool]{
		parse:  strconv.ParseBool,
		format: strconv.FormatBool,
	}}
}

// preprocessWebhookFlag converts bare `--deliver-webhook` (without an inline value
// or following URL argument) into `--deliver-webhook=""` to match Python argparse
// `nargs="?", const=""`.
func preprocessWebhookFlag(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--deliver-webhook" || args[i] == "-deliver-webhook" {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				out = append(out, "--deliver-webhook=")
				continue
			}
			out = append(out, "--deliver-webhook="+args[i+1])
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

func splitLabels(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// Run executes the frigate-recap CLI and returns the process exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("frigate-recap", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { printHelp(stdout) }

	var (
		showVersion       bool
		dayStr            string
		fromStr           string
		toStr             string
		days              = newOptInt()
		sinceStr          = newOptString()
		untilStr          = newOptString()
		source            = "events"
		severity          = newOptString()
		camera            string
		labelStr          string
		zone              string
		minScore          = newOptFloat()
		maxClipSeconds    = config.DefaultMaxClipSeconds
		maxClips          = newOptInt()
		trimOverlaps      bool
		preCaptureSeconds = config.DefaultPreCaptureSeconds
		snapshotFallback  bool
		snapshotSeconds   = config.DefaultSnapshotSeconds
		outDir            = "."
		splitByCamera     bool
		maxSizeMB         = newOptFloat()
		fontPath          string
		ffmpegPath        = envOr("FRIGATE_RECAP_FFMPEG", "ffmpeg")
		ffprobePath       = envOr("FRIGATE_RECAP_FFPROBE", "ffprobe")
		hwaccel           = newOptString()
		hwdecode          = newOptBool()
		vaapiDevice       = newOptString()
		planOnly          bool
		keepWork          bool
		deliverTelegram   bool
		deliverDiscord    bool
		deliverWebhook    = newOptString()
		mqttBroker        = newOptString()
		mqttTopic         = newOptString()
		mqttRetain        = newOptBool()
		mqttHADiscovery   = newOptBool()
		baseURLArg        string
		frigateUser       = newOptString()
		frigatePassword   = newOptString()
		caCert            = newOptString()
		insecureTLS       = newOptBool()
		tzName            string
	)

	fs.BoolVar(&showVersion, "version", false, "show version and exit")
	fs.StringVar(&dayStr, "day", "", "single day to recap (YYYY-MM-DD, default: yesterday)")
	fs.StringVar(&fromStr, "from", "", "inclusive start day for multi-day digest (pair with --to)")
	fs.StringVar(&toStr, "to", "", "inclusive end day for multi-day digest (pair with --from)")
	fs.Var(&days, "days", "recap the last N completed local days ending yesterday (1-31)")
	fs.Var(&sinceStr, "since", "intraday start time (HH:MM or HH:MM:SS)")
	fs.Var(&untilStr, "until", "intraday end time (HH:MM or HH:MM:SS)")
	fs.StringVar(&source, "source", "events", "Frigate API source: events or review")
	fs.Var(&severity, "severity", "review severity filter: alert, detection, all")
	fs.StringVar(&camera, "camera", "", "only this camera")
	fs.StringVar(&labelStr, "label", "", "only these labels, comma separated")
	fs.StringVar(&zone, "zone", "", "only events that entered this zone")
	fs.Var(&minScore, "min-score", "minimum detection score, 0.0-1.0")
	fs.Float64Var(&maxClipSeconds, "max-clip-seconds", config.DefaultMaxClipSeconds, "cap each clip at this many seconds")
	fs.Var(&maxClips, "max-clips", "keep at most N clips ranked by alert, score, duration")
	fs.BoolVar(&trimOverlaps, "trim-overlaps", false, "trim duplicated pre-capture/overlap between adjacent clips on the same camera")
	fs.Float64Var(&preCaptureSeconds, "pre-capture-seconds", config.DefaultPreCaptureSeconds, "Frigate pre-capture duration used by --trim-overlaps")
	fs.BoolVar(&snapshotFallback, "snapshot-fallback", false, "render a Ken Burns still segment when has_clip is false and has_snapshot is true")
	fs.Float64Var(&snapshotSeconds, "snapshot-seconds", config.DefaultSnapshotSeconds, "duration of each Ken Burns snapshot segment")
	fs.StringVar(&outDir, "out", ".", "output directory for MP4 and JSON manifest")
	fs.BoolVar(&splitByCamera, "split-by-camera", false, "write one recap MP4 and JSON manifest per camera")
	fs.Var(&maxSizeMB, "max-size-mb", "target maximum output size in MB")
	fs.StringVar(&fontPath, "font", "", "TrueType font for cards")
	fs.StringVar(&ffmpegPath, "ffmpeg", ffmpegPath, "ffmpeg binary")
	fs.StringVar(&ffprobePath, "ffprobe", ffprobePath, "ffprobe binary")
	fs.Var(&hwaccel, "hwaccel", "hardware video encoder: none, auto, vaapi, nvenc, qsv, videotoolbox")
	fs.Var(&hwdecode, "hwdecode", "enable verified GPU decode + scaling with automatic CPU fallback")
	fs.Var(&vaapiDevice, "vaapi-device", "DRM render node for VAAPI encoding")
	fs.BoolVar(&planOnly, "plan", false, "print render plan as JSON and exit")
	fs.BoolVar(&keepWork, "keep-work", false, "keep temporary render working directory")
	fs.BoolVar(&deliverTelegram, "deliver-telegram", false, "send recap MP4 via Telegram Bot API")
	fs.BoolVar(&deliverDiscord, "deliver-discord", false, "send recap MP4 via Discord webhook")
	fs.Var(&deliverWebhook, "deliver-webhook", "POST recap MP4 and summary to URL (or $FRIGATE_RECAP_WEBHOOK_URL)")
	fs.Var(&mqttBroker, "mqtt-broker", "MQTT broker host[:port] or mqtt[s]://host[:port]")
	fs.Var(&mqttTopic, "mqtt-topic", "MQTT topic for manifest summary")
	fs.Var(&mqttRetain, "mqtt-retain", "retain MQTT summary message")
	fs.Var(&mqttHADiscovery, "mqtt-ha-discovery", "publish Home Assistant MQTT Discovery sensor config")
	fs.StringVar(&baseURLArg, "base-url", "", "Frigate base URL (default: $FRIGATE_URL)")
	fs.Var(&frigateUser, "frigate-user", "Frigate username for POST /api/login (default: $FRIGATE_USER)")
	fs.Var(&frigatePassword, "frigate-password", "Frigate password for POST /api/login (default: $FRIGATE_PASSWORD)")
	fs.Var(&caCert, "ca-cert", "PEM CA bundle path for self-signed HTTPS (default: $FRIGATE_CA_CERT)")
	fs.Var(&insecureTLS, "insecure-tls", "skip TLS certificate verification (default: $FRIGATE_INSECURE_TLS)")
	fs.StringVar(&tzName, "tz", "", "IANA timezone for the day window and lower-third clock")

	if err := fs.Parse(preprocessWebhookFlag(args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitError
	}
	if showVersion {
		fmt.Fprintf(stdout, "frigate-recap %s\n", config.Version)
		return ExitOK
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return ExitError
	}

	if !slices.Contains(config.ValidSources, source) {
		fmt.Fprintf(stderr, "error: invalid --source %q (expected one of: %s)\n", source, strings.Join(config.ValidSources, ", "))
		return ExitError
	}
	if severity.set && !slices.Contains(config.ValidSeverities, severity.val) {
		fmt.Fprintf(stderr, "error: invalid --severity %q (expected one of: %s)\n", severity.val, strings.Join(config.ValidSeverities, ", "))
		return ExitError
	}
	if source == "events" && severity.set {
		fmt.Fprintln(stderr, "error: --severity can only be used with --source review")
		return ExitError
	}
	if minScore.set && (!config.IsFinite(minScore.val) || minScore.val < 0 || minScore.val > 1) {
		fmt.Fprintln(stderr, "error: --min-score must be between 0.0 and 1.0")
		return ExitError
	}
	if !config.IsFinite(maxClipSeconds) || maxClipSeconds <= 0 {
		fmt.Fprintln(stderr, "error: --max-clip-seconds must be positive")
		return ExitError
	}
	if maxClips.set && maxClips.val <= 0 {
		fmt.Fprintln(stderr, "error: --max-clips must be a positive integer")
		return ExitError
	}
	if maxSizeMB.set && (!config.IsFinite(maxSizeMB.val) || maxSizeMB.val <= 0) {
		fmt.Fprintln(stderr, "error: --max-size-mb must be positive")
		return ExitError
	}
	if !config.IsFinite(preCaptureSeconds) || preCaptureSeconds < 0 {
		fmt.Fprintln(stderr, "error: --pre-capture-seconds must be zero or positive")
		return ExitError
	}
	if !config.IsFinite(snapshotSeconds) || snapshotSeconds < config.MinClipSeconds {
		fmt.Fprintf(stderr, "error: --snapshot-seconds must be at least %g\n", config.MinClipSeconds)
		return ExitError
	}

	baseURL := strings.TrimRight(strings.TrimSpace(baseURLArg), "/")
	if baseURL == "" {
		baseURL = config.BaseURLFromEnv()
	}
	if baseURL == "" {
		fmt.Fprintln(stderr, "error: FRIGATE_URL is not set and --base-url was not given (for example: --base-url http://frigate.lan:5000)")
		return ExitError
	}

	loc, err := config.ResolveTZ(tzName)
	if err != nil {
		fmt.Fprintf(stderr, "error: %s\n", err)
		return ExitError
	}
	startDay, endDay, err := config.ResolveDateRange(dayStr, fromStr, toStr, days.set, days.val, loc, nil)
	if err != nil {
		fmt.Fprintf(stderr, "error: %s\n", err)
		return ExitError
	}
	var sinceTime, untilTime *config.TimeOfDay
	if sinceStr.set {
		t, err := config.ParseTimeOfDay(sinceStr.val, "--since")
		if err != nil {
			fmt.Fprintf(stderr, "error: %s\n", err)
			return ExitError
		}
		sinceTime = &t
	}
	if untilStr.set {
		t, err := config.ParseTimeOfDay(untilStr.val, "--until")
		if err != nil {
			fmt.Fprintf(stderr, "error: %s\n", err)
			return ExitError
		}
		untilTime = &t
	}
	if sinceTime != nil && untilTime != nil && *sinceTime == *untilTime {
		fmt.Fprintln(stderr, "error: --since and --until must not be identical")
		return ExitError
	}

	activeHWAccel := hwaccel.val
	if hwaccel.set {
		if !slices.Contains(config.ValidHWAccels, activeHWAccel) {
			fmt.Fprintf(stderr, "error: invalid --hwaccel %q (expected one of: %s)\n", activeHWAccel, strings.Join(config.ValidHWAccels, ", "))
			return ExitError
		}
	} else {
		activeHWAccel, err = config.HWAccelFromEnv()
		if err != nil {
			fmt.Fprintf(stderr, "error: %s\n", err)
			return ExitError
		}
	}
	activeHWDecode := config.HWDecodeFromEnv()
	if hwdecode.set {
		activeHWDecode = hwdecode.val
	}
	activeVAAPI := ""
	if vaapiDevice.set {
		activeVAAPI, err = config.ValidateVAAPIDevice(vaapiDevice.val)
	} else {
		activeVAAPI, err = config.VAAPIDeviceFromEnv()
	}
	if err != nil {
		fmt.Fprintf(stderr, "error: %s\n", err)
		return ExitError
	}

	activeFrigateUser := config.FrigateUserFromEnv()
	if frigateUser.set {
		activeFrigateUser = strings.TrimSpace(frigateUser.val)
	}
	activeFrigatePassword := config.FrigatePasswordFromEnv()
	if frigatePassword.set {
		activeFrigatePassword = frigatePassword.val
	}
	if (activeFrigateUser == "") != (activeFrigatePassword == "") {
		fmt.Fprintln(stderr, "error: --frigate-user and --frigate-password must be set together")
		return ExitError
	}
	activeCACert := config.CACertFromEnv()
	if caCert.set {
		activeCACert = strings.TrimSpace(caCert.val)
	}
	activeInsecureTLS := config.InsecureTLSFromEnv()
	if insecureTLS.set {
		activeInsecureTLS = insecureTLS.val
	}

	activeBroker := config.MQTTBrokerFromEnv()
	if mqttBroker.set {
		activeBroker = mqttBroker.val
	}
	activeTopic := config.MQTTTopicFromEnv()
	if mqttTopic.set {
		activeTopic = mqttTopic.val
	}
	activeRetain := config.MQTTRetainFromEnv()
	if mqttRetain.set {
		activeRetain = mqttRetain.val
	}
	activeHADisc := config.MQTTHADiscoveryFromEnv()
	if mqttHADiscovery.set {
		activeHADisc = mqttHADiscovery.val
	}

	var endDayPtr *config.Date
	if endDay.After(startDay) {
		ed := endDay
		endDayPtr = &ed
	}
	var minScorePtr, maxSizePtr *float64
	if minScore.set {
		v := minScore.val
		minScorePtr = &v
	}
	if maxSizeMB.set {
		v := maxSizeMB.val
		maxSizePtr = &v
	}
	var maxClipsPtr *int
	if maxClips.set {
		v := maxClips.val
		maxClipsPtr = &v
	}
	var webhookPtr *string
	if deliverWebhook.set {
		v := deliverWebhook.val
		webhookPtr = &v
	}

	cfg := config.RecapConfig{
		BaseURL:           baseURL,
		Day:               startDay,
		EndDay:            endDayPtr,
		SinceTime:         sinceTime,
		UntilTime:         untilTime,
		APIKey:            config.APIKeyFromEnv(),
		BearerToken:       config.BearerFromEnv(),
		FrigateUser:       activeFrigateUser,
		FrigatePassword:   activeFrigatePassword,
		CACert:            activeCACert,
		InsecureTLS:       activeInsecureTLS,
		Source:            source,
		Severity:          severity.val,
		Camera:            camera,
		SplitByCamera:     splitByCamera,
		Labels:            splitLabels(labelStr),
		Zone:              zone,
		MinScore:          minScorePtr,
		MaxClipSeconds:    maxClipSeconds,
		MaxClips:          maxClipsPtr,
		MaxSizeMB:         maxSizePtr,
		TrimOverlaps:      trimOverlaps,
		PreCaptureSeconds: preCaptureSeconds,
		SnapshotFallback:  snapshotFallback,
		SnapshotSeconds:   snapshotSeconds,
		OutDir:            outDir,
		FontPath:          fontPath,
		FFmpeg:            ffmpegPath,
		FFprobe:           ffprobePath,
		HWAccel:           activeHWAccel,
		HWDecode:          activeHWDecode,
		VAAPIDevice:       activeVAAPI,
		TitleSeconds:      config.TitleSeconds,
		EndSeconds:        config.EndSeconds,
		XfadeSeconds:      config.XfadeSeconds,
		TZName:            tzName,
		DeliverTelegram:   deliverTelegram,
		DeliverDiscord:    deliverDiscord,
		DeliverWebhook:    webhookPtr,
		MQTTBroker:        activeBroker,
		MQTTTopic:         activeTopic,
		MQTTRetain:        activeRetain,
		MQTTHADiscovery:   activeHADisc,
	}

	if !planOnly {
		if _, err := deliver.ResolveTargets(cfg.DeliverTelegram, cfg.DeliverDiscord, cfg.DeliverWebhook, nil, true); err != nil {
			fmt.Fprintf(stderr, "error: %s\n", err)
			return ExitError
		}
		if _, err := mqtt.ResolveTarget(cfg.MQTTBroker, cfg.MQTTTopic, cfg.MQTTRetain, cfg.MQTTHADiscovery, nil); err != nil {
			fmt.Fprintf(stderr, "error: %s\n", err)
			return ExitError
		}
	}

	var logMu sync.Mutex
	logFn := func(s string) {
		logMu.Lock()
		defer logMu.Unlock()
		fmt.Fprintln(stdout, s)
	}
	opts := render.Options{
		KeepWork: keepWork,
		Log:      logFn,
	}
	client, err := frigate.NewClientWithOptions(cfg.BaseURL, frigate.ClientOptions{
		APIKey:      cfg.APIKey,
		BearerToken: cfg.BearerToken,
		Username:    cfg.FrigateUser,
		Password:    cfg.FrigatePassword,
		CACert:      cfg.CACert,
		InsecureTLS: cfg.InsecureTLS,
		Log:         logFn,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: %s\n", err)
		return ExitError
	}
	if planOnly {
		plan, err := render.PlanRecap(ctx, cfg, client, opts)
		if err != nil {
			return reportError(err, stderr)
		}
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(plan); err != nil {
			fmt.Fprintf(stderr, "error: %s\n", err)
			return ExitError
		}
		return ExitOK
	}
	if _, err := render.RenderRecap(ctx, cfg, client, opts); err != nil {
		return reportError(err, stderr)
	}
	return ExitOK
}

func reportError(err error, stderr io.Writer) int {
	if errors.Is(err, context.Canceled) {
		fmt.Fprintln(stderr, "interrupted")
		return ExitInterrupted
	}
	var fe *frigate.Error
	if errors.As(err, &fe) && (fe.Kind == frigate.ErrAuth || fe.Kind == frigate.ErrUnreachable) {
		fmt.Fprintln(stderr, fe.Error())
		return ExitAuthOrNet
	}
	fmt.Fprintf(stderr, "error: %s\n", err)
	return ExitError
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func printHelp(w io.Writer) {
	fmt.Fprintln(w, `usage: frigate-recap [options]

Turn one or more days of Frigate NVR events into a single digest MP4: title
card, every clip normalized to 1080p30 with a burned-in lower third, 0.4s
crossfades, and a stats end card.

date and window options:
  --day YYYY-MM-DD            single day to recap (default: yesterday)
  --from YYYY-MM-DD           inclusive start day (pair with --to, max 31 days)
  --to YYYY-MM-DD             inclusive end day (pair with --from, max 31 days)
  --days N                    last N completed local days ending yesterday (1-31)
  --since HH:MM               intraday start time (HH:MM or HH:MM:SS)
  --until HH:MM               intraday end time (HH:MM or HH:MM:SS)

filter options:
  --source events|review      Frigate API source (default: events)
  --severity alert|detection|all
                              review severity filter (requires --source review)
  --camera NAME               only this camera
  --label A,B                 only these labels, comma separated
  --zone NAME                 only events that entered this zone
  --min-score SCORE           minimum detection score, 0.0-1.0
  --max-clip-seconds SECONDS  cap each clip duration (default: 15)
  --max-clips N               keep at most N clips (alert, score, duration rank)
  --trim-overlaps             trim duplicated pre-capture/overlap per camera
  --pre-capture-seconds SEC   pre-capture length for --trim-overlaps (default: 5)
  --snapshot-fallback         Ken Burns still segment when has_clip is false
  --snapshot-seconds SEC      snapshot segment duration (default: 3)

output options:
  --out DIR                   directory for MP4 and JSON manifest (default: .)
  --split-by-camera           write one MP4 and JSON manifest per camera
  --max-size-mb MB            target maximum output size in MB
  --font PATH                 TrueType/OpenType font for cards
  --ffmpeg PATH               ffmpeg binary (default: on PATH)
  --ffprobe PATH              ffprobe binary (default: on PATH)
  --hwaccel MODE              none, auto, vaapi, nvenc, qsv, videotoolbox
  --hwdecode                  enable verified GPU decode + scaling
  --vaapi-device PATH         DRM render node (default: /dev/dri/renderD128)
  --plan                      print render plan as JSON and exit
  --keep-work                 keep temporary render working directory

delivery and MQTT options:
  --deliver-telegram          send MP4 via Telegram Bot API
  --deliver-discord           send MP4 via Discord webhook
  --deliver-webhook [URL]     POST MP4 and summary to URL or env var
  --mqtt-broker HOST[:PORT]   publish manifest summary to MQTT broker
  --mqtt-topic TOPIC          MQTT topic (default: frigate_recap/status)
  --mqtt-retain               retain MQTT status message
  --mqtt-ha-discovery         publish Home Assistant MQTT Discovery config

connection options:
  --base-url URL              Frigate base URL (default: $FRIGATE_URL)
  --frigate-user USER         Frigate username for /api/login (default: $FRIGATE_USER)
  --frigate-password PASS     Frigate password for /api/login (default: $FRIGATE_PASSWORD)
  --ca-cert PATH              PEM CA bundle for self-signed HTTPS (default: $FRIGATE_CA_CERT)
  --insecure-tls              skip TLS cert verification (default: $FRIGATE_INSECURE_TLS)
  --tz ZONE                   IANA timezone name (default: machine local zone)
  --version                   show version and exit
  -h, --help                  show this help and exit

exit codes: 0 ok, 1 error, 2 auth failure or unreachable API, 130 interrupted`)
}
