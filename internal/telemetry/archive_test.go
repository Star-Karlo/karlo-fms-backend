package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// archiveServer answers one point per window, once open is closed.
type archiveServer struct {
	*httptest.Server
	open  chan struct{}
	reads atomic.Int32
	fail  atomic.Bool
}

func newArchiveServer(t *testing.T) *archiveServer {
	s := &archiveServer{open: make(chan struct{})}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.reads.Add(1)
		select {
		case <-s.open:
		case <-r.Context().Done():
			return
		}
		if s.fail.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		from, _ := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
		_ = json.NewEncoder(w).Encode(map[string]any{"points": []Position{{Time: from}}})
	}))
	t.Cleanup(s.Close)
	return s
}

func TestSharedReadGoesOnWithoutItsCaller(t *testing.T) {
	s := newArchiveServer(t)
	c := NewClient(s.URL, "", 5*time.Second)
	from := time.Now().AddDate(0, 0, -20)
	ctx, leave := context.WithCancel(t.Context())
	left := make(chan error)
	go func() {
		_, err := c.HistoryShared(ctx, "1", from, from.Add(time.Hour), nil)
		left <- err
	}()
	for end := time.Now().Add(5 * time.Second); s.reads.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the read never started")
		}
	}
	leave()
	if err := <-left; !errors.Is(err, context.Canceled) {
		t.Errorf("the caller that left: %v", err)
	}
	close(s.open)
	pts, err := c.HistoryShared(t.Context(), "1", from, from.Add(time.Hour), nil)
	if err != nil || len(pts) != 1 || s.reads.Load() != 1 {
		t.Errorf("the next caller: %d points, %v, %d reads", len(pts), err, s.reads.Load())
	}
}

func TestSharedReadEnds(t *testing.T) {
	s := newArchiveServer(t)
	c := NewClient(s.URL, "", 5*time.Second)
	c.archive.read = 20 * time.Millisecond
	from := time.Now().AddDate(0, 0, -20)
	if _, err := c.HistoryShared(t.Context(), "1", from, from.Add(time.Hour), nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a read that takes too long: %v", err)
	}
}

func TestWhatIsKept(t *testing.T) {
	s := newArchiveServer(t)
	close(s.open)
	c := NewClient(s.URL, "", 5*time.Second)
	now := time.Now()
	reads := func(imei string, from, to time.Time) int32 {
		before := s.reads.Load()
		for range 2 {
			_, _ = c.HistoryShared(t.Context(), imei, from, to, nil)
		}
		return s.reads.Load() - before
	}
	old := now.AddDate(0, 0, -20)
	s.fail.Store(true)
	if n := reads("1", old, old.Add(time.Hour)); n != 2 {
		t.Errorf("a failed read: %d reads, want 2", n)
	}
	s.fail.Store(false)
	if n := reads("1", old, old.Add(time.Hour)); n != 1 {
		t.Errorf("after a failed read: %d reads, want 1", n)
	}
	if n := reads("2", old, old.Add(time.Hour)); n != 1 {
		t.Errorf("another tracker: %d reads, want 1", n)
	}
	if n := reads("1", now.AddDate(0, 0, -9), now.Add(-23*time.Hour)); n != 2 {
		t.Errorf("ended 23 hours ago: %d reads, want 2", n)
	}
	if n := reads("1", now.AddDate(0, 0, -9), now.Add(-25*time.Hour)); n != 1 {
		t.Errorf("ended 25 hours ago: %d reads, want 1", n)
	}
}

