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

type silence struct {
	from, to      time.Time
	before, after *TracePoint
}

func silences(points []TracePoint, from, to time.Time) []silence {
	var out []silence
	prevAt := from
	var prev *TracePoint
	for i := range points {
		p := &points[i]
		if p.At.Sub(prevAt) > valhallaTraceGapBreak {
			out = append(out, silence{from: prevAt, to: p.At, before: prev, after: p})
		}
		prevAt, prev = p.At, p
	}
	if to.Sub(prevAt) > valhallaTraceGapBreak {
		out = append(out, silence{from: prevAt, to: to, before: prev})
	}
	return out
}

// GPSOff is the total and the longest GPS silence of [from, to], its two edges
// included.
func GPSOff(points []TracePoint, from, to time.Time) (total, longest time.Duration) {
	for _, s := range silences(points, from, to) {
		d := s.to.Sub(s.from)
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
	for _, s := range silences(points, from, to) {
		if s.before == nil || s.after == nil {
			continue
		}
		r, err := route(ctx, Point{Lat: s.before.Lat, Lon: s.before.Lon}, Point{Lat: s.after.Lat, Lon: s.after.Lon})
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
