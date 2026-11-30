package trackinglink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/karlo/fms-backend/internal/liveview"
)

// fakeStore is an in-memory linkStore for one tenant. Its block state follows
// AccessBlockState: the latest block, and the wrong tries in the last 15
// minutes since the IP's last open or block.
type fakeStore struct {
	now      func() time.Time
	tenant   int64
	links    map[int64]Link
	vehicles map[int64]string
	sessions []fakeSession
	log      []fakeEntry
	nextID   int64
}

type fakeSession struct {
	linkID int64
	hash   []byte
	exp    time.Time
}

type fakeEntry struct {
	linkID int64
	a      attempt
	at     time.Time
}

func newFake(now func() time.Time) *fakeStore {
	return &fakeStore{
		now: now, tenant: 1, links: map[int64]Link{},
		vehicles: map[int64]string{10: "B 1 AA", 11: "B 2 BB", 12: "B 3 CC"},
	}
}

func (f *fakeStore) List(_ context.Context, _ int64, _ *string, _, _ int) ([]Link, int64, error) {
	var out []Link
	for _, l := range f.links {
		out = append(out, l)
	}
	return out, int64(len(out)), nil
}

func (f *fakeStore) Get(_ context.Context, tid, id int64) (Link, error) {
	l, ok := f.links[id]
	if !ok || l.TenantID != tid {
		return Link{}, errNotFound
	}
	return l, nil
}

func (f *fakeStore) Create(_ context.Context, tid int64, token, code string, w linkWrite) (Link, error) {
	f.nextID++
	l := Link{
		ID: f.nextID, TenantID: tid, Token: token, Name: *w.Name, Status: "active",
		ExpiresAt: *w.ExpiresAt, VehicleIDs: w.VehicleIDs, AccessCode: &code, CreatedAt: f.now(),
		ShowFields: json.RawMessage("{}"),
	}
	if w.Note != nil && *w.Note != "" {
		l.Note = w.Note
	}
	f.links[l.ID] = l
	return l, nil
}

func (f *fakeStore) Update(_ context.Context, tid, id int64, w linkWrite) (Link, error) {
	l, ok := f.links[id]
	if !ok || l.TenantID != tid {
		return Link{}, errNotFound
	}
	if w.Name != nil {
		l.Name = *w.Name
	}
	if w.Note != nil {
		l.Note = w.Note
		if *w.Note == "" {
			l.Note = nil
		}
	}
	if w.Status != nil {
		l.Status = *w.Status
	}
	if w.ExpiresAt != nil {
		l.ExpiresAt = *w.ExpiresAt
	}
	if w.VehicleIDs != nil {
		l.VehicleIDs = w.VehicleIDs
	}
	f.links[id] = l
	return l, nil
}

func (f *fakeStore) Delete(_ context.Context, _, id int64) error {
	delete(f.links, id)
	return nil
}

func (f *fakeStore) Plates(_ context.Context, _ int64, ids []int64) (map[int64]string, error) {
	out := map[int64]string{}
	for _, id := range ids {
		if p, ok := f.vehicles[id]; ok {
			out[id] = p
		}
	}
	return out, nil
}

func (f *fakeStore) ByToken(_ context.Context, token string) (Link, error) {
	for _, l := range f.links {
		if l.Token == token {
			return l, nil
		}
	}
	return Link{}, errNotFound
}

func (f *fakeStore) Session(_ context.Context, _, linkID int64, hash []byte) (time.Time, error) {
	for _, s := range f.sessions {
		if s.linkID == linkID && bytes.Equal(s.hash, hash) && s.exp.After(f.now()) {
			return s.exp, nil
		}
	}
	return time.Time{}, errNotFound
}

func (f *fakeStore) WithLinkLock(_ context.Context, _, linkID int64, fn func(unlockTx) error) error {
	return fn(&fakeTx{f: f, linkID: linkID})
}

func (f *fakeStore) AccessLog(_ context.Context, _, linkID int64) (AccessLog, error) {
	return AccessLog{}, nil
}

type fakeTx struct {
	f      *fakeStore
	linkID int64
}

