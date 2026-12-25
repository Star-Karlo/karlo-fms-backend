package liveview

import (
	"context"
	"log/slog"
	"slices"
	"time"
)

// stopEdgeLook is how far outside a period the real start or end of a cut stop
// is looked for.
const stopEdgeLook = 12 * time.Hour

// edgeSilence: with no GPS for longer than this at the edge of the period, the
// silence is what hides the start or end of the stop, not the period.
const edgeSilence = 10 * time.Minute

// markCutStops marks a stop that holds the first or the last GPS position of the
// period.
func markCutStops(stops []IdleStop, pts []TripPoint, from, to time.Time) {
	located := func(p TripPoint) bool { return p.Lat != nil && p.Lon != nil }
	first := slices.IndexFunc(pts, located)
	if first < 0 || len(stops) == 0 {
		return
	}
	last := len(pts) - 1
	for !located(pts[last]) {
		last--
	}
	s, e := &stops[0], &stops[len(stops)-1]
	s.CutStart = s.Start.Equal(pts[first].Time) && s.Start.Sub(from) <= edgeSilence
	e.CutEnd = e.End.Equal(pts[last].Time) && to.Sub(e.End) <= edgeSilence
}

// findStopEdges looks outside the period: it fills the real start and end of the
// cut stops, and drops a GPS gap at the edge where the truck only stood. A stop
// whose neighbour point outside the period is elsewhere was not cut after all.
func (s *Service) findStopEdges(ctx context.Context, tenantID, vehicleID int64, res *BehaviorResult, from, to, now time.Time, hotDays int) {
	hot := hotStart(now, hotDays)
	read := func(lo, hi time.Time) []TripPoint {
		if lo.Before(hot) || !hi.After(lo) {
			return nil
		}
		pts, err := s.historyFrom(ctx, tenantID, vehicleID, lo, hi, 0, SourceTracker, historyFields)
		if err != nil {
			slog.WarnContext(ctx, "stop edge not read", "error", err, "vehicle_id", vehicleID)
		}
		return pts
	}
	cutStart := len(res.Stops) > 0 && res.Stops[0].CutStart
	cutEnd := len(res.Stops) > 0 && res.Stops[len(res.Stops)-1].CutEnd
	gapStart := len(res.GPSGaps) > 0 && res.GPSGaps[0].Before == nil && res.GPSGaps[0].After != nil
	gapEnd := len(res.GPSGaps) > 0 && res.GPSGaps[len(res.GPSGaps)-1].After == nil && res.GPSGaps[len(res.GPSGaps)-1].Before != nil
	if cutStart || gapStart {
		before := read(from.Add(-stopEdgeLook), from.Add(-time.Second))
		slices.Reverse(before)
		if cutStart {
			res.Stops[0].CutStart, res.Stops[0].RealStart = stopEdge(before, &res.Stops[0])
		} else if g := &res.GPSGaps[0]; g.onlyParked(before, g.After) {
			res.GPSGaps = res.GPSGaps[1:]
		}
	}
	if cutEnd || gapEnd {
		until := to.Add(stopEdgeLook)
		if until.After(now) {
			until = now
		}
		after := read(to.Add(time.Second), until)
		if cutEnd {
			c := &res.Stops[len(res.Stops)-1]
			c.CutEnd, c.RealEnd = stopEdge(after, c)
		} else if last := len(res.GPSGaps) - 1; res.GPSGaps[last].onlyParked(after, res.GPSGaps[last].Before) {
			res.GPSGaps = res.GPSGaps[:last]
		}
	}
}

// stopEdge walks away from the period. cut is false when the nearest point is
// elsewhere; at is nil when the truck never left within the points.
func stopEdge(pts []TripPoint, c *IdleStop) (cut bool, at *time.Time) {
	for _, p := range pts {
		if p.Lat == nil || p.Lon == nil {
			continue
		}
		if haversine(*c.Lat, *c.Lon, *p.Lat, *p.Lon)*1000 > stopRadiusM {
			return at != nil, at
		}
		at = &p.Time
	}
	return true, nil
}
