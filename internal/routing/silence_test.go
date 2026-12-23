package routing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestFillRoutesInnerSilencesAndCountsEdges(t *testing.T) {
	from := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	at := func(min int) time.Time { return from.Add(time.Duration(min) * time.Minute) }
	points := []TracePoint{
		{Lat: -6.10, Lon: 106.80, At: at(15)}, // 15 min off at the start: counted, not routed
		{Lat: -6.11, Lon: 106.80, At: at(16)},
		{Lat: -6.50, Lon: 107.10, At: at(86)}, // 70 min off: routed
		{Lat: -6.51, Lon: 107.10, At: at(96)}, // exactly 10 min: not a silence
	}
	to := at(100) // 4 min after the last point: not a silence

	var routed [][2]Point
	route := func(_ context.Context, a, b Point) (*Route, error) {
		routed = append(routed, [2]Point{a, b})
		return &Route{DistanceM: 52000}, nil
	}
	got := fill(context.Background(), route, MatchedTrace{DistanceM: 3000, RawDistanceM: 50000}, points, from, to)

	if len(routed) != 1 || routed[0][0].Lat != -6.11 || routed[0][1].Lat != -6.50 {
		t.Fatalf("want one route from the point before the 70 min silence to the one after, got %v", routed)
	}
	if got.SilenceDistanceM != 52000 || got.DistanceM != 55000 {
		t.Errorf("want 52000 m routed and 55000 m in all, got %.0f and %.0f", got.SilenceDistanceM, got.DistanceM)
	}
	if got.SilenceTotal != 85*time.Minute || got.SilenceLongest != 70*time.Minute {
		t.Errorf("want 85 min off in all, 70 min longest, got %v and %v", got.SilenceTotal, got.SilenceLongest)
	}
	if got.Partial {
		t.Error("a filled distance above the straight line is not partial")
	}
}

func TestFillWithoutPointsIsAllGPSOff(t *testing.T) {
	from := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	route := func(context.Context, Point, Point) (*Route, error) {
		t.Fatal("nothing to route between")
		return nil, nil
	}
	got := fill(context.Background(), route, MatchedTrace{}, nil, from, from.Add(2*time.Hour))
	if got.SilenceTotal != 2*time.Hour || got.SilenceLongest != 2*time.Hour || got.DistanceM != 0 || got.Partial {
		t.Errorf("want 2 h off, 0 m, not partial; got %+v", got)
	}
}

func TestMatchWithoutPointsHasEmptyLists(t *testing.T) {
	from := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	got, err := NewValhalla("http://unused.invalid").MatchFillingSilences(context.Background(), nil, from, from.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if got.Geometry == nil || got.PieceStarts == nil {
		t.Errorf("geometry %v and piece starts %v must be empty lists, not null", got.Geometry, got.PieceStarts)
	}
}

func TestFillUnroutableSilenceIsPartial(t *testing.T) {
	from := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	points := []TracePoint{
		{Lat: -6.10, Lon: 106.80, At: from},
		{Lat: -6.50, Lon: 107.10, At: from.Add(30 * time.Minute)},
	}
	route := func(context.Context, Point, Point) (*Route, error) { return nil, errors.New("no path") }
	got := fill(context.Background(), route, MatchedTrace{RawDistanceM: 55000}, points, from, from.Add(30*time.Minute))
	if !got.Partial || got.SilenceTotal != 30*time.Minute {
		t.Errorf("want partial with 30 min off, got %+v", got)
	}
}
