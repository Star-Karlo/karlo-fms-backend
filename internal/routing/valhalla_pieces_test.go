package routing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

func encodePolyline6(points [][2]float64) string {
	var out []byte
	put := func(v int) {
		u := v << 1
		if v < 0 {
			u = ^u
		}
		for ; u >= 0x20; u >>= 5 {
			out = append(out, byte(0x20|u&0x1f)+63)
		}
		out = append(out, byte(u)+63)
	}
	var lat, lon int
	for _, p := range points {
		nLat, nLon := int(p[1]*1e6-0.5), int(p[0]*1e6+0.5)
		put(nLat - lat)
		put(nLon - lon)
		lat, lon = nLat, nLon
	}
	return string(out)
}

// The engine answers each request with its own points as the road; a request
// starting at splitAt comes back as two matches 22 km apart, too far to bridge.
func TestMatchMarksWhereEachPieceStarts(t *testing.T) {
	const splitAt = -6.90
	trip := func(points [][2]float64) string {
		return fmt.Sprintf(`{"legs":[{"shape":%q}],"summary":{"length":1}}`, encodePolyline6(points))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req valhallaTraceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		var pts [][2]float64
		for _, p := range req.Shape {
			pts = append(pts, [2]float64{p.Lon, p.Lat})
		}
		if pts[0][1] == splitAt {
			_, _ = fmt.Fprintf(w, `{"trip":%s,"alternates":[{"trip":%s}]}`, trip(pts[:2]), trip(pts[2:]))
			return
		}
		_, _ = fmt.Fprintf(w, `{"trip":%s}`, trip(pts))
	}))
	defer srv.Close()

	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	at := func(min int) time.Time { return start.Add(time.Duration(min) * time.Minute) }
	points := []TracePoint{
		{Lat: -6.10, Lon: 106.8, At: at(0)}, {Lat: -6.11, Lon: 106.8, At: at(1)}, {Lat: -6.12, Lon: 106.8, At: at(2)},
		{Lat: splitAt, Lon: 106.8, At: at(90)}, {Lat: -6.91, Lon: 106.8, At: at(91)},
		{Lat: -7.11, Lon: 106.8, At: at(100)}, {Lat: -7.12, Lon: 106.8, At: at(101)},
	}
	got, err := NewValhalla(srv.URL).Match(context.Background(), points)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Geometry) != 7 || !slices.Equal(got.PieceStarts, []int{0, 3, 5}) {
		t.Fatalf("%d points, pieces start at %v; want 7 and [0 3 5]: the start, after the silence, after the open hole", len(got.Geometry), got.PieceStarts)
	}
}
