package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Booyaka101/frigate-recap/internal/config"
)

const (
	HWAccelProbeTimeout = 10 * time.Second
	// 256x256: NVENC rejects frames narrower than 145px even on a working GPU.
	HWAccelProbeInput = "color=black:s=256x256:d=0.1"
)

var autoProbeOrder = map[string][]string{
	"linux":   {"nvenc", "vaapi", "qsv"},
	"darwin":  {"videotoolbox"},
	"windows": {"nvenc", "qsv"},
}

var modeToCodec = map[string]string{
	"none":         "libx264",
	"vaapi":        "h264_vaapi",
	"nvenc":        "h264_nvenc",
	"qsv":          "h264_qsv",
	"videotoolbox": "h264_videotoolbox",
}

var gpuScaleProbeFilters = map[string]string{
	"nvenc": "format=nv12,hwupload_cuda,scale_cuda=256:256:force_original_aspect_ratio=decrease:format=nv12,hwdownload,format=nv12",
	"vaapi": "format=nv12,hwupload,scale_vaapi=w=256:h=256:force_original_aspect_ratio=decrease:format=nv12,hwdownload,format=nv12,format=nv12,hwupload",
}

// ProbeError represents a one-line ffprobe failure.
type ProbeError struct {
	Message string
}

func (e *ProbeError) Error() string { return e.Message }

// RenderError represents a one-line render or encoder failure.
type RenderError struct {
	Message string
}

func (e *RenderError) Error() string { return e.Message }

// VideoEncoder holds the probed codec configuration for ffmpeg commands.
type VideoEncoder struct {
	Name        string
	Mode        string
	VAAPIDevice string
	HWDecode    bool
}

// SoftwareEncoder is the default CPU libx264 encoder.
var SoftwareEncoder = VideoEncoder{Name: "libx264", Mode: "none"}

func (e VideoEncoder) WithoutHWDecode() VideoEncoder {
	e.HWDecode = false
	return e
}

func (e VideoEncoder) InputArgs() []string {
	if e.Mode == "vaapi" && e.VAAPIDevice != "" {
		return []string{"-vaapi_device", e.VAAPIDevice}
	}
	return nil
}

func (e VideoEncoder) DecodeInputArgs() []string {
	if e.HWDecode && e.Mode == "nvenc" {
		return []string{"-hwaccel", "cuda", "-hwaccel_output_format", "cuda"}
	}
	if e.HWDecode && e.Mode == "vaapi" && e.VAAPIDevice != "" {
		return []string{"-vaapi_device", e.VAAPIDevice, "-hwaccel", "vaapi", "-hwaccel_output_format", "vaapi"}
	}
	return e.InputArgs()
}

func (e VideoEncoder) FilterSuffix() string {
	if e.Mode == "vaapi" {
		return "format=nv12,hwupload"
	}
	return ""
}

func (e VideoEncoder) ApplyToGraph(graph string) string {
	suffix := e.FilterSuffix()
	if suffix == "" {
		return graph
	}
	if strings.Contains(graph, "[vout]") {
		return strings.Replace(graph, "[vout]", ","+suffix+"[vout]", 1)
	}
	return graph + "," + suffix
}

