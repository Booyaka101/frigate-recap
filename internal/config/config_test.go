package config

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestResolveDateRangeAndDST(t *testing.T) {
	today := Date{Year: 2026, Month: 12, Day: 27}
	s, e, err := ResolveDateRange("", "", "", true, 7, nil, &today)
	if err != nil || s.String() != "2026-12-20" || e.String() != "2026-12-26" {
		t.Fatalf("7 days: %s..%s err=%v", s, e, err)
	}
	s, e, err = ResolveDateRange("", "", "", false, 0, nil, &today)
	if err != nil || s.String() != "2026-12-26" || e.String() != "2026-12-26" {
		t.Fatalf("default yesterday: %s..%s err=%v", s, e, err)
	}

	for _, tc := range []struct {
		day, from, to string
		hasDays       bool
		days          int
	}{
		{"2026-12-20", "", "", true, 7},
		{"2026-12-20", "2026-12-20", "2026-12-26", false, 0},
		{"", "2026-12-20", "2026-12-26", true, 7},
		{"", "2026-12-20", "", false, 0},
		{"", "2026-12-26", "2026-12-20", false, 0},
		{"", "2026-11-01", "2026-12-02", false, 0},
		{"", "", "", true, 0},
		{"", "", "", true, 32},
		{"bad", "", "", false, 0},
	} {
		if _, _, err := ResolveDateRange(tc.day, tc.from, tc.to, tc.hasDays, tc.days, nil, &today); err == nil {
			t.Fatalf("expected error for %+v", tc)
		}
	}

	ny, err := ResolveTZ("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	// 2026-03-08 US spring-forward (23h), 2026-11-01 fall-back (25h).
	spS, spE, err := DateRangeWindow(Date{2026, 3, 7}, Date{2026, 3, 9}, ny, nil, nil)
	if err != nil || spE-spS != 71*3600 {
		t.Fatalf("spring window diff=%v err=%v", spE-spS, err)
	}
	faS, faE, err := DateRangeWindow(Date{2026, 10, 31}, Date{2026, 11, 2}, ny, nil, nil)
	if err != nil || faE-faS != 73*3600 {
		t.Fatalf("fall window diff=%v err=%v", faE-faS, err)
	}

	// Overnight single-day window 22:00..06:00 -> 8h.
	since := TimeOfDay{Hour: 22}
	until := TimeOfDay{Hour: 6}
	os1, oe1, err := DateRangeWindow(Date{2026, 12, 20}, Date{2026, 12, 20}, time.UTC, &since, &until)
	if err != nil || oe1-os1 != 8*3600 {
		t.Fatalf("overnight window diff=%v err=%v", oe1-os1, err)
	}
}

func TestTimeOfDayDeviceAndHelpers(t *testing.T) {
	tod, err := ParseTimeOfDay("08:30:15", "--since")
	if err != nil || tod.String() != "08:30:15" {
		t.Fatalf("got %+v err=%v", tod, err)
	}
	for _, bad := range []string{"25:00", "8:00", "08:60", "bad"} {
		if _, err := ParseTimeOfDay(bad, "--since"); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
	for _, bad := range []string{"", "   ", "/dev/dri/renderD128\n", "/dev/dri/\x00a", "/dev/dri/\x7f"} {
		if _, err := ValidateVAAPIDevice(bad); err == nil {
			t.Fatalf("expected error for %q", bad)
		}
	}
	if got, ok := ParseRetryAfter("42", 30); !ok || got != 30 {
		t.Fatalf("Retry-After clamp: %v %v", got, ok)
	}
	if _, ok := ParseRetryAfter("NaN", 30); ok {
		t.Fatal("expected NaN Retry-After rejected")
	}
	if !math.IsNaN(math.NaN()) || IsFinite(math.Inf(1)) || IsFinite(math.NaN()) {
		t.Fatal("IsFinite mismatch")
	}
	if SafeSlug("front/yard+1#") != "front_yard_1" || SafeSlug("!!!") != "camera" {
		t.Fatalf("SafeSlug mismatch")
	}
	if RoundDecimals(2.5, 0) != 2 || RoundDecimals(3.5, 0) != 4 {
		t.Fatalf("expected round-half-to-even")
	}
	t.Setenv("FRIGATE_RECAP_HWACCEL", "vulkan")
	if _, err := HWAccelFromEnv(); err == nil {
		t.Fatal("expected invalid FRIGATE_RECAP_HWACCEL error")
	}
	if got := RedactBaseURL("https://admin:s3cr3t@frigate.lan:8971/nvr/?k=v#frag"); got != "https://frigate.lan:8971/nvr" {
		t.Fatalf("RedactBaseURL = %q", got)
	}
	if got := RedactBaseURL("not a url with@secret"); got != "[REDACTED]" {
		t.Fatalf("RedactBaseURL malformed = %q", got)
	}
	if got := EffectiveTZName("America/New_York"); got != "America/New_York" {
		t.Fatalf("EffectiveTZName = %q", got)
	}
	badPEM := filepath.Join(t.TempDir(), "bad.pem")
	_ = os.WriteFile(badPEM, []byte("not pem"), 0o600)
	if _, err := BuildTLSConfig(filepath.Join(t.TempDir(), "nope.pem"), false, ""); err == nil {
		t.Fatal("expected missing CA file error")
	}
	if _, err := BuildTLSConfig(badPEM, false, ""); err == nil {
		t.Fatal("expected invalid PEM error")
	}
}