func (t *fakeTx) BlockState(_ context.Context, ip string) (*time.Time, int64, error) {
	var until *time.Time
	var reset time.Time
	for _, e := range t.f.log {
		if e.linkID != t.linkID || e.a.IP != ip {
			continue
		}
		if e.a.BlockedUntil != nil && (until == nil || e.a.BlockedUntil.After(*until)) {
			until = e.a.BlockedUntil
		}
		if e.a.Result == resultOpened || e.a.BlockedUntil != nil {
			reset = e.at
		}
	}
	var wrong int64
	for _, e := range t.f.log {
		if e.linkID == t.linkID && e.a.IP == ip && e.a.Result == resultWrong &&
			e.at.After(t.f.now().Add(-blockFor)) && e.at.After(reset) {
			wrong++
		}
	}
	return until, wrong, nil
}

func (t *fakeTx) AddAccess(_ context.Context, a attempt) error {
	t.f.log = append(t.f.log, fakeEntry{linkID: t.linkID, a: a, at: t.f.now()})
	return nil
}

func (t *fakeTx) CreateSession(_ context.Context, hash []byte, exp time.Time) error {
	t.f.sessions = append(t.f.sessions, fakeSession{linkID: t.linkID, hash: hash, exp: exp})
	return nil
}

type fakeLive struct{}

func (fakeLive) One(_ context.Context, _, vid int64) (*liveview.VehicleLive, error) {
	lat, lon, speed := -6.2, 106.8, 42.0
	driver := "Budi"
	return &liveview.VehicleLive{
		LicensePlate: "B 1 AA", Online: true, DriveState: "moving",
		Driver:   liveview.Driver{Name: &driver},
		Position: &liveview.Position{Lat: &lat, Lon: &lon, Speed: &speed, Time: time.Now(), Jalan: "Jl. Sudirman", Kota: "Jakarta Pusat"},
	}, nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock               { return &clock{t: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)} }
func setup(t *testing.T) (*Service, *fakeStore, *clock) {
	t.Helper()
	c := newClock()
	f := newFake(c.now)
	s := newService(f, fakeLive{})
	s.now = c.now
	return s, f, c
}

func ptr[T any](v T) *T { return &v }

func mustCreate(t *testing.T, s *Service, req WriteRequest) DTO {
	t.Helper()
	if req.Name == "" {
		req.Name = "PT ABC"
	}
	if req.VehicleIDs == nil {
		req.VehicleIDs = []int64{10, 11}
	}
	d, err := s.Create(context.Background(), 1, req)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return d
}

func isValidation(err error) bool {
	var ve *validationError
	return errors.As(err, &ve)
}

func TestAccessCodeAlphabetAndLength(t *testing.T) {
	for i := 0; i < 2000; i++ {
		c := newAccessCode()
		if len(c) != codeLength {
			t.Fatalf("code %q has length %d", c, len(c))
		}
		for _, r := range c {
			if !strings.ContainsRune(codeAlphabet, r) {
				t.Fatalf("code %q has %q outside the alphabet", c, r)
			}
		}
	}
	if strings.ContainsAny(codeAlphabet, "0O1IL") {
		t.Fatal("alphabet must leave out 0, O, 1, I and L")
	}
}

func TestCreate(t *testing.T) {
	s, _, c := setup(t)
	d := mustCreate(t, s, WriteRequest{DurationHours: 5})
	if d.AccessCode == nil || len(*d.AccessCode) != codeLength {
		t.Fatalf("access code = %v", d.AccessCode)
	}
	if want := c.t.Add(5 * time.Hour); !d.ExpiresAt.Equal(want) {
		t.Errorf("expires = %v, want %v", d.ExpiresAt, want)
	}
	if len(d.Vehicles) != 2 || *d.Vehicles[0].LicensePlate != "B 1 AA" {
		t.Errorf("vehicles = %+v", d.Vehicles)
	}
	d = mustCreate(t, s, WriteRequest{DurationDays: 2})
	if want := c.t.Add(48 * time.Hour); !d.ExpiresAt.Equal(want) {
		t.Errorf("days: expires = %v, want %v", d.ExpiresAt, want)
	}
}

