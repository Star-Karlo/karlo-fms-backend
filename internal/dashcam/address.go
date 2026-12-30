package dashcam

import (
	"context"
	"log"
	"sync"
	"time"
)

const (
	addressTimeout = 2 * time.Second
	addressBudget  = 10 * time.Second
)

// AddressLookup names the place at a coordinate, nil when it is not known.
type AddressLookup func(ctx context.Context, lat, lon float64) (*string, error)

// batch returns the lookup for one tick, which holds 500 events at most. All of
// them together wait addressBudget at most, and the first one without an answer
// ends the asking until the next tick: an alert goes out without its address
// rather than late.
func (l AddressLookup) batch(ctx context.Context) (of func(lat, lon *float64) func() *string, done context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, addressBudget)
	return func(lat, lon *float64) func() *string {
		return sync.OnceValue(func() *string {
			if l == nil || lat == nil || lon == nil || ctx.Err() != nil {
				return nil
			}
			one, stop := context.WithTimeout(ctx, addressTimeout)
			defer stop()
			address, err := l(one, *lat, *lon)
			if err != nil {
				log.Printf("dashcam: address lookup stopped for this batch: %v", err)
				cancel()
				return nil
			}
			return address
		})
	}, cancel
}
