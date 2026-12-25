package httpx

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// WIB is Jakarta time. It is a fixed zone, not LoadLocation("Asia/Jakarta"):
// Jakarta has no daylight saving, and a fixed zone cannot fail in an image
// without tzdata.
var WIB = time.FixedZone("WIB", 7*60*60)

var (
	zonedLayouts = []string{
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05Z0700",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05Z0700",
	}
	localLayouts = []string{
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04",
		"2006-01-02 15:04",
		"2006-01-02",
	}
	// An unencoded "+07:00" in a query string arrives as " 07:00", because "+"
	// means a space there.
	lostPlus = regexp.MustCompile(`(\d) (\d{2}:?\d{2})$`)
)

// ParseTime reads a time sent in a query string. It accepts RFC3339 and the
// common near-misses scripts send: the offset's "+" decoded to a space, a value
// encoded twice (%252B), "+0700", a space in place of "T", and values with no
// zone, which are read as WIB (a bare date is midnight WIB). Anything that
// parses as RFC3339 today parses to the same instant. The error quotes the
// received value and an example of the expected format.
func ParseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, ok := parseLayouts(s); ok {
		return t, nil
	}
	// Repaired only after the plain layouts fail, so "2026-11-01 00:00" stays
	// a date and time instead of being read as a date with a +00:00 offset.
	fixed := s
	if strings.Contains(fixed, "%") {
		if u, err := url.QueryUnescape(fixed); err == nil {
			fixed = u
		}
	}
	fixed = lostPlus.ReplaceAllString(fixed, "$1+$2")
	if t, ok := parseLayouts(fixed); ok {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cannot read %q as a time; send RFC3339, e.g. 2026-11-01T00:00:00+07:00", s)
}

// ParamError is an error in one query parameter.
type ParamError struct{ Param, Msg string }

func (e *ParamError) Error() string { return e.Msg }

// ParseRange reads the required from and to query parameters with ParseTime.
// The error names the parameter that failed.
func ParseRange(q url.Values) (from, to time.Time, err error) {
	if from, err = ParseTime(q.Get("from")); err != nil {
		return from, to, &ParamError{"from", "from: " + err.Error()}
	}
	if to, err = ParseTime(q.Get("to")); err != nil {
		return from, to, &ParamError{"to", "to: " + err.Error()}
	}
	return from, to, nil
}

func parseLayouts(s string) (time.Time, bool) {
	for _, l := range zonedLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	for _, l := range localLayouts {
		if t, err := time.ParseInLocation(l, s, WIB); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// Midnight is 00:00 WIB of the day t falls on.
func Midnight(t time.Time) time.Time {
	y, m, d := t.In(WIB).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, WIB)
}