func (e VideoEncoder) VideoArgs(qualityPreset string, videoBitrateBPS *int) []string {
	var rcArgs []string
	if videoBitrateBPS != nil {
		minKBPS := config.MinVideoBitrateBPS / 1000
		maxKBPS := config.MaxVideoBitrateBPS / 1000
		kbps := *videoBitrateBPS / 1000
		if kbps < minKBPS {
			kbps = minKBPS
		}
		if kbps > maxKBPS {
			kbps = maxKBPS
		}
		maxrateK := int(math.Round(float64(kbps) * 1.5))
		bufsizeK := kbps * 2
		rcArgs = []string{
			"-b:v", fmt.Sprintf("%dk", kbps),
			"-maxrate", fmt.Sprintf("%dk", maxrateK),
			"-bufsize", fmt.Sprintf("%dk", bufsizeK),
		}
	}

	switch e.Mode {
	case "vaapi":
		// VAAPI encodes hardware surfaces directly; -pix_fmt yuv420p breaks it.
		q := rcArgs
		if q == nil {
			q = []string{"-qp", "20"}
		}
		return append([]string{"-c:v", e.Name}, q...)
	case "nvenc":
		preset := "p2"
		if qualityPreset == "final" {
			preset = "p4"
		}
		q := rcArgs
		if q == nil {
			q = []string{"-cq", "20"}
		}
		return append(append([]string{"-c:v", e.Name, "-preset", preset}, q...), "-pix_fmt", "yuv420p")
	case "qsv":
		preset := "veryfast"
		if qualityPreset == "final" {
			preset = "medium"
		}
		q := rcArgs
		if q == nil {
			q = []string{"-global_quality", "20"}
		}
		return append(append([]string{"-c:v", e.Name, "-preset", preset}, q...), "-pix_fmt", "nv12")
	case "videotoolbox":
		q := rcArgs
		if q == nil {
			q = []string{"-q:v", "65"}
		}
		return append(append([]string{"-c:v", e.Name}, q...), "-pix_fmt", "yuv420p")
	default:
		preset := "veryfast"
		if qualityPreset == "final" {
			preset = "medium"
		}
		q := rcArgs
		if q == nil {
			q = []string{"-crf", "20"}
		}
		return append(append([]string{"-c:v", e.Name, "-preset", preset}, q...), "-pix_fmt", "yuv420p")
	}
}

// EncoderForMode returns a VideoEncoder struct without probing hardware.
func EncoderForMode(mode, vaapiDevice string, hwdecode bool) (VideoEncoder, error) {
	codec, ok := modeToCodec[mode]
	if !ok {
		return VideoEncoder{}, fmt.Errorf("unsupported hwaccel encoder mode %q", mode)
	}
	dev := ""
	if mode == "vaapi" {
		dev = vaapiDevice
	}
	return VideoEncoder{
		Name:        codec,
		Mode:        mode,
		VAAPIDevice: dev,
		HWDecode:    hwdecode && (mode == "nvenc" || mode == "vaapi"),
	}, nil
}

func probeErrorDetail(stderr string, exitCode int) string {
	var lines []string
	for _, line := range strings.Split(stderr, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) == 0 {
		return fmt.Sprintf("exit %d", exitCode)
	}
	for _, line := range lines {
		lower := strings.ToLower(line)
		if strings.Contains(lower, "nothing was written") ||
			strings.Contains(lower, "could not open encoder before eof") ||
			strings.Contains(lower, "task finished with error") ||
			strings.Contains(lower, "terminating thread") {
			continue
		}
		return line
	}
	return lines[len(lines)-1]
}

// ProbeRunner executes an encoder probe command; overridable in unit tests.
type ProbeRunner func(ctx context.Context, argv []string) (stderr string, exitCode int, err error)

func defaultProbeRunner(ctx context.Context, argv []string) (string, int, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return "", 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return stderr.String(), ee.ExitCode(), nil
	}
	return stderr.String(), -1, err
}

func runEncoderProbe(ctx context.Context, ffmpeg string, enc VideoEncoder, vf string, runner ProbeRunner) (bool, string) {
	args := []string{ffmpeg, "-y", "-nostdin", "-v", "error"}
	args = append(args, enc.InputArgs()...)
	args = append(args, "-f", "lavfi", "-i", HWAccelProbeInput, "-frames:v", "1")
	activeVF := vf
	if activeVF == "" {
		activeVF = enc.FilterSuffix()
	}
	if activeVF != "" {
		args = append(args, "-vf", activeVF)
	}
	args = append(args, enc.VideoArgs("fast", nil)...)
	args = append(args, "-f", "null", "-")

	pctx, cancel := context.WithTimeout(ctx, HWAccelProbeTimeout)
	defer cancel()
	stderr, code, err := runner(pctx, args)
	if err != nil {
		if errors.Is(pctx.Err(), context.DeadlineExceeded) {
			return false, fmt.Sprintf("probe timed out after %ds", int(HWAccelProbeTimeout.Seconds()))
		}
		return false, fmt.Sprintf("cannot run %q: %v", ffmpeg, err)
	}
	if code == 0 {
		return true, ""
	}
	return false, probeErrorDetail(stderr, code)
}

