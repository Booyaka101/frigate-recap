package config

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

// Version matches the release tag.
const Version = "1.1.0"

const (
	OutWidth                  = 1920
	OutHeight                 = 1080
	OutFPS                    = 30
	OutSampleRate             = 48000
	AudioBitrateBPS           = 192_000
	MinVideoBitrateBPS        = 250_000
	MaxVideoBitrateBPS        = 500_000_000
	SizeBudgetOverhead        = 0.92
	TitleSeconds              = 1.5
	EndSeconds                = 1.5
	QuietSeconds              = 5.0
	XfadeSeconds              = 0.4
	DefaultMaxClipSeconds     = 15.0
	DefaultPreCaptureSeconds  = 5.0
	DefaultSnapshotSeconds    = 3.0
	DefaultMQTTTopic          = "frigate_recap/status"
	DefaultVAAPIDevice        = "/dev/dri/renderD128"
	MaxRangeDays              = 31
	MinClipSeconds            = XfadeSeconds + 0.1
	DefaultRetryAttempts      = 3
	DefaultRetryBackoffSecond = 1.0
)

var (
	ValidSources    = []string{"events", "review"}
	ValidSeverities = []string{"alert", "detection", "all"}
	ValidHWAccels   = []string{"none", "auto", "vaapi", "nvenc", "qsv", "videotoolbox"}
)

// Date represents a civil calendar date (YYYY-MM-DD) independent of timezone.
type Date struct {
	Year  int
	Month time.Month
	Day   int
}

func (d Date) asUTC() time.Time {
	return time.Date(d.Year, d.Month, d.Day, 0, 0, 0, 0, time.UTC)
}

func (d Date) IsZero() bool {
	return d.Year == 0 && d.Month == 0 && d.Day == 0
}

func (d Date) String() string {
	return fmt.Sprintf("%04d-%02d-%02d", d.Year, int(d.Month), d.Day)
}

func (d Date) AddDays(n int) Date {
	t := d.asUTC().AddDate(0, 0, n)
	return Date{Year: t.Year(), Month: t.Month(), Day: t.Day()}
}

func (d Date) Before(other Date) bool {
	return d.asUTC().Before(other.asUTC())
}

func (d Date) After(other Date) bool {
	return d.asUTC().After(other.asUTC())
}

// DaysUntil returns the signed day difference (other - d).
func (d Date) DaysUntil(other Date) int {
	return int(other.asUTC().Sub(d.asUTC()).Hours() / 24)
}

// FormatLong formats a date like Python's "%A, %d %B %Y" with leading zero stripped on day.
func (d Date) FormatLong() string {
	t := d.asUTC()
	return fmt.Sprintf("%s, %d %s %d", t.Weekday().String(), t.Day(), t.Month().String(), t.Year())
}

// ParseDay parses a strict YYYY-MM-DD date string.
func ParseDay(value, flagName string) (Date, error) {
	if len(value) != 10 {
		return Date{}, fmt.Errorf("invalid %s %q (expected YYYY-MM-DD)", flagName, value)
	}
	t, err := time.Parse("2006-01-02", value)
	if err != nil {
		return Date{}, fmt.Errorf("invalid %s %q (expected YYYY-MM-DD)", flagName, value)
	}
	return Date{Year: t.Year(), Month: t.Month(), Day: t.Day()}, nil
}

// TimeOfDay represents a wall-clock HH:MM[:SS] time without a date.
type TimeOfDay struct {
	Hour   int
	Minute int
	Second int
}

func (t TimeOfDay) String() string {
	if t.Second != 0 {
		return fmt.Sprintf("%02d:%02d:%02d", t.Hour, t.Minute, t.Second)
	}
	return fmt.Sprintf("%02d:%02d", t.Hour, t.Minute)
}

func (t TimeOfDay) TotalSeconds() int {
	return t.Hour*3600 + t.Minute*60 + t.Second
}

func (t TimeOfDay) Before(other TimeOfDay) bool {
	return t.TotalSeconds() < other.TotalSeconds()
}

// ParseTimeOfDay parses HH:MM or HH:MM:SS into a wall-clock TimeOfDay.
func ParseTimeOfDay(value, flagName string) (TimeOfDay, error) {
	raw := strings.TrimSpace(value)
	parts := strings.Split(raw, ":")
	if len(parts) != 2 && len(parts) != 3 {
		return TimeOfDay{}, fmt.Errorf("invalid %s %q (expected HH:MM or HH:MM:SS)", flagName, value)
	}
	nums := make([]int, len(parts))
	for i, p := range parts {
		if len(p) != 2 || p[0] < '0' || p[0] > '9' || p[1] < '0' || p[1] > '9' {
			return TimeOfDay{}, fmt.Errorf("invalid %s %q (expected HH:MM or HH:MM:SS)", flagName, value)
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return TimeOfDay{}, fmt.Errorf("invalid %s %q (expected HH:MM or HH:MM:SS)", flagName, value)
		}
		nums[i] = n
	}
	sec := 0
	if len(nums) == 3 {
		sec = nums[2]
	}
	if nums[0] > 23 || nums[1] > 59 || sec > 59 {
		return TimeOfDay{}, fmt.Errorf("invalid %s %q (expected HH:MM or HH:MM:SS)", flagName, value)
	}
	return TimeOfDay{Hour: nums[0], Minute: nums[1], Second: sec}, nil
}

