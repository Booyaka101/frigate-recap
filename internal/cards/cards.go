package cards

import (
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg"
	"image/png"
	"os"
	"runtime"
	"strings"

	"github.com/Booyaka101/frigate-recap/internal/config"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
	_ "golang.org/x/image/webp"
)

const EndCardMaxRows = 7

var (
	colorBG     = color.RGBA{R: 13, G: 17, B: 23, A: 255}
	colorFG     = color.RGBA{R: 230, G: 237, B: 243, A: 255}
	colorMuted  = color.RGBA{R: 139, G: 148, B: 158, A: 255}
	colorAccent = color.RGBA{R: 88, G: 166, B: 255, A: 255}
	colorRule   = color.RGBA{R: 48, G: 54, B: 61, A: 255}
)

var fontCandidates = map[string][]string{
	"windows": {"C:/Windows/Fonts/arial.ttf", "C:/Windows/Fonts/segoeui.ttf"},
	"linux": {
		"/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf",
		"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
		"/usr/share/fonts/truetype/liberation/LiberationSans-Bold.ttf",
	},
	"darwin": {
		"/System/Library/Fonts/Supplemental/Arial Bold.ttf",
		"/System/Library/Fonts/Helvetica.ttc",
	},
}

// Error represents a one-line card rendering failure.
type Error struct {
	Message string
}

func (e *Error) Error() string { return e.Message }

// CardText holds the copy rendered onto a title, end, or quiet-day card.
type CardText struct {
	Kicker   string
	Headline string
	Subline  string
	Rows     []string
	Footnote string
}

// ResolveFont returns the first existing TrueType/OpenType font file.
func ResolveFont(explicit string) string {
	var candidates []string
	if explicit != "" {
		candidates = append(candidates, explicit)
	}
	if envFont := strings.TrimSpace(os.Getenv("FRIGATE_RECAP_FONT")); envFont != "" {
		candidates = append(candidates, envFont)
	}
	candidates = append(candidates, fontCandidates[runtime.GOOS]...)
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}

// ValidateImage verifies that path is a decodable JPEG, PNG, or WebP image.
func ValidateImage(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	_, _, err = image.Decode(f)
	return err == nil
}

func rangeSpan(day config.Date, endDay *config.Date) (string, int, bool) {
	if endDay != nil && !endDay.IsZero() && endDay.After(day) {
		return day.String() + " to " + endDay.String(), day.DaysUntil(*endDay) + 1, true
	}
	return "", 0, false
}

// EndCardRows selects camera rows that fit within maxRows, summarizing overflow cleanly.
func EndCardRows(perCamera []KVCount, perLabel []KVCount, skipped int, maxRows int) []string {
	if maxRows <= 0 {
		maxRows = EndCardMaxRows
	}
	camRows := make([]string, 0, len(perCamera))
	for _, kv := range perCamera {
		dots := 24 - len(kv.Key)
		if dots < 0 {
			dots = 0
		}
		camRows = append(camRows, fmt.Sprintf("%s%s %d", kv.Key, strings.Repeat(".", dots), kv.Count))
	}
	var tail []string
	if len(perLabel) > 0 {
		parts := make([]string, 0, len(perLabel))
		for _, kv := range perLabel {
			parts = append(parts, fmt.Sprintf("%s %d", kv.Key, kv.Count))
		}
		tail = append(tail, "", strings.Join(parts, "  "))
	}
	if skipped > 0 {
		noun := "events"
		if skipped == 1 {
			noun = "event"
		}
		tail = append(tail, "", fmt.Sprintf("%d %s skipped (see manifest)", skipped, noun))
	}
	budget := maxRows - len(tail)
	if len(camRows) > budget {
		shown := budget - 1
		if shown < 1 {
			shown = 1
		}
		hidden := len(camRows) - shown
		camRows = append(camRows[:shown], fmt.Sprintf("+%d more cameras (see manifest)", hidden))
	}
	return append(camRows, tail...)
}

// KVCount preserves insertion or explicit ordering for card rows.
type KVCount struct {
	Key   string
	Count int
}

// BuildTitleCardText builds the copy for a title card.
func BuildTitleCardText(day config.Date, eventCount, cameraCount int, filterNote string, endDay *config.Date) CardText {
	headline := day.String()
	subline := day.FormatLong()
	if label, span, ok := rangeSpan(day, endDay); ok {
		headline = label
		subline = fmt.Sprintf("%d days", span)
	}
	evNoun := "events"
	if eventCount == 1 {
		evNoun = "event"
	}
	camNoun := "cameras"
	if cameraCount == 1 {
		camNoun = "camera"
	}
	body := fmt.Sprintf("%d %s from %d %s", eventCount, evNoun, cameraCount, camNoun)
	rows := []string{body}
	if filterNote != "" {
		rows = append(rows, filterNote)
	}
	return CardText{
		Kicker:   "FRIGATE RECAP",
		Headline: headline,
		Subline:  subline,
		Rows:     rows,
		Footnote: "frigate NVR",
	}
}

