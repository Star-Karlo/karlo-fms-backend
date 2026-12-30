package liveview

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestHistoryStatus(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer slow.Close()
	read := func(url string) error {
		c := &http.Client{Timeout: 30 * time.Millisecond}
		res, err := c.Get(url)
		if err == nil {
			_ = res.Body.Close()
		}
		return err
	}
	if got := historyStatus(read(slow.URL), http.StatusGatewayTimeout); got != http.StatusGatewayTimeout {
		t.Errorf("a read that ran out of time: %d, want 504", got)
	}
	if got := historyStatus(read("http://127.0.0.1:1"), http.StatusGatewayTimeout); got != http.StatusBadGateway {
		t.Errorf("a service that is down: %d, want 502", got)
	}
	if got := historyStatus(context.Canceled, http.StatusGatewayTimeout); got != http.StatusBadGateway {
		t.Errorf("another error: %d, want 502", got)
	}
}
