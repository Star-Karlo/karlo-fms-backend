package routing

import (
	"context"
	"time"
)

// FilledTrace is a matched trace whose DistanceM also holds the road routed
// across each GPS silence (over valhallaTraceGapBreak with no point) that has
// a GPS point on both sides. A silence at the window's edge is GPS off with no
// road added.
type FilledTrace struct {
	MatchedTrace
	SilenceDistanceM float64
	SilenceTotal     time.Duration
	SilenceLongest   time.Duration
}

// Silence is a time with no GPS point for longer than valhallaTraceGapBreak.
// Before is nil at the start of the period, After at its end.
type Silence struct {
	From, To      time.Time
	Before, After *TracePoint
}

func Silences(points []TracePoint, from, to time.Time) []Silence {
	var out []Silence
	prevAt := from
	var prev *TracePoint
	for i := range points {
		p := &points[i]
		if p.At.Sub(prevAt) > valhallaTraceGapBreak {
			out = append(out, Silence{From: prevAt, To: p.At, Before: prev, After: p})
		}
		prevAt, prev = p.At, p
	}
	if to.Sub(prevAt) > valhallaTraceGapBreak {
		out = append(out, Silence{From: prevAt, To: to, Before: prev})
	}
	return out
}

// GPSOff is the total and the longest GPS silence of [from, to], its two edges
// included.
func GPSOff(points []TracePoint, from, to time.Time) (total, longest time.Duration) {
	for _, s := range Silences(points, from, to) {
		d := s.To.Sub(s.From)
		total += d
		longest = max(longest, d)
	}
	return total, longest
}

type routeFunc func(ctx context.Context, from, to Point) (*Route, error)

func fill(ctx context.Context, route routeFunc, m MatchedTrace, points []TracePoint, from, to time.Time) *FilledTrace {
	out := &FilledTrace{MatchedTrace: m}
	out.SilenceTotal, out.SilenceLongest = GPSOff(points, from, to)
	unrouted := false
	for _, s := range Silences(points, from, to) {
		if s.Before == nil || s.After == nil {
			continue
		}
		r, err := route(ctx, Point{Lat: s.Before.Lat, Lon: s.Before.Lon}, Point{Lat: s.After.Lat, Lon: s.After.Lon})
		if err != nil {
			unrouted = true
			continue
		}
		out.SilenceDistanceM += r.DistanceM
	}
	out.DistanceM += out.SilenceDistanceM
	// RawDistanceM also runs straight across the silences, so Partial is judged again.
	out.Partial = unrouted || (out.RawDistanceM > 0 && out.DistanceM < out.RawDistanceM*valhallaPartialMatchRatio)
	return out
}

// MatchFillingSilences is Match plus FilledTrace's routes for the points of
// [from, to]. Points that Match cannot use (fewer than two, or all apart by
// silences) are not an error: the window is GPS off.
func (v *Valhalla) MatchFillingSilences(ctx context.Context, points []TracePoint, from, to time.Time) (*FilledTrace, error) {
	m := MatchedTrace{PointsIn: len(points), Provider: v.Name(), RawDistanceM: rawTraceDistanceM(points),
		Geometry: [][2]float64{}, PieceStarts: []int{}}
	if len(chunkTrace(points)) > 0 {
		matched, err := v.Match(ctx, points)
		if err != nil {
			return nil, err
		}
		m = *matched
	}
	return fill(ctx, v.Route, m, points, from, to), nil
}
