package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestServiceToken(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	cases := []struct {
		name     string
		accepted []string
		header   string
		want     int
	}{
		{"accepted token", []string{"a", "b"}, "Bearer b", http.StatusOK},
		{"unknown token", []string{"a"}, "Bearer x", http.StatusUnauthorized},
		{"no header", []string{"a"}, "", http.StatusUnauthorized},
		{"nothing accepted", nil, "Bearer a", http.StatusUnauthorized},
		{"empty token against an empty entry", []string{""}, "Bearer ", http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if c.header != "" {
				req.Header.Set("Authorization", c.header)
			}
			rec := httptest.NewRecorder()
			ServiceToken(c.accepted)(ok).ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Errorf("got %d, want %d", rec.Code, c.want)
			}
		})
	}
}
