// Package drivingscore scores the driver of a truck over the company's current
// score period: 100 minus the weight of every SOP event counted against them.
//
// It is not internal/scorecard, the console's monthly score, which is built from
// daily telemetry totals and knows neither camera events nor the company's
// weights.
package drivingscore

import (
	"math"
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
	id  int64
	key string
	at  time.Time
}

// period returns the bounds of the score period now falls in, in WIB.
func period(name string, now time.Time) (from, to time.Time) {
	from = httpx.Midnight(now)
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

// counted returns the events in [from, to) that cost points, repeats aside.
// events must be oldest first.
func counted(events []event, from, to time.Time) []event {
	var out []event
	last := map[string]time.Time{}
	for _, e := range events {
		if e.at.Before(from) || !e.at.Before(to) {
			continue
		}
		if prev, ok := last[e.key]; ok && e.at.Sub(prev) <= repeatWindow {
			continue
		}
		last[e.key] = e.at
		out = append(out, e)
	}
	return out
}

func count(events []event, from, to time.Time) map[string]int {
	n := map[string]int{}
	for _, e := range counted(events, from, to) {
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

func groups(events []Event) []Group {
	out := []Group{{Key: "driving"}, {Key: "dashcam"}}
	for _, e := range events {
		for i := range out {
			if out[i].Key == e.Group {
				out[i].Count += e.Count
				out[i].Points += e.Points
			}
		}
	}
	return out
}

func trend(daily []Day) *Trend {
	if len(daily) == 0 {
		return nil
	}
	t := &Trend{Lowest: TrendDay{Score: daily[0].Score}, Highest: TrendDay{Score: daily[0].Score}}
	half := len(daily) / 2
	var first, second float64
	for i, d := range daily {
		if i < half {
			first += d.Score
		} else {
			second += d.Score
		}
		if d.Score < t.Lowest.Score {
			t.Lowest = TrendDay{Score: d.Score}
		}
		if d.Score > t.Highest.Score {
			t.Highest = TrendDay{Score: d.Score}
		}
		for _, same := range []*TrendDay{&t.Lowest, &t.Highest} {
			if same.Score == d.Score {
				same.Date, same.Days = d.Date, same.Days+1
			}
		}
		t.Driving += d.Driving
		t.Dashcam += d.Dashcam
	}
	t.Average = oneDecimal((first + second) / float64(len(daily)))
	if half > 0 {
		t.Change = oneDecimal(second/float64(len(daily)-half) - first/float64(half))
	}
	return t
}

func oneDecimal(v float64) float64 { return math.Round(v*10) / 10 }

func band(score float64) string {
	switch {
	case score >= 85:
		return "good"
	case score >= 70:
		return "warning"
	}
	return "bad"
}
