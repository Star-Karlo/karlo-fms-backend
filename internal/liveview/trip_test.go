package liveview

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/telemetry"
)

func TestTripReadsWaitForASlot(t *testing.T) {
	var reads, now, most atomic.Int32
	release := make(chan struct{})
	tel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		n := now.Add(1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		<-release
		now.Add(-1)
		_, _ = w.Write([]byte(`{"points":[]}`))
	}))
	defer tel.Close()
	h := NewHandler(NewService(nil, telemetry.NewClient(tel.URL, "", 5*time.Second))).WithBulk(4, 7)
	read := func(ctx context.Context) error {
		_, err := h.readTrip(ctx, "IMEI", tripStart, tripStart.Add(time.Hour))
		return err
	}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := read(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	for reads.Load() < 4 {
		time.Sleep(time.Millisecond)
	}
	gone, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := read(gone); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errTelemetry) || reads.Load() != 4 {
		t.Errorf("a waiting read whose caller left: %v, %d reads", err, reads.Load())
	}
	for range 4 {
		wg.Go(func() {
			if err := read(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	close(release)
	wg.Wait()
	if most.Load() != 4 || reads.Load() != 8 {
		t.Errorf("%d reads at once and %d in all, want 4 and 8", most.Load(), reads.Load())
	}
}