// BuildEndCardText builds the copy for a stats end card.
func BuildEndCardText(day config.Date, included, skipped int, perCamera, perLabel []KVCount, endDay *config.Date) CardText {
	kicker := day.String()
	headline := "DAY IN NUMBERS"
	if label, span, ok := rangeSpan(day, endDay); ok {
		kicker = label
		headline = fmt.Sprintf("%d DAYS IN NUMBERS", span)
	}
	clipNoun := "clips"
	if included == 1 {
		clipNoun = "clip"
	}
	return CardText{
		Kicker:   kicker,
		Headline: headline,
		Subline:  fmt.Sprintf("%d %s in this recap", included, clipNoun),
		Rows:     EndCardRows(perCamera, perLabel, skipped, EndCardMaxRows),
		Footnote: "made with frigate-recap",
	}
}

// BuildQuietCardText builds the copy for a quiet-day or quiet-period card.
func BuildQuietCardText(day config.Date, endDay *config.Date) CardText {
	headline := "Quiet day"
	subline := "No events recorded on " + day.String()
	if label, _, ok := rangeSpan(day, endDay); ok {
		headline = "Quiet period"
		subline = "No events recorded from " + label
	}
	return CardText{
		Kicker:   "FRIGATE RECAP",
		Headline: headline,
		Subline:  subline,
		Footnote: "made with frigate-recap",
	}
}

func DrawTitleCard(path string, day config.Date, eventCount, cameraCount int, fontPath, filterNote string, endDay *config.Date) error {
	return writeCard(path, BuildTitleCardText(day, eventCount, cameraCount, filterNote, endDay), fontPath)
}

func DrawEndCard(path string, day config.Date, included, skipped int, perCamera, perLabel []KVCount, fontPath string, endDay *config.Date) error {
	return writeCard(path, BuildEndCardText(day, included, skipped, perCamera, perLabel, endDay), fontPath)
}

func DrawQuietCard(path string, day config.Date, fontPath string, endDay *config.Date) error {
	return writeCard(path, BuildQuietCardText(day, endDay), fontPath)
}

func parseFontFile(fontPath string) (*opentype.Font, error) {
	data, err := os.ReadFile(fontPath)
	if err != nil {
		return nil, err
	}
	if fnt, err := opentype.Parse(data); err == nil {
		return fnt, nil
	}
	coll, err := opentype.ParseCollection(data)
	if err != nil {
		return nil, err
	}
	if coll.NumFonts() == 0 {
		return nil, fmt.Errorf("font collection is empty")
	}
	return coll.Font(0)
}

func makeFace(parsed *opentype.Font, size int) (font.Face, error) {
	return opentype.NewFace(parsed, &opentype.FaceOptions{
		Size:    float64(size),
		DPI:     72,
		Hinting: font.HintingFull,
	})
}

func writeCard(path string, text CardText, fontPath string) error {
	if fontPath == "" {
		return &Error{Message: "no TrueType font found; install fonts-dejavu-core (Debian/Ubuntu) or pass --font / set FRIGATE_RECAP_FONT"}
	}
	parsed, err := parseFontFile(fontPath)
	if err != nil {
		return &Error{Message: fmt.Sprintf("cannot load font %s: %v", fontPath, err)}
	}

	img := image.NewRGBA(image.Rect(0, 0, config.OutWidth, config.OutHeight))
	draw.Draw(img, img.Bounds(), &image.Uniform{C: colorBG}, image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(0, 0, 24, config.OutHeight), &image.Uniform{C: colorAccent}, image.Point{}, draw.Src)

	x := 140
	y := 190
	maxWidth := config.OutWidth - x*2

	drawFit := func(value string, topY, startSize, minSize int, clr color.Color) error {
		if value == "" {
			return nil
		}
		size := startSize
		var face font.Face
		for {
			f, err := makeFace(parsed, size)
			if err != nil {
				return &Error{Message: fmt.Sprintf("cannot render font size %d: %v", size, err)}
			}
			w := font.MeasureString(f, value).Ceil()
			face = f
			if w <= maxWidth || size <= minSize {
				break
			}
			_ = f.Close()
			step := 2
			if size > 60 {
				step = 4
			}
			size -= step
			if size < minSize {
				size = minSize
			}
		}
		defer face.Close()
		baseline := topY + face.Metrics().Ascent.Round()
		d := font.Drawer{
			Dst:  img,
			Src:  &image.Uniform{C: clr},
			Face: face,
			Dot:  fixed.P(x, baseline),
		}
		d.DrawString(value)
		return nil
	}

	if err := drawFit(text.Kicker, y, 44, 44, colorAccent); err != nil {
		return err
	}
	y += 78
	if err := drawFit(text.Headline, y, 148, 48, colorFG); err != nil {
		return err
	}
	y += 196
	if err := drawFit(text.Subline, y, 52, 24, colorMuted); err != nil {
		return err
	}
	y += 108
	for _, row := range text.Rows {
		clr := colorFG
		if row == "" {
			clr = colorRule
		}
		if err := drawFit(row, y, 40, 18, clr); err != nil {
			return err
		}
		y += 58
	}
	if err := drawFit(text.Footnote, config.OutHeight-90, 30, 30, colorMuted); err != nil {
		return err
	}

	out, err := os.Create(path)
	if err != nil {
		return &Error{Message: fmt.Sprintf("cannot write card %s: %v", path, err)}
	}
	if err := png.Encode(out, img); err != nil {
		_ = out.Close()
		return &Error{Message: fmt.Sprintf("cannot encode card %s: %v", path, err)}
	}
	if err := out.Close(); err != nil {
		return &Error{Message: fmt.Sprintf("cannot finalize card %s: %v", path, err)}
	}
	return nil
}
