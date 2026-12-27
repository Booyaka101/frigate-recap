package normalize

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Booyaka101/frigate-recap/internal/config"
)

func TestComputeVideoBitrateBaseline(t *testing.T) {
	cases := []struct {
		mb   float64
		dur  float64
		bps  int
		warn string
	}{
		{45.0, 23.9, 14338894, ""},
		{1.0, 120.0, 250000, "warning: --max-size-mb 1 for 120.0s yields 0 kbps video; clamping to 250 kbps floor (output may exceed target size)"},
		{2000.0, 5.0, 500000000, ""},
		{10.0, 0.05, 500000000, ""},
	}
	for _, tc := range cases {
		bps, warn, err := ComputeVideoBitrate(tc.mb, tc.dur, config.AudioBitrateBPS)
		if err != nil || bps != tc.bps || warn != tc.warn {
			t.Fatalf("(%g, %g): got (%d, %q, %v), want (%d, %q)", tc.mb, tc.dur, bps, warn, err, tc.bps, tc.warn)
		}
	}
}

func TestProbeHWAccelOrderAndFallback(t *testing.T) {
	enc, err := ProbeHWAccel(context.Background(), "ffmpeg", "none", "", false, "linux", nil, func(context.Context, []string) (string, int, error) {
		t.Fatal("must not spawn ffmpeg for hwaccel=none")
		return "", 0, nil
	})
	if err != nil || enc != SoftwareEncoder {
		t.Fatalf("none mode: %+v err=%v", enc, err)
	}

	var tried []string
	enc, err = ProbeHWAccel(context.Background(), "ffmpeg", "auto", "/dev/dri/renderD129", false, "linux", nil, func(_ context.Context, argv []string) (string, int, error) {
		idx := slices.Index(argv, "-c:v")
		codec := argv[idx+1]
		tried = append(tried, codec)
		if codec == "h264_vaapi" {
			return "", 0, nil
		}
		return "init failed", 1, nil
	})
	if err != nil || !slices.Equal(tried, []string{"h264_nvenc", "h264_vaapi"}) || enc.Name != "h264_vaapi" || enc.VAAPIDevice != "/dev/dri/renderD129" {
		t.Fatalf("linux auto: tried=%v enc=%+v err=%v", tried, enc, err)
	}

	// hwdecode probe falls back cleanly when scale filter fails.
	calls := 0
	var logs []string
	enc, err = ProbeHWAccel(context.Background(), "ffmpeg", "nvenc", "", true, "linux", func(s string) { logs = append(logs, s) }, func(context.Context, []string) (string, int, error) {
		calls++
		if calls == 1 {
			return "", 0, nil
		}
		return "No such filter: 'scale_cuda'", 1, nil
	})
	if err != nil || enc.Name != "h264_nvenc" || enc.HWDecode || len(logs) != 1 {
		t.Fatalf("hwdecode fallback: enc=%+v logs=%v err=%v", enc, logs, err)
	}

	// Explicit unavailable encoder extracts root-cause stderr line.
	stderr := "[h264_nvenc @ 0x1] Cannot load libcuda.so.1\nCould not open encoder before EOF\nNothing was written\n"
	_, err = ProbeHWAccel(context.Background(), "ffmpeg", "nvenc", "", false, "linux", nil, func(context.Context, []string) (string, int, error) {
		return stderr, 1, nil
	})
	var re *RenderError
	if !errors.As(err, &re) || !strings.Contains(re.Message, "Cannot load libcuda.so.1") {
		t.Fatalf("expected RenderError with root cause, got %v", err)
	}
}

func TestVAAPIAndSnapshotCommands(t *testing.T) {
	vaapi, _ := EncoderForMode("vaapi", "/dev/dri/renderD128", true)
	norm := NormalizeCommand("ffmpeg", "in.mp4", "seg.mp4", 5, true, "drawtext=a=b", vaapi, 3)
	if slices.Index(norm, "-vaapi_device") >= slices.Index(norm, "-i") || slices.Index(norm, "-ss") >= slices.Index(norm, "-i") {
		t.Fatalf("bad input arg order: %v", norm)
	}
	if slices.Contains(norm, "-pix_fmt") {
		t.Fatalf("VAAPI must omit -pix_fmt: %v", norm)
	}
	vf := norm[slices.Index(norm, "-vf")+1]
	if !strings.HasPrefix(vf, "scale_vaapi=") || !strings.HasSuffix(vf, ",format=nv12,hwupload") {
		t.Fatalf("unexpected VAAPI filter: %s", vf)
	}

	snap := SnapshotCommand("ffmpeg", "snap.jpg", "seg.mp4", 3, "drawtext=a=b", vaapi)
	if !strings.Contains(snap[slices.Index(snap, "-vf")+1], "zoompan=") {
		t.Fatalf("snapshot missing zoompan: %v", snap)
	}
}
