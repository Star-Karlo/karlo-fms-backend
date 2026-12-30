package geocodeproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAddress(t *testing.T) {
	status, body := http.StatusOK, `{"found":true,"jalan":"Jl. Kaligawe","kecamatan":"Genuk","Kota":"Semarang","kabupaten":"","provinsi":"Jawa Tengah"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/reverse" || r.URL.Query().Get("lat") != "-6.950000" || r.URL.Query().Get("lon") != "110.460000" || r.Header.Get("Authorization") != "Bearer key" {
			t.Errorf("asked %s", r.URL)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	ask := func(h *Handler) *string {
		t.Helper()
		a, err := h.Address(context.Background(), -6.95, 110.46)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	h := NewHandler(srv.URL, "key")
	if a := ask(h); a == nil || *a != "Jl. Kaligawe, Genuk, Semarang, Jawa Tengah" {
		t.Errorf("address %v", a)
	}
	body = `{"found":false,"jalan":""}`
	if a := ask(h); a != nil {
		t.Errorf("a point at sea: %q", *a)
	}
	status = http.StatusBadRequest
	if a := ask(h); a != nil {
		t.Errorf("a refused coordinate: %q", *a)
	}
	for _, status = range []int{http.StatusUnauthorized, http.StatusInternalServerError} {
		if _, err := h.Address(context.Background(), -6.95, 110.46); err == nil {
			t.Errorf("no error for status %d", status)
		}
	}
	if a := ask(NewHandler("", "")); a != nil {
		t.Errorf("not configured: %q", *a)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	if _, err := h.Address(ctx, -6.95, 110.46); err == nil {
		t.Error("no error without an answer")
	}
}
