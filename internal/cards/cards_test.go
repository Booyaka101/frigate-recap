package cards

import (
	"image"
	_ "image/png"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Booyaka101/frigate-recap/internal/config"
)

func TestCardTextAndEndCardRows(t *testing.T) {
	cams := make([]KVCount, 10)
	for i := 0; i < 10; i++ {
		name := "cam_0" + string(rune('0'+i))
		cams[i] = KVCount{Key: name, Count: i + 1}
	}
	got := EndCardRows(cams, []KVCount{{Key: "person", Count: 5}, {Key: "car", Count: 2}}, 3, EndCardMaxRows)
	want := []string{
		"cam_00.................. 1",
		"cam_01.................. 2",
		"+8 more cameras (see manifest)",
		"",
		"person 5  car 2",
		"",
		"3 events skipped (see manifest)",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("EndCardRows mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}

	start := config.Date{Year: 2026, Month: 12, Day: 20}
	end := config.Date{Year: 2026, Month: 12, Day: 26}
	title := BuildTitleCardText(start, 12, 3, "", &end)
	if title.Headline != "2026-12-20 to 2026-12-26" || title.Subline != "7 days" {
		t.Fatalf("multi-day title mismatch: %+v", title)
	}
	endText := BuildEndCardText(start, 12, 1, nil, nil, &end)
	if endText.Kicker != "2026-12-20 to 2026-12-26" || endText.Headline != "7 DAYS IN NUMBERS" {
		t.Fatalf("multi-day end mismatch: %+v", endText)
	}
	quiet := BuildQuietCardText(start, &end)
	if quiet.Headline != "Quiet period" {
		t.Fatalf("multi-day quiet mismatch: %+v", quiet)
	}
}

func TestRenderPNGCardsAndValidateImage(t *testing.T) {
	font := ResolveFont("")
	if font == "" {
		t.Skip("no system TrueType font available")
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "title.png")
	start := config.Date{Year: 2026, Month: 12, Day: 20}
	end := config.Date{Year: 2026, Month: 12, Day: 26}
	if err := DrawTitleCard(out, start, 8, 2, font, "filtered: camera=front_door", &end); err != nil {
		t.Fatalf("DrawTitleCard failed: %v", err)
	}
	if !ValidateImage(out) {
		t.Fatal("rendered PNG failed ValidateImage")
	}
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cfg, format, err := image.DecodeConfig(f)
	if err != nil || format != "png" || cfg.Width != config.OutWidth || cfg.Height != config.OutHeight {
		t.Fatalf("unexpected PNG metadata: %+v fmt=%s err=%v", cfg, format, err)
	}
	bad := filepath.Join(dir, "bad.jpg")
	_ = os.WriteFile(bad, []byte("not an image"), 0o644)
	if ValidateImage(bad) {
		t.Fatal("corrupt image passed ValidateImage")
	}
}