func TestCreateValidation(t *testing.T) {
	s, _, _ := setup(t)
	many := make([]int64, 51)
	for i := range many {
		many[i] = int64(i + 10)
	}
	cases := map[string]WriteRequest{
		"no name":          {VehicleIDs: []int64{10}},
		"no vehicles":      {Name: "x"},
		"empty vehicles":   {Name: "x", VehicleIDs: []int64{}},
		"unknown vehicles": {Name: "x", VehicleIDs: []int64{999}},
		"51 vehicles":      {Name: "x", VehicleIDs: many},
		"long note":        {Name: "x", VehicleIDs: []int64{10}, Note: ptr(strings.Repeat("é", 501))},
		"negative days":    {Name: "x", VehicleIDs: []int64{10}, DurationDays: -1},
		"bad status":       {Name: "x", VehicleIDs: []int64{10}, Status: ptr("gone")},
	}
	for name, req := range cases {
		if _, err := s.Create(context.Background(), 1, req); !isValidation(err) {
			t.Errorf("%s: err = %v, want a validation error", name, err)
		}
	}
	ok := WriteRequest{Name: "x", VehicleIDs: many[:50], Note: ptr(strings.Repeat("é", 500))}
	if _, err := s.Create(context.Background(), 1, ok); err != nil {
		t.Errorf("50 vehicles and 500 characters: %v", err)
	}
	if _, err := s.Create(context.Background(), 1, WriteRequest{Name: "x", VehicleIDs: []int64{10, 999}}); err != nil {
		t.Errorf("one known vehicle among unknown ones: %v", err)
	}
}

func TestUpdateKeepsWhatIsNotSent(t *testing.T) {
	s, _, c := setup(t)
	d := mustCreate(t, s, WriteRequest{Note: ptr("hello")})
	exp, token, code := *d.ExpiresAt, d.Token, *d.AccessCode
	c.add(time.Hour)

	u, err := s.Update(context.Background(), 1, d.ID, WriteRequest{Name: "renamed"})
	if err != nil {
		t.Fatal(err)
	}
	if u.Name != "renamed" || !u.ExpiresAt.Equal(exp) || len(u.VehicleIDs) != 2 || u.Token != token || *u.AccessCode != code || *u.Note != "hello" {
		t.Fatalf("update changed more than the name: %+v", u)
	}

	u, _ = s.Update(context.Background(), 1, d.ID, WriteRequest{DurationHours: 3})
	if want := c.t.Add(3 * time.Hour); !u.ExpiresAt.Equal(want) {
		t.Errorf("hours: expires = %v, want %v", u.ExpiresAt, want)
	}
	u, _ = s.Update(context.Background(), 1, d.ID, WriteRequest{DurationDays: 1})
	if want := c.t.Add(24 * time.Hour); !u.ExpiresAt.Equal(want) {
		t.Errorf("days: expires = %v, want %v", u.ExpiresAt, want)
	}
	u, _ = s.Update(context.Background(), 1, d.ID, WriteRequest{Note: ptr("")})
	if u.Note != nil {
		t.Errorf("empty note did not clear: %q", *u.Note)
	}
}

func TestUpdateVehicles(t *testing.T) {
	s, _, _ := setup(t)
	d := mustCreate(t, s, WriteRequest{})
	if _, err := s.Update(context.Background(), 1, d.ID, WriteRequest{VehicleIDs: []int64{}}); !isValidation(err) {
		t.Errorf("empty list: err = %v, want refused", err)
	}
	if _, err := s.Update(context.Background(), 1, d.ID, WriteRequest{VehicleIDs: []int64{999}}); !isValidation(err) {
		t.Errorf("only unknown ids: err = %v, want refused", err)
	}
	u, err := s.Update(context.Background(), 1, d.ID, WriteRequest{VehicleIDs: []int64{12, 12}})
	if err != nil || len(u.VehicleIDs) != 1 || u.VehicleIDs[0] != 12 {
		t.Errorf("replace: %+v, %v", u.VehicleIDs, err)
	}
	if _, err := s.Update(context.Background(), 1, 999, WriteRequest{Name: "x"}); !errors.Is(err, errNotFound) {
		t.Errorf("missing link: err = %v, want errNotFound", err)
	}
}

func TestDeletedVehicleHasNullPlate(t *testing.T) {
	s, f, _ := setup(t)
	d := mustCreate(t, s, WriteRequest{})
	delete(f.vehicles, 11)
	g, _ := s.Get(context.Background(), 1, d.ID)
	if g.Vehicles[1].ID != 11 || g.Vehicles[1].LicensePlate != nil {
		t.Errorf("deleted vehicle = %+v", g.Vehicles[1])
	}
}

