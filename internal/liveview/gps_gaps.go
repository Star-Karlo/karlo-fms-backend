package liveview

import (
	"slices"
	"time"

	"github.com/karlo/fms-backend/internal/routing"
)

// GPSGap is a time of a period without a GPS point.
type GPSGap struct {
	Start time.Time `json:"start_time"`
	End   time.Time `json:"end_time"`
	// Before and After are the last place seen before the gap and the first one
	// after it. Left out at the start and the end of the period.
	Before *GapPlace `json:"before,omitempty" validate:"optional"`
	After  *GapPlace `json:"after,omitempty" validate:"optional"`
	// MaybeParked is true for a gap at the start or end of the period when the
	// engine was off, or not known, at the GPS point next to it and no point
	// outside the period says where the truck was.
	MaybeParked bool `json:"maybe_parked,omitempty" validate:"optional"`
}

type GapPlace struct {
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
	Address string  `json:"address,omitempty" validate:"optional"`
}

// gpsGaps leaves out a silence with the truck at one place on both sides: a
// parked truck can miss a few reports, and the stop there covers the time.
func gpsGaps(pts []TripPoint, from, to, now time.Time) []GPSGap {
	if to.After(now) {
		to = now
	}
	pts = slices.DeleteFunc(slices.Clone(pts), func(p TripPoint) bool { return p.Lat == nil || p.Lon == nil })
	out := []GPSGap{}
	for _, s := range routing.Silences(tracePoints(pts), from, to) {
		if s.Before != nil && s.After != nil && metres(s.Before.Lat, s.Before.Lon, s.After.Lat, s.After.Lon) <= stopRadiusM {
			continue
		}
		g := GPSGap{Start: s.From, End: s.To}
		edge := TripPoint{}
		if s.After != nil {
			edge = pointAt(pts, s.To)
			g.After = &GapPlace{Lat: s.After.Lat, Lon: s.After.Lon, Address: edge.Address}
		}
		if s.Before != nil {
			edge = pointAt(pts, s.From)
			g.Before = &GapPlace{Lat: s.Before.Lat, Lon: s.Before.Lon, Address: edge.Address}
		}
		g.MaybeParked = (s.Before == nil || s.After == nil) && (edge.Ignition == nil || !*edge.Ignition)
		out = append(out, g)
	}
	return out
}

func pointAt(pts []TripPoint, at time.Time) TripPoint {
	i, _ := slices.BinarySearchFunc(pts, at, func(p TripPoint, at time.Time) int { return p.Time.Compare(at) })
	return pts[i]
}

func metres(lat1, lon1, lat2, lon2 float64) float64 { return haversine(lat1, lon1, lat2, lon2) * 1000 }

// onlyParked says whether the nearest point outside the period is at the place
// next to the gap. When it is elsewhere, the gap is no parking.
func (g *GPSGap) onlyParked(outside []TripPoint, at *GapPlace) bool {
	for _, p := range outside {
		if p.Lat == nil || p.Lon == nil {
			continue
		}
		if metres(at.Lat, at.Lon, *p.Lat, *p.Lon) <= stopRadiusM {
			return true
		}
		g.MaybeParked = false
		return false
	}
	return false
}
