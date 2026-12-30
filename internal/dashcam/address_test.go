package dashcam

import (
	"context"
	"errors"
	"testing"
)

func TestAddressBatchStopsAfterNoAnswer(t *testing.T) {
	at, asked, down := -7.0, 0, false
	lookup := AddressLookup(func(context.Context, float64, float64) (*string, error) {
		asked++
		if down {
			return nil, errors.New("timeout")
		}
		a := "Genuk, Semarang"
		return &a, nil
	})
	of, done := lookup.batch(context.Background())
	defer done()
	first := of(&at, &at)
	if a := first(); a == nil || *a != "Genuk, Semarang" {
		t.Errorf("address %v", a)
	}
	first()
	if of(nil, &at)() != nil || asked != 1 {
		t.Errorf("asked %d times, want once per event and never without a place", asked)
	}
	down = true
	for range 499 {
		if a := of(&at, &at)(); a != nil {
			t.Fatalf("address %q from a service that is down", *a)
		}
	}
	if asked != 2 {
		t.Errorf("asked %d times, want the batch to stop at the first one without an answer", asked)
	}

	var none AddressLookup
	of, done = none.batch(context.Background())
	defer done()
	if of(&at, &at)() != nil {
		t.Error("an address without a lookup")
	}
}