func unlock(s *Service, token, code string) (unlocked, error) {
	return s.Unlock(context.Background(), token, code, "203.0.113.7", "test-agent")
}

func TestWrongCodesThenLockout(t *testing.T) {
	s, f, c := setup(t)
	d := mustCreate(t, s, WriteRequest{})
	code := *d.AccessCode

	for _, left := range []int{2, 1} {
		_, err := unlock(s, d.Token, "WRONG1")
		var w *wrongCodeError
		if !errors.As(err, &w) || w.attemptsLeft != left {
			t.Fatalf("err = %v, want %d attempts left", err, left)
		}
	}
	_, err := unlock(s, d.Token, "WRONG1")
	var l *lockedError
	if !errors.As(err, &l) || l.retryAfter != 900 {
		t.Fatalf("3rd wrong: err = %v, want locked for 900s", err)
	}

	c.add(5 * time.Minute)
	_, err = unlock(s, d.Token, code)
	if !errors.As(err, &l) || l.retryAfter != 600 {
		t.Fatalf("right code while blocked: err = %v, want locked with 600s left", err)
	}
	if _, err := s.Unlock(context.Background(), d.Token, code, "198.51.100.1", ""); err != nil {
		t.Fatalf("another IP is not blocked: %v", err)
	}
	c.add(5 * time.Minute)
	_, err = unlock(s, d.Token, "WRONG1")
	if !errors.As(err, &l) || l.retryAfter != 300 {
		t.Fatalf("retry while blocked: err = %v, want locked with 300s left", err)
	}
	if r := lastResult(f); r != resultLocked {
		t.Fatalf("retry while blocked logged %q", r)
	}
	c.add(5*time.Minute + time.Second)
	if _, err := unlock(s, d.Token, code); err != nil {
		t.Fatalf("block did not end at 15 minutes (retries must not extend it): %v", err)
	}

	var results []string
	for _, e := range f.log {
		results = append(results, e.a.Result)
	}
	want := "wrong_code wrong_code locked locked opened locked opened"
	if got := strings.Join(results, " "); got != want {
		t.Errorf("log = %s, want %s", got, want)
	}
	blocks := 0
	for _, e := range f.log {
		if e.a.BlockedUntil != nil {
			blocks++
		}
	}
	if blocks != 1 {
		t.Errorf("%d entries set blocked_until, want only the try that started the block", blocks)
	}
}

func lastResult(f *fakeStore) string { return f.log[len(f.log)-1].a.Result }

func TestSuccessResetsTheCount(t *testing.T) {
	s, _, _ := setup(t)
	d := mustCreate(t, s, WriteRequest{})
	_, _ = unlock(s, d.Token, "WRONG1")
	_, _ = unlock(s, d.Token, "WRONG1")
	if _, err := unlock(s, d.Token, " "+strings.ToLower(*d.AccessCode)+" "); err != nil {
		t.Fatalf("trimmed, lower-case right code: %v", err)
	}
	_, err := unlock(s, d.Token, "WRONG1")
	var w *wrongCodeError
	if !errors.As(err, &w) || w.attemptsLeft != 2 {
		t.Fatalf("after success: err = %v, want 2 attempts left", err)
	}
}

func TestWrongTriesExpireAfter15Minutes(t *testing.T) {
	s, _, c := setup(t)
	d := mustCreate(t, s, WriteRequest{})
	_, _ = unlock(s, d.Token, "WRONG1")
	_, _ = unlock(s, d.Token, "WRONG1")
	c.add(16 * time.Minute)
	_, err := unlock(s, d.Token, "WRONG1")
	var w *wrongCodeError
	if !errors.As(err, &w) || w.attemptsLeft != 2 {
		t.Fatalf("err = %v, want 2 attempts left once older tries fell out of the window", err)
	}
}

func TestSessionLength(t *testing.T) {
	s, _, c := setup(t)
	d := mustCreate(t, s, WriteRequest{DurationDays: 3})
	u, err := unlock(s, d.Token, *d.AccessCode)
	if err != nil || !u.ExpiresAt.Equal(c.t.Add(8*time.Hour)) {
		t.Fatalf("session = %v, %v; want 8 hours", u.ExpiresAt, err)
	}
	short := mustCreate(t, s, WriteRequest{DurationHours: 2})
	u, _ = unlock(s, short.Token, *short.AccessCode)
	if !u.ExpiresAt.Equal(*short.ExpiresAt) {
		t.Errorf("session = %v, want the link expiry %v", u.ExpiresAt, short.ExpiresAt)
	}
}

