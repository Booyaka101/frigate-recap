package config

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// HasControlChars reports whether s contains ASCII C0, DEL, or C1 control characters.
func HasControlChars(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return r < 32 || (r >= 0x7F && r <= 0x9F)
	})
}

// EnvLookup reads key from env when non-nil, falling back to os.Getenv otherwise.
func EnvLookup(env map[string]string, key string) string {
	if env != nil {
		return env[key]
	}
	return os.Getenv(key)
}

// SleepWithContext waits for d or returns early if ctx is canceled.
func SleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// AsFloat converts numeric JSON values (or numeric strings) to float64.
func AsFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

// StripControlChars replaces control characters with spaces and collapses whitespace.
func StripControlChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 32 || (r >= 0x7F && r <= 0x9F) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// SafeSlug normalizes a camera or segment name for filenames and MQTT topics.
func SafeSlug(name string) string {
	trimmed := strings.TrimSpace(name)
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "camera"
	}
	return out
}

// RoundDecimals rounds using IEEE-754 round-half-to-even to match Python round(x, n).
func RoundDecimals(val float64, prec int) float64 {
	out, err := strconv.ParseFloat(strconv.FormatFloat(val, 'f', prec, 64), 64)
	if err != nil {
		return val
	}
	return out
}

// ParseBoolEnv parses common truthy environment variable values.
func ParseBoolEnv(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// ClampRetryAfter clamps a finite retry delay in seconds to [0, capSec].
func ClampRetryAfter(delay, capSec float64) (float64, bool) {
	if !IsFinite(delay) {
		return 0, false
	}
	if delay < 0 {
		return 0, true
	}
	if delay > capSec {
		return capSec, true
	}
	return delay, true
}

// ParseRetryAfter parses a numeric Retry-After header clamped to [0, capSec].
func ParseRetryAfter(header string, capSec float64) (float64, bool) {
	trimmed := strings.TrimSpace(header)
	if trimmed == "" {
		return 0, false
	}
	delay, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return 0, false
	}
	return ClampRetryAfter(delay, capSec)
}

// IsFinite reports whether v is neither NaN nor infinite.
func IsFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// IsHTTPURL reports whether raw parses as an http or https URL with a non-empty host.
func IsHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != ""
}

// RedactBaseURL strips userinfo, query parameters, and fragments from a base URL while keeping any path prefix.
func RedactBaseURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		if strings.Contains(trimmed, "@") {
			return "[REDACTED]"
		}
		return strings.TrimRight(trimmed, "/")
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/")
}

// EffectiveTZName returns tzName when set, or time.Local's name when it is a valid IANA zone.
func EffectiveTZName(tzName string) string {
	if trimmed := strings.TrimSpace(tzName); trimmed != "" {
		return trimmed
	}
	localName := time.Local.String()
	if localName == "" || localName == "Local" {
		return ""
	}
	if _, err := time.LoadLocation(localName); err != nil {
		return ""
	}
	return localName
}

// BuildTLSConfig builds a TLS 1.2+ config optionally trusting an extra PEM CA bundle or skipping verification.
func BuildTLSConfig(caCertPath string, insecure bool, serverName string) (*tls.Config, error) {
	caPath := strings.TrimSpace(caCertPath)
	if caPath == "" && !insecure && serverName == "" {
		return nil, nil
	}
	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: insecure,
		ServerName:         serverName,
	}
	if caPath != "" {
		pemBytes, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("cannot read CA cert %q: %w", caPath, err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("no valid PEM certificates found in CA cert %q", caPath)
		}
		tlsCfg.RootCAs = pool
	}
	return tlsCfg, nil
}

// FormatCompactFloat formats floats like Python's :g specifier for filter lines.
func FormatCompactFloat(v float64) string {
	return fmt.Sprintf("%g", v)
}

// ValidateVAAPIDevice checks that a DRM render node path is non-empty and free of control characters.
func ValidateVAAPIDevice(value string) (string, error) {
	if value == "" || strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("invalid --vaapi-device: path must not be empty")
	}
	if HasControlChars(value) {
		return "", fmt.Errorf("invalid --vaapi-device: control characters are not allowed")
	}
	return value, nil
}
