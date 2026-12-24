// Package drivingscore scores the driver of a truck over the company's current
// score period: 100 minus the weight of every SOP event counted against them.
//
// It is not internal/scorecard, the console's monthly score, which is built from
// daily telemetry totals and knows neither camera events nor the company's
// weights.
package drivingscore

import (
	"time"

	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/sop"
)

// repeatWindow is how long further alerts of one event type are taken as the
// same event, measured from the last one counted: a camera raises an alert every
// few seconds while a driver holds a phone.
const repeatWindow = 5 * time.Minute

// event is an alert that applies to its own truck, by SOP event type.
type event struct {
	key string
	at  time.Time
}

// period returns the bounds of the score period now falls in, in WIB.
func period(name string, now time.Time) (from, to time.Time) {
	from = midnight(now)
	switch name {
	case "weekly":
		from = from.AddDate(0, 0, -(int(from.Weekday())+6)%7)
		return from, from.AddDate(0, 0, 7)
	case "monthly":
		from = from.AddDate(0, 0, 1-from.Day())
		return from, from.AddDate(0, 1, 0)
	}
	return from, from.AddDate(0, 0, 1)
}

func midnight(t time.Time) time.Time {
	y, m, d := t.In(httpx.WIB).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, httpx.WIB)
}

// count returns how many events of each type fall in [from, to), repeats aside.
// events must be oldest first.
func count(events []event, from, to time.Time) map[string]int {
	n, last := map[string]int{}, map[string]time.Time{}
	for _, e := range events {
		if e.at.Before(from) || !e.at.Before(to) {
			continue
		}
		if prev, ok := last[e.key]; ok && e.at.Sub(prev) <= repeatWindow {
			continue
		}
		last[e.key] = e.at
		n[e.key]++
	}
	return n
}

// points is what one event type costs.
func points(s sop.EventSetting, n int) float64 {
	if !s.Scored {
		return 0
	}
	return float64(n) * s.Weight
}

func deduction(settings []sop.EventSetting, counts map[string]int) float64 {
	var sum float64
	for _, s := range settings {
		sum += points(s, counts[s.Key])
	}
	return sum
}

func band(score float64) string {
	switch {
	case score >= 85:
		return "good"
	case score >= 70:
		return "warning"
	}
	return "bad"
}