// ProbeHWAccel verifies a working VideoEncoder using a 1-frame null encode.
func ProbeHWAccel(ctx context.Context, ffmpeg, mode, vaapiDevice string, hwdecode bool, platformName string, logFn func(string), runner ProbeRunner) (VideoEncoder, error) {
	if !slices.Contains(config.ValidHWAccels, mode) {
		return VideoEncoder{}, &RenderError{
			Message: fmt.Sprintf("invalid --hwaccel %q (expected one of: %s)", mode, strings.Join(config.ValidHWAccels, ", ")),
		}
	}
	if vaapiDevice != "" {
		validated, err := config.ValidateVAAPIDevice(vaapiDevice)
		if err != nil {
			return VideoEncoder{}, &RenderError{Message: err.Error()}
		}
		vaapiDevice = validated
	}
	if mode == "none" {
		return SoftwareEncoder, nil
	}
	if runner == nil {
		runner = defaultProbeRunner
	}

	maybeHWDecode := func(enc VideoEncoder) VideoEncoder {
		scaleVF, ok := gpuScaleProbeFilters[enc.Mode]
		if !hwdecode || !ok {
			return enc
		}
		okScale, detail := runEncoderProbe(ctx, ffmpeg, enc, scaleVF, runner)
		if okScale {
			enc.HWDecode = true
			return enc
		}
		if logFn != nil {
			logFn(fmt.Sprintf("hwdecode unavailable for %s (%s); using software decode", enc.Name, detail))
		}
		return enc
	}

	if mode == "auto" {
		sysName := strings.ToLower(platformName)
		if sysName == "" {
			sysName = runtime.GOOS
		}
		for _, candidate := range autoProbeOrder[sysName] {
			enc, _ := EncoderForMode(candidate, vaapiDevice, false)
			if ok, _ := runEncoderProbe(ctx, ffmpeg, enc, "", runner); ok {
				return maybeHWDecode(enc), nil
			}
		}
		if logFn != nil {
			logFn(fmt.Sprintf("hwaccel auto: no hardware encoder available; falling back to %s", SoftwareEncoder.Name))
		}
		return SoftwareEncoder, nil
	}

	enc, _ := EncoderForMode(mode, vaapiDevice, false)
	ok, detail := runEncoderProbe(ctx, ffmpeg, enc, "", runner)
	if ok {
		return maybeHWDecode(enc), nil
	}
	return VideoEncoder{}, &RenderError{Message: fmt.Sprintf("hwaccel %s (%s) unavailable: %s", mode, enc.Name, detail)}
}

// ClipInfo holds probed stream and duration metadata for one media file.
type ClipInfo struct {
	Path     string
	Duration float64
	Width    int
	Height   int
	HasAudio bool
}