func TestKeptADayAfterTheLastUse(t *testing.T) {
	k := keptPoints{max: 10, maxEach: 5}
	read := time.Now()
	k.put("opened again", make([]byte, 4), read)
	k.put("not opened", make([]byte, 4), read)
	if k.get("opened again", read.Add(23*time.Hour)) == nil {
		t.Error("gone after 23 hours")
	}
	if k.get("not opened", read.Add(24*time.Hour)) != nil {
		t.Error("not opened for 24 hours and still there")
	}
	if k.get("opened again", read.Add(40*time.Hour)) == nil {
		t.Error("opened at 23 hours and gone at 40")
	}
	if k.size != 4 || k.order.Len() != 1 || len(k.byKey) != 1 {
		t.Errorf("%d bytes, %d answers, %d keys", k.size, k.order.Len(), len(k.byKey))
	}
}

func TestKeptPointsStayUnderTheCap(t *testing.T) {
	k := keptPoints{max: 10, maxEach: 5}
	now := time.Now()
	k.put("a", make([]byte, 4), now)
	k.put("b", make([]byte, 4), now)
	k.get("a", now)
	k.put("c", make([]byte, 4), now)
	k.put("too large", make([]byte, 6), now)
	for key, want := range map[string]bool{"a": true, "b": false, "c": true, "too large": false} {
		if got := k.get(key, now) != nil; got != want {
			t.Errorf("%s kept: %v, want %v", key, got, want)
		}
	}
	if k.size != 8 || k.order.Len() != 2 || len(k.byKey) != 2 {
		t.Errorf("%d bytes, %d answers, %d keys", k.size, k.order.Len(), len(k.byKey))
	}
}

func TestPackedPoints(t *testing.T) {
	for _, c := range []struct{ period, step time.Duration }{
		{84 * time.Hour, 90 * time.Second},
		{84 * time.Hour, 10 * time.Second},
		{7 * 24 * time.Hour, 10 * time.Second},
	} {
		points := truckPoints(c.period+12*time.Hour, c.step)
		packed, err := packPoints(points)
		if err != nil {
			t.Fatal(err)
		}
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		start := time.Now()
		back, err := unpackPoints(packed)
		took := time.Since(start)
		runtime.GC()
		runtime.ReadMemStats(&after)
		if err != nil || !reflect.DeepEqual(back, points) {
			t.Errorf("%v, every %v: the points changed, %v", c.period, c.step, err)
		}
		t.Logf("%v, every %v: %d points, %d KB packed, %d KB unpacked in %v", c.period, c.step, len(points), len(packed)>>10, (after.HeapAlloc-before.HeapAlloc)>>10, took)
		if len(packed) > keptEachBytes {
			t.Errorf("%v, every %v: %d bytes is too large to keep", c.period, c.step, len(packed))
		}
		runtime.KeepAlive(back)
	}
}

// truckPoints is a truck that drives half of the time, with the noise of real readings.
func truckPoints(period, step time.Duration) []Position {
	r := rand.New(rand.NewPCG(1, 2))
	at, lat, lon := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), -7.0, 110.0
	var out []Position
	for i := range int(period / step) {
		at = at.Add(step)
		on := i/200%2 == 0
		speed, bearing := 0.0, float64(r.IntN(360))
		if on {
			speed = float64(30 + r.IntN(50))
			lat += r.Float64() / 1000
			lon += speed * step.Hours() / 110
		}
		la, lo := lat, lon
		out = append(out, Position{Time: at, Lat: &la, Lon: &lo, Speed: &speed, Bearing: &bearing, Ignition: &on,
			Kecamatan: fmt.Sprintf("Kecamatan %d", i/50), Kota: "Kabupaten Semarang", Provinsi: "Jawa Tengah", Jalan: fmt.Sprintf("Jalan Raya %d", i/20),
			Metadata: json.RawMessage(fmt.Sprintf(`{"Fuel Level (CAN)":%d,"Battery Voltage":%.3f,"GSM Signal":%d,"Satellites":%d,"Total Odometer":%d,"Engine RPM":%d,"Movement":%d}`,
				40+r.IntN(5), 24+r.Float64(), r.IntN(6), 8+r.IntN(10), 120000000+i*200, r.IntN(2000), r.IntN(2)))})
	}
	return out
}
