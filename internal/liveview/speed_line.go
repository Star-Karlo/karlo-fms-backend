package liveview

import "math"

// maxSpeedLine is how many points a SpeedLine has, before the two points of
// each overspeed stretch are added. It is what the map of the trip history
// asks for.
const maxSpeedLine = 2000

// SpeedLine is the path through the GPS points, for a line coloured by speed.
// Coordinates, Times and Speeds have one entry for each point. Above 2,000
// points it is thinned: about 2,000 that keep the shape, and the start and the
// end of every stretch above the speed limit of the company's SOP.
type SpeedLine struct {
	// Coordinates are [lon, lat].
	Coordinates [][2]float64 `json:"coordinates"`
	// Times are Unix seconds.
	Times []int64 `json:"times"`
	// Speeds are km/h, null when the point has no speed.
	Speeds []*float64 `json:"speeds"`
	// Addresses has an entry only where the address changes.
	Addresses []SpeedLineAddress `json:"addresses"`
	// TotalPoints is the number of GPS points before thinning.
	TotalPoints int `json:"total_points"`
}

type SpeedLineAddress struct {
	// From is the index of the first point with this address. It holds until
	// the next entry.
	From    int    `json:"from"`
	Address string `json:"address"`
}

func speedLine(all []TripPoint, limit float64) SpeedLine {
	placed := make([]TripPoint, 0, len(all))
	for _, p := range all {
		if p.Lat != nil && p.Lon != nil {
			placed = append(placed, p)
		}
	}
	pts := thinForSpeed(placed, limit, maxSpeedLine)
	out := SpeedLine{Coordinates: make([][2]float64, len(pts)), Times: make([]int64, len(pts)),
		Speeds: make([]*float64, len(pts)), Addresses: []SpeedLineAddress{}, TotalPoints: len(placed)}
	for i, p := range pts {
		out.Coordinates[i], out.Times[i], out.Speeds[i] = [2]float64{*p.Lon, *p.Lat}, p.Time.Unix(), p.Speed
		if i == 0 || p.Address != pts[i-1].Address {
			out.Addresses = append(out.Addresses, SpeedLineAddress{From: i, Address: p.Address})
		}
	}
	return out
}

// thinForSpeed keeps about n points, chosen for the shape of the path (largest
// triangle in each of n buckets), and the first point of and after every
// stretch above limit. Every point must have a position.
func thinForSpeed(pts []TripPoint, limit float64, n int) []TripPoint {
	if len(pts) <= n {
		return pts
	}
	keep := make([]bool, len(pts))
	last := len(pts) - 1
	keep[0], keep[last] = true, true
	bucket := float64(last-1) / float64(n-2)
	edge := func(i int) int { return min(int(float64(i)*bucket)+1, last) }
	prev := pts[0]
	for b := range n - 2 {
		var lat, lon float64
		next := pts[edge(b+1):max(edge(b+2), edge(b+1)+1)]
		for _, p := range next {
			lat += *p.Lat / float64(len(next))
			lon += *p.Lon / float64(len(next))
		}
		best, most := edge(b), -1.0
		for i := edge(b); i < edge(b+1); i++ {
			area := math.Abs((*prev.Lon-lon)*(*pts[i].Lat-*prev.Lat) - (*prev.Lon-*pts[i].Lon)*(lat-*prev.Lat))
			if area > most {
				best, most = i, area
			}
		}
		keep[best], prev = true, pts[best]
	}
	over := func(p TripPoint) bool { return limit > 0 && p.Speed != nil && *p.Speed > limit }
	out := make([]TripPoint, 0, n)
	for i, p := range pts {
		if keep[i] || over(p) != over(pts[i-1]) {
			out = append(out, p)
		}
	}
	return out
}