func TestUnlockRefusals(t *testing.T) {
	s, f, c := setup(t)
	if _, err := unlock(s, "nope", "X"); !errors.Is(err, errNotFound) {
		t.Errorf("unknown token: %v", err)
	}
	d := mustCreate(t, s, WriteRequest{DurationHours: 1})
	old := f.links[d.ID]
	old.AccessCode = nil
	old.Token = "old"
	old.ID = 99
	f.links[99] = old
	if _, err := unlock(s, "old", "X"); !errors.Is(err, errNoCode) {
		t.Errorf("link without a code: %v", err)
	}
	c.add(2 * time.Hour)
	if _, err := unlock(s, d.Token, *d.AccessCode); !errors.Is(err, errGone) {
		t.Errorf("expired link: %v", err)
	}
}

func TestPublic(t *testing.T) {
	s, f, c := setup(t)
	d := mustCreate(t, s, WriteRequest{ShowFields: json.RawMessage(`{"driver":true,"location":true}`)})
	l := f.links[d.ID]
	l.ShowFields = json.RawMessage(`{"driver":true,"location":true}`)
	f.links[d.ID] = l

	none := func(int64) string { return "" }
	if _, err := s.Public(context.Background(), d.Token, none); !errors.Is(err, errCodeRequired) {
		t.Fatalf("no session: %v", err)
	}
	if _, err := s.Public(context.Background(), d.Token, func(int64) string { return "forged" }); !errors.Is(err, errCodeRequired) {
		t.Fatalf("unknown session: %v", err)
	}
	u, _ := unlock(s, d.Token, *d.AccessCode)
	cookie := func(id int64) string {
		if id == u.LinkID {
			return u.Token
		}
		return ""
	}
	resp, err := s.Public(context.Background(), d.Token, cookie)
	if err != nil {
		t.Fatal(err)
	}
	if resp.SessionExpiresAt == nil || !resp.SessionExpiresAt.Equal(u.ExpiresAt) {
		t.Errorf("session_expires_at = %v", resp.SessionExpiresAt)
	}
	v := resp.Vehicles[0]
	if v.Driver == nil || v.Address == nil || *v.Address != "Jl. Sudirman, Jakarta Pusat" {
		t.Errorf("shown fields missing: %+v", v)
	}
	if v.Speed != nil || v.LastSeen != nil || v.Machine != nil {
		t.Errorf("privacy filter leaked hidden fields: %+v", v)
	}

	other := mustCreate(t, s, WriteRequest{})
	if _, err := s.Public(context.Background(), other.Token, func(int64) string { return u.Token }); !errors.Is(err, errCodeRequired) {
		t.Errorf("one link's session opened another: %v", err)
	}

	c.add(8*time.Hour + time.Second)
	if _, err := s.Public(context.Background(), d.Token, cookie); !errors.Is(err, errCodeRequired) {
		t.Errorf("session after 8 hours: %v", err)
	}
}

func TestPublicOldLinkOpensWithoutCode(t *testing.T) {
	s, f, _ := setup(t)
	d := mustCreate(t, s, WriteRequest{})
	l := f.links[d.ID]
	l.AccessCode = nil
	f.links[d.ID] = l
	resp, err := s.Public(context.Background(), d.Token, func(int64) string { return "" })
	if err != nil || resp.SessionExpiresAt != nil || len(resp.Vehicles) != 2 {
		t.Fatalf("old link: %+v, %v", resp, err)
	}
}

func TestUserAgentIsCut(t *testing.T) {
	s, f, _ := setup(t)
	d := mustCreate(t, s, WriteRequest{})
	_, _ = s.Unlock(context.Background(), d.Token, "WRONG1", "203.0.113.7", strings.Repeat("ü", 400))
	if n := len([]rune(f.log[0].a.UserAgent)); n != maxUserAgent {
		t.Errorf("user agent has %d characters, want %d", n, maxUserAgent)
	}
}