// ResolveTZ resolves an IANA timezone name; empty means local system timezone (nil).
func ResolveTZ(name string) (*time.Location, error) {
	if name == "" {
		return nil, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("unknown timezone %q", name)
	}
	return loc, nil
}

func effectiveLoc(loc *time.Location) *time.Location {
	if loc == nil {
		return time.Local
	}
	return loc
}

// DateRangeWindow returns the epoch-second window [start, end) covering inclusive local days.
// Constructing wall-clock times in loc preserves 23h/25h DST transitions accurately.
func DateRangeWindow(startDay, endDay Date, loc *time.Location, since, until *TimeOfDay) (float64, float64, error) {
	if endDay.Before(startDay) {
		return 0, 0, fmt.Errorf("invalid date range: start (%s) is after end (%s)", startDay, endDay)
	}
	if since != nil && until != nil && *since == *until {
		return 0, 0, fmt.Errorf("--since and --until must not be identical")
	}
	tz := effectiveLoc(loc)
	localDT := func(d Date, t TimeOfDay) time.Time {
		return time.Date(d.Year, d.Month, d.Day, t.Hour, t.Minute, t.Second, 0, tz)
	}
	midnight := TimeOfDay{}
	if startDay == endDay && (since != nil || until != nil) {
		sTime := midnight
		if since != nil {
			sTime = *since
		}
		startDT := localDT(startDay, sTime)
		var endDT time.Time
		if until == nil {
			endDT = localDT(endDay.AddDays(1), midnight)
		} else if since != nil && until.Before(*since) {
			endDT = localDT(endDay.AddDays(1), *until)
		} else {
			endDT = localDT(endDay, *until)
		}
		return float64(startDT.Unix()), float64(endDT.Unix()), nil
	}
	startDT := localDT(startDay, midnight)
	endDT := localDT(endDay.AddDays(1), midnight)
	return float64(startDT.Unix()), float64(endDT.Unix()), nil
}

// ResolveDateRange converts CLI date flags into an inclusive (startDay, endDay) pair.
func ResolveDateRange(dayStr, fromStr, toStr string, hasDays bool, days int, loc *time.Location, today *Date) (Date, Date, error) {
	hasRange := fromStr != "" || toStr != ""
	if dayStr != "" && (hasRange || hasDays) {
		return Date{}, Date{}, fmt.Errorf("--day cannot be combined with --from, --to, or --days")
	}
	if hasDays && hasRange {
		return Date{}, Date{}, fmt.Errorf("--days cannot be combined with --from or --to")
	}
	if (fromStr == "") != (toStr == "") {
		return Date{}, Date{}, fmt.Errorf("--from and --to must be used together")
	}
	if dayStr != "" {
		parsed, err := ParseDay(dayStr, "--day")
		if err != nil {
			return Date{}, Date{}, err
		}
		return parsed, parsed, nil
	}
	if fromStr != "" && toStr != "" {
		startDay, err := ParseDay(fromStr, "--from")
		if err != nil {
			return Date{}, Date{}, err
		}
		endDay, err := ParseDay(toStr, "--to")
		if err != nil {
			return Date{}, Date{}, err
		}
		if startDay.After(endDay) {
			return Date{}, Date{}, fmt.Errorf("--from (%s) must not be after --to (%s)", startDay, endDay)
		}
		span := startDay.DaysUntil(endDay) + 1
		if span > MaxRangeDays {
			return Date{}, Date{}, fmt.Errorf("date range spans %d days (maximum is %d)", span, MaxRangeDays)
		}
		return startDay, endDay, nil
	}
	var refToday Date
	if today != nil {
		refToday = *today
	} else {
		now := time.Now().In(effectiveLoc(loc))
		refToday = Date{Year: now.Year(), Month: now.Month(), Day: now.Day()}
	}
	yesterday := refToday.AddDays(-1)
	if hasDays {
		if days < 1 || days > MaxRangeDays {
			return Date{}, Date{}, fmt.Errorf("--days must be between 1 and %d", MaxRangeDays)
		}
		return yesterday.AddDays(-(days - 1)), yesterday, nil
	}
	return yesterday, yesterday, nil
}

// RecapConfig holds validated runtime configuration for one recap invocation.
type RecapConfig struct {
	BaseURL           string
	Day               Date
	EndDay            *Date
	SinceTime         *TimeOfDay
	UntilTime         *TimeOfDay
	APIKey            string
	BearerToken       string
	FrigateUser       string
	FrigatePassword   string
	CACert            string
	InsecureTLS       bool
	Source            string
	Severity          string
	Camera            string
	SplitByCamera     bool
	Labels            []string
	Zone              string
	MinScore          *float64
	MaxClipSeconds    float64
	MaxClips          *int
	MaxSizeMB         *float64
	TrimOverlaps      bool
	PreCaptureSeconds float64
	SnapshotFallback  bool
	SnapshotSeconds   float64
	OutDir            string
	FontPath          string
	FFmpeg            string
	FFprobe           string
	HWAccel           string
	HWDecode          bool
	VAAPIDevice       string
	TitleSeconds      float64
	EndSeconds        float64
	XfadeSeconds      float64
	TZName            string
	DeliverTelegram   bool
	DeliverDiscord    bool
	DeliverWebhook    *string
	MQTTBroker        string
	MQTTTopic         string
	MQTTRetain        bool
	MQTTHADiscovery   bool
}