// ProbeClip runs ffprobe on path and extracts duration, dimensions, and audio presence.
func ProbeClip(ctx context.Context, ffprobe, path string) (ClipInfo, error) {
	pctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, ffprobe, "-v", "error", "-print_format", "json", "-show_streams", "-show_format", path)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(pctx.Err(), context.DeadlineExceeded) {
			return ClipInfo{}, &ProbeError{Message: fmt.Sprintf("ffprobe timed out on %s", path)}
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			detail := "unknown error"
			if s := strings.TrimSpace(stderr.String()); s != "" {
				lines := strings.Split(s, "\n")
				detail = strings.TrimSpace(lines[len(lines)-1])
			}
			return ClipInfo{}, &ProbeError{Message: fmt.Sprintf("ffprobe failed on %s: %s", path, detail)}
		}
		return ClipInfo{}, &ProbeError{Message: fmt.Sprintf("cannot run ffprobe %q: %v", ffprobe, err)}
	}
	var data struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
			Duration  string `json:"duration"`
			Width     int    `json:"width"`
			Height    int    `json:"height"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &data); err != nil {
		return ClipInfo{}, &ProbeError{Message: fmt.Sprintf("ffprobe returned unparsable output for %s", path)}
	}
	videoIdx := -1
	hasAudio := false
	for i, s := range data.Streams {
		if s.CodecType == "video" && videoIdx == -1 {
			videoIdx = i
		}
		if s.CodecType == "audio" {
			hasAudio = true
		}
	}
	if videoIdx == -1 {
		return ClipInfo{}, &ProbeError{Message: fmt.Sprintf("no video stream in %s", path)}
	}
	durStr := data.Format.Duration
	if durStr == "" {
		durStr = data.Streams[videoIdx].Duration
	}
	dur, err := strconv.ParseFloat(strings.TrimSpace(durStr), 64)
	if err != nil || !config.IsFinite(dur) || dur <= 0 {
		return ClipInfo{}, &ProbeError{Message: fmt.Sprintf("cannot determine duration of %s", path)}
	}
	return ClipInfo{
		Path:     path,
		Duration: dur,
		Width:    data.Streams[videoIdx].Width,
		Height:   data.Streams[videoIdx].Height,
		HasAudio: hasAudio,
	}, nil
}

// ComputeVideoBitrate computes target video bitrate (bps) for --max-size-mb.
func ComputeVideoBitrate(maxSizeMB, expectedDuration float64, audioBitrateBPS int) (int, string, error) {
	if !config.IsFinite(maxSizeMB) || maxSizeMB <= 0 {
		return 0, "", fmt.Errorf("max_size_mb must be positive")
	}
	dur := expectedDuration
	if dur < 0.1 {
		dur = 0.1
	}
	totalBPS := (maxSizeMB * 8.0 * 1024.0 * 1024.0 * config.SizeBudgetOverhead) / dur
	rawVideoBPS := int(totalBPS - float64(audioBitrateBPS))
	if rawVideoBPS < config.MinVideoBitrateBPS {
		clamped := rawVideoBPS
		if clamped < 0 {
			clamped = 0
		}
		warn := fmt.Sprintf(
			"warning: --max-size-mb %g for %.1fs yields %d kbps video; clamping to %d kbps floor (output may exceed target size)",
			maxSizeMB, dur, clamped/1000, config.MinVideoBitrateBPS/1000,
		)
		return config.MinVideoBitrateBPS, warn, nil
	}
	if rawVideoBPS > config.MaxVideoBitrateBPS {
		return config.MaxVideoBitrateBPS, "", nil
	}
	return rawVideoBPS, "", nil
}

// VideoFilter builds the 1080p30 fit-and-pad filter chain, with optional GPU scaling.
func VideoFilter(extra string, enc VideoEncoder) string {
	var head string
	switch {
	case enc.HWDecode && enc.Mode == "nvenc":
		head = fmt.Sprintf("scale_cuda=%d:%d:force_original_aspect_ratio=decrease:format=nv12,hwdownload,format=nv12,", config.OutWidth, config.OutHeight)
	case enc.HWDecode && enc.Mode == "vaapi":
		head = fmt.Sprintf("scale_vaapi=w=%d:h=%d:force_original_aspect_ratio=decrease:format=nv12,hwdownload,format=nv12,", config.OutWidth, config.OutHeight)
	default:
		head = fmt.Sprintf("scale=%d:%d:force_original_aspect_ratio=decrease,", config.OutWidth, config.OutHeight)
	}
	chain := fmt.Sprintf(
		"%spad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,fps=%d,setsar=1,format=yuv420p",
		head, config.OutWidth, config.OutHeight, config.OutFPS,
	)
	if extra != "" {
		chain += "," + extra
	}
	if suffix := enc.FilterSuffix(); suffix != "" {
		chain += "," + suffix
	}
	return chain
}

// AudioFilter normalizes audio tracks to 48kHz stereo float padded with silence.
func AudioFilter(hasAudio bool) string {
	if !hasAudio {
		return ""
	}
	return fmt.Sprintf("aresample=%d,aformat=sample_fmts=fltp:channel_layouts=stereo,apad", config.OutSampleRate)
}

func commonOutputArgs(enc VideoEncoder, duration float64, dst string, forceMP4 bool) []string {
	args := []string{"-t", fmt.Sprintf("%.3f", duration)}
	args = append(args, enc.VideoArgs("fast", nil)...)
	args = append(args, "-c:a", "aac", "-b:a", "192k", "-ar", strconv.Itoa(config.OutSampleRate), "-ac", "2", "-movflags", "+faststart")
	if forceMP4 {
		args = append(args, "-f", "mp4")
	}
	return append(args, dst)
}

// NormalizeCommand builds the ffmpeg argv converting one clip to a uniform 1080p30 segment.
func NormalizeCommand(ffmpeg, src, dst string, duration float64, hasAudio bool, extraVideoFilter string, enc VideoEncoder, trimStart float64) []string {
	cmd := []string{ffmpeg, "-y", "-nostdin", "-v", "error"}
	cmd = append(cmd, enc.DecodeInputArgs()...)
	if trimStart > 0 {
		cmd = append(cmd, "-ss", fmt.Sprintf("%.3f", trimStart))
	}
	cmd = append(cmd, "-i", src)
	audioMap := "0:a:0"
	if !hasAudio {
		cmd = append(cmd, "-f", "lavfi", "-i", fmt.Sprintf("anullsrc=channel_layout=stereo:sample_rate=%d", config.OutSampleRate))
		audioMap = "1:a:0"
	}
	cmd = append(cmd, "-vf", VideoFilter(extraVideoFilter, enc))
	if af := AudioFilter(hasAudio); af != "" {
		cmd = append(cmd, "-af", af)
	}
	cmd = append(cmd, "-map", "0:v:0", "-map", audioMap)
	return append(cmd, commonOutputArgs(enc, duration, dst, false)...)
}

// SnapshotCommand builds the ffmpeg argv turning a still snapshot into a 1080p30 Ken Burns segment.
func SnapshotCommand(ffmpeg, srcImage, dst string, duration float64, extraVideoFilter string, enc VideoEncoder) []string {
	frames := int(math.Round(duration * config.OutFPS))
	if frames < 1 {
		frames = 1
	}
	overscanW := int(float64(config.OutWidth) * 1.2)
	overscanH := int(float64(config.OutHeight) * 1.2)
	vf := fmt.Sprintf(
		"scale=%d:%d:force_original_aspect_ratio=decrease,pad=%d:%d:(ow-iw)/2:(oh-ih)/2:color=black,scale=%d:%d,zoompan=z='min(zoom+0.0012,1.15)':x='iw/2-(iw/zoom/2)':y='ih/2-(ih/zoom/2)':d=%d:s=%dx%d:fps=%d,setsar=1,format=yuv420p",
		config.OutWidth, config.OutHeight, config.OutWidth, config.OutHeight,
		overscanW, overscanH, frames, config.OutWidth, config.OutHeight, config.OutFPS,
	)
	if extraVideoFilter != "" {
		vf += "," + extraVideoFilter
	}
	if suffix := enc.FilterSuffix(); suffix != "" {
		vf += "," + suffix
	}
	cmd := []string{ffmpeg, "-y", "-nostdin", "-v", "error"}
	cmd = append(cmd, enc.InputArgs()...)
	cmd = append(cmd,
		"-loop", "1", "-i", srcImage,
		"-f", "lavfi", "-i", fmt.Sprintf("anullsrc=channel_layout=stereo:sample_rate=%d", config.OutSampleRate),
		"-vf", vf,
		"-map", "0:v:0", "-map", "1:a:0",
	)
	return append(cmd, commonOutputArgs(enc, duration, dst, true)...)
}
