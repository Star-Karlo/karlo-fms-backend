package drivingscore

import (
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/sop"
)

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.ParseInLocation("2006-01-02 15:04:05", s, httpx.WIB)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestPeriod(t *testing.T) {
	for _, c := range []struct{ name, now, from, to string }{
		{"daily", "2026-12-20 00:00:00", "2026-12-20", "2026-12-21"},
		{"daily", "2026-12-20 23:59:59", "2026-12-20", "2026-12-21"},
		{"weekly", "2026-12-20 23:59:59", "2026-12-14", "2026-12-21"}, // Sunday
		{"weekly", "2026-12-21 00:00:00", "2026-12-21", "2026-12-28"}, // Monday
		{"weekly", "2026-12-26 12:00:00", "2026-12-21", "2026-12-28"}, // Saturday
		{"monthly", "2026-11-30 23:59:59", "2026-11-01", "2026-12-01"},
		{"monthly", "2026-12-01 00:00:00", "2026-12-01", "2027-01-01"},
	} {
		// The server's own zone must not matter.
		from, to := period(c.name, at(t, c.now).UTC())
		if !from.Equal(at(t, c.from+" 00:00:00")) || !to.Equal(at(t, c.to+" 00:00:00")) {
			t.Errorf("%s at %s: %s to %s, want %s to %s", c.name, c.now, from, to, c.from, c.to)
		}
	}
}

func TestCountRepeats(t *testing.T) {
	start := at(t, "2026-12-20 08:00:00")
	day := func(events ...event) map[string]int {
		return count(events, httpx.Midnight(start), httpx.Midnight(start).AddDate(0, 0, 1))
	}
	on := func(key string, after time.Duration) event { return event{key: key, at: start.Add(after)} }

	if n := day(on("phone", 0), on("phone", 4*time.Minute+59*time.Second))["phone"]; n != 1 {
		t.Errorf("4:59 apart: %d, want 1", n)
	}
	if n := day(on("phone", 0), on("phone", 5*time.Minute+time.Second))["phone"]; n != 2 {
		t.Errorf("5:01 apart: %d, want 2", n)
	}
	var call []event
	for s := range 40 {
		call = append(call, on("phone", time.Duration(s)*30*time.Second))
	}
	if n := day(call...)["phone"]; n != 4 {
		t.Errorf("a 20 minute call with an alert every 30 s: %d, want 4", n)
	}
	if n := day(on("phone", 0), on("smoking", 0)); n["phone"] != 1 || n["smoking"] != 1 {
		t.Errorf("two types at once: %v", n)
	}
	if n := day(on("phone", -9*time.Hour), on("phone", 16*time.Hour)); len(n) != 0 {
		t.Errorf("the day before and after: %v", n)
	}
}

func TestDeduction(t *testing.T) {
	settings := []sop.EventSetting{{Key: "overspeed", Scored: true, Weight: 1}, {Key: "idle", Scored: true, Weight: 2.5}, {Key: "overtime", Weight: 9}}
	if got := deduction(settings, map[string]int{"overspeed": 3, "idle": 1, "overtime": 5}); got != 5.5 {
		t.Errorf("deduction %v, want 5.5", got)
	}
}

func TestBand(t *testing.T) {
	for score, want := range map[float64]string{100: "good", 85: "good", 84.5: "warning", 70: "warning", 69.5: "bad", 0: "bad"} {
		if got := band(score); got != want {
			t.Errorf("band(%v) = %s, want %s", score, got, want)
		}
	}
}

func TestTrend(t *testing.T) {
	days := func(scores ...float64) []Day {
		var out []Day
		for i, s := range scores {
			out = append(out, Day{Date: at(t, "2026-12-01 00:00:00").AddDate(0, 0, i).Format("2006-01-02"), Score: s, Driving: 2, Dashcam: 1})
		}
		return out
	}
	month := make([]float64, 30)
	for i := range month {
		month[i] = 100
		if i < 15 {
			month[i] = 90
		}
	}
	for name, c := range map[string]struct {
		scores []float64
		want   Trend
	}{
		"no incident":            {[]float64{100, 100, 100, 100, 100, 100, 100}, Trend{100, TrendDay{100, "2026-12-07", 7}, TrendDay{100, "2026-12-07", 7}, 0, 14, 7}},
		"one bad day":            {[]float64{100, 100, 100, 100, 100, 100, 93}, Trend{99, TrendDay{93, "2026-12-07", 1}, TrendDay{100, "2026-12-06", 6}, -1.8, 14, 7}},
		"a tie for the best day": {[]float64{90, 98, 80, 98, 70, 85.5, 90}, Trend{87.4, TrendDay{70, "2026-12-05", 1}, TrendDay{98, "2026-12-04", 2}, -3.5, 14, 7}},
		"30 days":                {month, Trend{95, TrendDay{90, "2026-12-15", 15}, TrendDay{100, "2026-12-30", 15}, 10, 60, 30}},
		"a single day":           {[]float64{92}, Trend{92, TrendDay{92, "2026-12-01", 1}, TrendDay{92, "2026-12-01", 1}, 0, 2, 1}},
	} {
		if got := trend(days(c.scores...)); *got != c.want {
			t.Errorf("%s: %+v, want %+v", name, *got, c.want)
		}
	}
	if trend(nil) != nil {
		t.Error("a trend without days")
	}
}