func (c RecapConfig) EffectiveEndDay() Date {
	if c.EndDay != nil && !c.EndDay.IsZero() {
		return *c.EndDay
	}
	return c.Day
}

func (c RecapConfig) IsMultiDay() bool {
	return c.EffectiveEndDay().After(c.Day)
}

func (c RecapConfig) DayCount() int {
	return c.Day.DaysUntil(c.EffectiveEndDay()) + 1
}

func (c RecapConfig) formatRange(sep string) string {
	if c.IsMultiDay() {
		return c.Day.String() + sep + c.EffectiveEndDay().String()
	}
	return c.Day.String()
}

func (c RecapConfig) DateSlug() string { return c.formatRange("_to_") }

func (c RecapConfig) DateLabel() string { return c.formatRange(" to ") }

func (c RecapConfig) EffectiveSeverity() string {
	if c.Source != "review" {
		return ""
	}
	if c.Severity == "" {
		return "alert"
	}
	return c.Severity
}

func (c RecapConfig) TZ() (*time.Location, error) {
	return ResolveTZ(c.TZName)
}

func (c RecapConfig) Window() (float64, float64, error) {
	loc, err := c.TZ()
	if err != nil {
		return 0, 0, err
	}
	return DateRangeWindow(c.Day, c.EffectiveEndDay(), loc, c.SinceTime, c.UntilTime)
}

func (c RecapConfig) VideoName() string {
	return "recap-" + c.DateSlug() + ".mp4"
}

func (c RecapConfig) ManifestName() string {
	return "recap-" + c.DateSlug() + ".json"
}

func boolFromEnv(name string) bool {
	return ParseBoolEnv(os.Getenv(name))
}

func FrigateUserFromEnv() string {
	return strings.TrimSpace(os.Getenv("FRIGATE_USER"))
}

func FrigatePasswordFromEnv() string {
	return os.Getenv("FRIGATE_PASSWORD")
}

func CACertFromEnv() string {
	return strings.TrimSpace(os.Getenv("FRIGATE_CA_CERT"))
}

func InsecureTLSFromEnv() bool {
	return boolFromEnv("FRIGATE_INSECURE_TLS")
}

func BaseURLFromEnv() string {
	return strings.TrimRight(strings.TrimSpace(os.Getenv("FRIGATE_URL")), "/")
}

func APIKeyFromEnv() string {
	return strings.TrimSpace(os.Getenv("FRIGATE_API_KEY"))
}

func BearerFromEnv() string {
	return strings.TrimSpace(os.Getenv("FRIGATE_TOKEN"))
}

func HWAccelFromEnv() (string, error) {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv("FRIGATE_RECAP_HWACCEL")))
	if raw == "" {
		return "none", nil
	}
	if !slices.Contains(ValidHWAccels, raw) {
		return "", fmt.Errorf("invalid FRIGATE_RECAP_HWACCEL %q (expected one of: %s)", raw, strings.Join(ValidHWAccels, ", "))
	}
	return raw, nil
}

func HWDecodeFromEnv() bool {
	return boolFromEnv("FRIGATE_RECAP_HWDECODE")
}

func VAAPIDeviceFromEnv() (string, error) {
	raw, ok := os.LookupEnv("FRIGATE_RECAP_VAAPI_DEVICE")
	if !ok || raw == "" {
		return DefaultVAAPIDevice, nil
	}
	return ValidateVAAPIDevice(raw)
}

func MQTTBrokerFromEnv() string {
	if direct := strings.TrimSpace(os.Getenv("FRIGATE_RECAP_MQTT_BROKER")); direct != "" {
		return direct
	}
	host := strings.TrimSpace(os.Getenv("MQTT_HOST"))
	if host == "" {
		return ""
	}
	port := strings.TrimSpace(os.Getenv("MQTT_PORT"))
	scheme := "mqtt"
	if boolFromEnv("MQTT_TLS") {
		scheme = "mqtts"
	}
	if port != "" {
		return fmt.Sprintf("%s://%s:%s", scheme, host, port)
	}
	return fmt.Sprintf("%s://%s", scheme, host)
}

func MQTTTopicFromEnv() string {
	if t := strings.TrimSpace(os.Getenv("FRIGATE_RECAP_MQTT_TOPIC")); t != "" {
		return t
	}
	return DefaultMQTTTopic
}

func MQTTRetainFromEnv() bool {
	return boolFromEnv("FRIGATE_RECAP_MQTT_RETAIN")
}

func MQTTHADiscoveryFromEnv() bool {
	return boolFromEnv("FRIGATE_RECAP_MQTT_HA_DISCOVERY")
}
