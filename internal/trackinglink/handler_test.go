package trackinglink

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func testRouter(t *testing.T) (http.Handler, *Service, *fakeStore) {
	t.Helper()
	s, f, _ := setup(t)
	h := &Handler{svc: s, tenantOf: func(context.Context) int64 { return 1 }}
	r := chi.NewRouter()
	h.Routes(r)
	h.PublicRoutes(r)
	h.UnlockRoutes(r)
	return r, s, f
}

func do(r http.Handler, method, target, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for _, c := range cookies {
		req.AddCookie(c)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func body(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return m
}

func TestHandlerCreateAndUpdate(t *testing.T) {
	r, _, _ := testRouter(t)
	w := do(r, http.MethodPost, "/v1/tracking-links", `{"name":"PT ABC","vehicle_ids":[10],"duration_hours":4}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	m := body(t, w)
	if m["access_code"] == nil || m["vehicles"].([]any)[0].(map[string]any)["license_plate"] != "B 1 AA" {
		t.Errorf("create body = %v", m)
	}

	w = do(r, http.MethodPost, "/v1/tracking-links", `{"name":"x"}`)
	if w.Code != http.StatusBadRequest || body(t, w)["error"] != "select at least one vehicle" {
		t.Errorf("no vehicles = %d %s", w.Code, w.Body)
	}
	w = do(r, http.MethodPut, "/v1/tracking-links/999", `{"name":"x"}`)
	if w.Code != http.StatusNotFound {
		t.Errorf("update of a missing link = %d, want 404", w.Code)
	}
	w = do(r, http.MethodPut, "/v1/tracking-links/1", `{"vehicle_ids":[]}`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("update with no vehicles = %d, want 400", w.Code)
	}
}

func TestHandlerUnlockAndPublic(t *testing.T) {
	r, s, f := testRouter(t)
	d := mustCreate(t, s, WriteRequest{})
	pub := "/public/track/" + d.Token

	w := do(r, http.MethodGet, pub, "")
	if w.Code != http.StatusUnauthorized || body(t, w)["code_required"] != true {
		t.Fatalf("public without session = %d %s", w.Code, w.Body)
	}

	w = do(r, http.MethodPost, pub+"/unlock", `{"code":"WRONG1"}`)
	if w.Code != http.StatusUnauthorized || body(t, w)["attempts_left"] != 2.0 {
		t.Fatalf("wrong code = %d %s", w.Code, w.Body)
	}
	if w.Header().Get("Set-Cookie") != "" {
		t.Error("a wrong code set a cookie")
	}

	w = do(r, http.MethodPost, pub+"/unlock", `{"code":"`+*d.AccessCode+`"}`)
	if w.Code != http.StatusOK || body(t, w)["expires_at"] == nil {
		t.Fatalf("right code = %d %s", w.Code, w.Body)
	}
	res := w.Result()
	cookies := res.Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies = %v", cookies)
	}
	c := cookies[0]
	if c.Name != cookieName(d.ID) || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || c.MaxAge <= 0 {
		t.Errorf("cookie attributes = %+v", c)
	}
	if strings.Contains(f.log[len(f.log)-1].a.UserAgent, *d.AccessCode) {
		t.Error("code reached the log")
	}

	w = do(r, http.MethodGet, pub, "", c)
	if w.Code != http.StatusOK || body(t, w)["session_expires_at"] == nil {
		t.Fatalf("public with session = %d %s", w.Code, w.Body)
	}

	other := mustCreate(t, s, WriteRequest{})
	forged := &http.Cookie{Name: cookieName(other.ID), Value: c.Value}
	if w = do(r, http.MethodGet, "/public/track/"+other.Token, "", c, forged); w.Code != http.StatusUnauthorized {
		t.Errorf("another link's session opened this one: %d", w.Code)
	}
}

func TestHandlerLockout(t *testing.T) {
	r, s, _ := testRouter(t)
	d := mustCreate(t, s, WriteRequest{})
	for i := 0; i < 2; i++ {
		do(r, http.MethodPost, "/public/track/"+d.Token+"/unlock", `{"code":"WRONG1"}`)
	}
	w := do(r, http.MethodPost, "/public/track/"+d.Token+"/unlock", `{"code":"WRONG1"}`)
	m := body(t, w)
	if w.Code != http.StatusTooManyRequests || m["retry_after"] != 900.0 || m["attempts_left"] != 0.0 {
		t.Fatalf("3rd wrong = %d %v", w.Code, m)
	}
}

func TestHandlerUnlockRefusals(t *testing.T) {
	r, s, f := testRouter(t)
	d := mustCreate(t, s, WriteRequest{})
	cases := []struct {
		name, target, body string
		want               int
	}{
		{"unknown token", "/public/track/nope/unlock", `{"code":"X"}`, http.StatusNotFound},
		{"body over 1 KB", "/public/track/" + d.Token + "/unlock", `{"code":"` + strings.Repeat("A", 2000) + `"}`, http.StatusBadRequest},
		{"unknown field", "/public/track/" + d.Token + "/unlock", `{"pin":"X"}`, http.StatusBadRequest},
	}
	for _, c := range cases {
		if w := do(r, http.MethodPost, c.target, c.body); w.Code != c.want {
			t.Errorf("%s = %d, want %d", c.name, w.Code, c.want)
		}
	}
	if len(f.log) != 0 {
		t.Errorf("refused bodies were logged: %d entries", len(f.log))
	}

	l := f.links[d.ID]
	l.AccessCode = nil
	f.links[d.ID] = l
	if w := do(r, http.MethodPost, "/public/track/"+d.Token+"/unlock", `{"code":"X"}`); w.Code != http.StatusBadRequest {
		t.Errorf("link without a code = %d, want 400", w.Code)
	}
	if w := do(r, http.MethodGet, "/public/track/"+d.Token, ""); w.Code != http.StatusOK {
		t.Errorf("old link without a code = %d, want 200", w.Code)
	}
	l.Status = "inactive"
	f.links[d.ID] = l
	if w := do(r, http.MethodGet, "/public/track/"+d.Token, ""); w.Code != http.StatusGone {
		t.Errorf("inactive link = %d, want 410", w.Code)
	}
}
