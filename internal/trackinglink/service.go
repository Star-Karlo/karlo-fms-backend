// Package trackinglink issues shareable, time-limited public tracking links so
// an external party can view selected vehicles' live location without an account.
// New links carry an access code; entering it opens an 8-hour session.
package trackinglink

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/karlo/fms-backend/internal/liveview"
)

const (
	codeAlphabet = "23456789ABCDEFGHJKMNPQRSTUVWXYZ" // no 0, O, 1, I or L
	codeLength   = 6
	maxTries     = 3
	blockFor     = 15 * time.Minute
	sessionFor   = 8 * time.Hour
	maxVehicles  = 50
	maxNoteRunes = 500
	maxUserAgent = 300
	defaultDays  = 7
)

const (
	resultOpened = "opened"
	resultWrong  = "wrong_code"
	resultLocked = "locked"
)

var (
	errNotFound     = errors.New("not found")
	errGone         = errors.New("link expired or inactive")
	errNoCode       = errors.New("this link has no access code")
	errCodeRequired = errors.New("access code required")
)

// validationError is a request the service refuses; its message is safe to show.
type validationError struct{ msg string }

func (e *validationError) Error() string { return e.msg }

func invalid(format string, a ...any) error { return &validationError{msg: fmt.Sprintf(format, a...)} }

type wrongCodeError struct{ attemptsLeft int }

func (e *wrongCodeError) Error() string { return "wrong access code" }

type lockedError struct{ retryAfter int }

func (e *lockedError) Error() string { return "too many wrong attempts" }

// Link is a stored tracking link.
type Link struct {
	ID         int64
	TenantID   int64
	Token      string
	Name       string
	Note       *string
	Status     string
	ExpiresAt  time.Time
	ShowFields json.RawMessage
	VehicleIDs []int64
	AccessCode *string
	CreatedAt  time.Time
}

// linkWrite is a create or update. A nil field is left unchanged on update.
type linkWrite struct {
	Name       *string
	Note       *string
	Status     *string
	ExpiresAt  *time.Time
	ShowFields []byte
	VehicleIDs []int64
}

// attempt is one row of the access log.
type attempt struct {
	IP           string
	UserAgent    string
	Result       string
	BlockedUntil *time.Time
}

// AccessEntry is one attempt to open a link.
type AccessEntry struct {
	ID        int64     `json:"id"`
	IP        string    `json:"ip"`
	UserAgent string    `json:"user_agent"`
	Result    string    `json:"result" enums:"opened,wrong_code,locked"` // opened|wrong_code|locked
	At        time.Time `json:"at"`
}

// AccessLog is the newest entries of a link plus totals over all of them.
type AccessLog struct {
	Items     []AccessEntry `json:"items"`
	Total     int64         `json:"total"`
	UniqueIPs int64         `json:"unique_ips"`
	Opened    int64         `json:"opened"`
}

// linkStore is the data access the service needs. Not-found cases return errNotFound.
type linkStore interface {
	List(ctx context.Context, tenantID int64, q *string, limit, offset int) ([]Link, int64, error)
	Get(ctx context.Context, tenantID, id int64) (Link, error)
	Create(ctx context.Context, tenantID int64, token, code string, w linkWrite) (Link, error)
	Update(ctx context.Context, tenantID, id int64, w linkWrite) (Link, error)
	Delete(ctx context.Context, tenantID, id int64) error
	// Plates maps the ids that are this tenant's vehicles to their plates.
	Plates(ctx context.Context, tenantID int64, ids []int64) (map[int64]string, error)
	ByToken(ctx context.Context, token string) (Link, error)
	// Session returns the expiry of an unexpired session of the link.
	Session(ctx context.Context, tenantID, linkID int64, hash []byte) (time.Time, error)
	// WithLinkLock runs fn in one transaction holding the link's row lock; fn's
	// writes commit unless fn returns an error.
	WithLinkLock(ctx context.Context, tenantID, linkID int64, fn func(unlockTx) error) error
	AccessLog(ctx context.Context, tenantID, linkID int64) (AccessLog, error)
}

type unlockTx interface {
	// BlockState returns the latest block for the IP (nil if never blocked) and
	// its wrong tries in the last 15 minutes since its last open or block.
	BlockState(ctx context.Context, ip string) (*time.Time, int64, error)
	AddAccess(ctx context.Context, a attempt) error
	CreateSession(ctx context.Context, hash []byte, expiresAt time.Time) error
}

type liveSource interface {
	One(ctx context.Context, tenantID, vehicleID int64) (*liveview.VehicleLive, error)
}

// Service holds the share-link rules.
type Service struct {
	store linkStore
	live  liveSource
	now   func() time.Time
}

func newService(st linkStore, live liveSource) *Service {
	return &Service{store: st, live: live, now: time.Now}
}

// VehicleRef is a vehicle on a link. LicensePlate is null for a deleted vehicle.
type VehicleRef struct {
	ID           int64   `json:"id"`
	LicensePlate *string `json:"license_plate" extensions:"x-nullable"`
}

// DTO is the JSON shape of a tracking link.
type DTO struct {
	ID         int64           `json:"id"`
	Token      string          `json:"token"`
	Name       string          `json:"name"`
	Note       *string         `json:"note" extensions:"x-nullable"`
	Status     string          `json:"status"`
	ExpiresAt  *time.Time      `json:"expires_at" extensions:"x-nullable"`
	ShowFields json.RawMessage `json:"show_fields" swaggertype:"object"`
	VehicleIDs []int64         `json:"vehicle_ids"`
	Vehicles   []VehicleRef    `json:"vehicles"`
	AccessCode *string         `json:"access_code" extensions:"x-nullable"`
	CreatedAt  *time.Time      `json:"created_at" extensions:"x-nullable"`
}

// WriteRequest is the create/update body.
type WriteRequest struct {
	Name          string          `json:"name"`
	Note          *string         `json:"note" validate:"optional" extensions:"x-nullable"`
	Status        *string         `json:"status" validate:"optional" extensions:"x-nullable"`
	DurationDays  int             `json:"duration_days"`
	DurationHours int             `json:"duration_hours"` // takes precedence over days when set
	ExpiresAt     *string         `json:"expires_at" validate:"optional" extensions:"x-nullable"`
	ShowFields    json.RawMessage `json:"show_fields" swaggertype:"object"`
	VehicleIDs    []int64         `json:"vehicle_ids"`
}

func toDTO(l Link, plates map[int64]string) DTO {
	refs := make([]VehicleRef, 0, len(l.VehicleIDs))
	for _, id := range l.VehicleIDs {
		ref := VehicleRef{ID: id}
		if p, ok := plates[id]; ok {
			ref.LicensePlate = &p
		}
		refs = append(refs, ref)
	}
	exp, created := l.ExpiresAt, l.CreatedAt
	ids := l.VehicleIDs
	if ids == nil {
		ids = []int64{}
	}
	return DTO{
		ID: l.ID, Token: l.Token, Name: l.Name, Note: l.Note, Status: l.Status,
		ExpiresAt: &exp, ShowFields: l.ShowFields, VehicleIDs: ids, Vehicles: refs,
		AccessCode: l.AccessCode, CreatedAt: &created,
	}
}

// List returns a page of the tenant's links.
func (s *Service) List(ctx context.Context, tenantID int64, q *string, limit, offset int) ([]DTO, int64, error) {
	links, total, err := s.store.List(ctx, tenantID, q, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	var ids []int64
	for _, l := range links {
		ids = append(ids, l.VehicleIDs...)
	}
	plates, err := s.store.Plates(ctx, tenantID, ids)
	if err != nil {
		return nil, 0, err
	}
	out := make([]DTO, 0, len(links))
	for _, l := range links {
		out = append(out, toDTO(l, plates))
	}
	return out, total, nil
}

// Get returns one link.
func (s *Service) Get(ctx context.Context, tenantID, id int64) (DTO, error) {
	l, err := s.store.Get(ctx, tenantID, id)
	if err != nil {
		return DTO{}, err
	}
	return s.withPlates(ctx, tenantID, l)
}

func (s *Service) withPlates(ctx context.Context, tenantID int64, l Link) (DTO, error) {
	plates, err := s.store.Plates(ctx, tenantID, l.VehicleIDs)
	if err != nil {
		return DTO{}, err
	}
	return toDTO(l, plates), nil
}

// Create validates and stores a new link with a fresh token and access code.
func (s *Service) Create(ctx context.Context, tenantID int64, req WriteRequest) (DTO, error) {
	if strings.TrimSpace(req.Name) == "" {
		return DTO{}, invalid("name is required")
	}
	if req.VehicleIDs == nil {
		req.VehicleIDs = []int64{}
	}
	w, err := s.write(ctx, tenantID, req, true)
	if err != nil {
		return DTO{}, err
	}
	l, err := s.store.Create(ctx, tenantID, newToken(), newAccessCode(), w)
	if err != nil {
		return DTO{}, err
	}
	return s.withPlates(ctx, tenantID, l)
}

// Update changes the fields that are sent. The token and code never change; the
// expiry is kept unless a duration or expires_at is sent; the vehicles are kept
// unless vehicle_ids is sent.
func (s *Service) Update(ctx context.Context, tenantID, id int64, req WriteRequest) (DTO, error) {
	w, err := s.write(ctx, tenantID, req, false)
	if err != nil {
		return DTO{}, err
	}
	l, err := s.store.Update(ctx, tenantID, id, w)
	if err != nil {
		return DTO{}, err
	}
	return s.withPlates(ctx, tenantID, l)
}

// Delete removes a link. Its sessions go with it; its access log stays until pruned.
func (s *Service) Delete(ctx context.Context, tenantID, id int64) error {
	return s.store.Delete(ctx, tenantID, id)
}

// AccessLog returns the link's access log, or errNotFound when the link is not the tenant's.
func (s *Service) AccessLog(ctx context.Context, tenantID, linkID int64) (AccessLog, error) {
	return s.store.AccessLog(ctx, tenantID, linkID)
}

func (s *Service) write(ctx context.Context, tenantID int64, req WriteRequest, create bool) (linkWrite, error) {
	var w linkWrite
	if name := strings.TrimSpace(req.Name); name != "" {
		w.Name = &name
	}
	if req.Status != nil && *req.Status != "active" && *req.Status != "inactive" {
		return w, invalid("status must be active or inactive")
	}
	w.Status = req.Status
	if req.Note != nil && utf8.RuneCountInString(*req.Note) > maxNoteRunes {
		return w, invalid("note must be at most %d characters", maxNoteRunes)
	}
	w.Note = req.Note
	exp, err := s.expiry(req, create)
	if err != nil {
		return w, err
	}
	w.ExpiresAt = exp
	if len(req.ShowFields) > 0 {
		w.ShowFields = req.ShowFields
	}
	if req.VehicleIDs != nil {
		ids := dedupe(req.VehicleIDs)
		if len(ids) == 0 {
			return w, invalid("select at least one vehicle")
		}
		if len(ids) > maxVehicles {
			return w, invalid("select at most %d vehicles", maxVehicles)
		}
		plates, err := s.store.Plates(ctx, tenantID, ids)
		if err != nil {
			return w, err
		}
		if len(plates) == 0 {
			return w, invalid("none of the selected vehicles exist")
		}
		w.VehicleIDs = ids
	}
	return w, nil
}

// expiry returns the new expiry, or nil to keep the current one (update only).
func (s *Service) expiry(req WriteRequest, create bool) (*time.Time, error) {
	if req.DurationDays < 0 || req.DurationHours < 0 {
		return nil, invalid("duration must be positive")
	}
	now := s.now()
	var t time.Time
	switch {
	case req.ExpiresAt != nil && *req.ExpiresAt != "":
		p, err := time.Parse(time.RFC3339, *req.ExpiresAt)
		if err != nil {
			return nil, invalid("invalid expires_at")
		}
		t = p
	case req.DurationHours > 0:
		t = now.Add(time.Duration(req.DurationHours) * time.Hour)
	case req.DurationDays > 0:
		t = now.Add(time.Duration(req.DurationDays) * 24 * time.Hour)
	case create:
		t = now.Add(defaultDays * 24 * time.Hour)
	default:
		return nil, nil
	}
	return &t, nil
}

func dedupe(ids []int64) []int64 {
	seen := make(map[int64]bool, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// open finds a link the public may still use.
func (s *Service) open(ctx context.Context, token string) (Link, error) {
	l, err := s.store.ByToken(ctx, token)
	if err != nil {
		return Link{}, err
	}
	if l.Status != "active" || !l.ExpiresAt.After(s.now()) {
		return Link{}, errGone
	}
	return l, nil
}

// unlocked is a session opened by the right code.
type unlocked struct {
	LinkID    int64
	Token     string
	ExpiresAt time.Time
}

// Unlock checks a code for a link. Wrong codes are logged and committed; the
// third wrong try within 15 minutes blocks the IP on this link for 15 minutes,
// and while blocked even the right code is refused.
func (s *Service) Unlock(ctx context.Context, token, code, ip, userAgent string) (unlocked, error) {
	l, err := s.open(ctx, token)
	if err != nil {
		return unlocked{}, err
	}
	if l.AccessCode == nil {
		return unlocked{}, errNoCode
	}
	ua := truncateRunes(userAgent, maxUserAgent)
	var out unlocked
	var refused error
	err = s.store.WithLinkLock(ctx, l.TenantID, l.ID, func(tx unlockTx) error {
		now := s.now()
		until, wrong, err := tx.BlockState(ctx, ip)
		if err != nil {
			return err
		}
		if until != nil && until.After(now) {
			refused = &lockedError{retryAfter: ceilSeconds(until.Sub(now))}
			return tx.AddAccess(ctx, attempt{IP: ip, UserAgent: ua, Result: resultLocked})
		}
		if !codeMatches(code, *l.AccessCode) {
			if wrong+1 >= maxTries {
				b := now.Add(blockFor)
				refused = &lockedError{retryAfter: int(blockFor / time.Second)}
				return tx.AddAccess(ctx, attempt{IP: ip, UserAgent: ua, Result: resultLocked, BlockedUntil: &b})
			}
			refused = &wrongCodeError{attemptsLeft: maxTries - int(wrong) - 1}
			return tx.AddAccess(ctx, attempt{IP: ip, UserAgent: ua, Result: resultWrong})
		}
		if err := tx.AddAccess(ctx, attempt{IP: ip, UserAgent: ua, Result: resultOpened}); err != nil {
			return err
		}
		tok, hash := newSessionToken()
		exp := now.Add(sessionFor)
		if l.ExpiresAt.Before(exp) {
			exp = l.ExpiresAt
		}
		if err := tx.CreateSession(ctx, hash, exp); err != nil {
			return err
		}
		out = unlocked{LinkID: l.ID, Token: tok, ExpiresAt: exp}
		return nil
	})
	if err != nil {
		return unlocked{}, err
	}
	if refused != nil {
		return unlocked{}, refused
	}
	return out, nil
}

// Public returns the privacy-filtered live view of a link. sessionToken reads
// the session cookie for a link id ("" when absent); a link with a code needs a
// valid session, else errCodeRequired.
func (s *Service) Public(ctx context.Context, token string, sessionToken func(linkID int64) string) (PublicResponse, error) {
	l, err := s.open(ctx, token)
	if err != nil {
		return PublicResponse{}, err
	}
	exp := l.ExpiresAt
	resp := PublicResponse{Name: l.Name, ExpiresAt: &exp, Vehicles: []PublicVehicle{}}
	if l.AccessCode != nil {
		tok := sessionToken(l.ID)
		if tok == "" {
			return PublicResponse{}, errCodeRequired
		}
		end, err := s.store.Session(ctx, l.TenantID, l.ID, hashToken(tok))
		if errors.Is(err, errNotFound) {
			return PublicResponse{}, errCodeRequired
		}
		if err != nil {
			return PublicResponse{}, err
		}
		resp.SessionExpiresAt = &end
	}

	var show map[string]bool
	_ = json.Unmarshal(l.ShowFields, &show)
	for _, vid := range l.VehicleIDs {
		v, err := s.live.One(ctx, l.TenantID, vid)
		if err != nil {
			continue
		}
		resp.Vehicles = append(resp.Vehicles, publicVehicle(v, show))
	}
	return resp, nil
}

// PublicVehicle is a privacy-filtered vehicle position for the share page.
type PublicVehicle struct {
	Plate    string   `json:"license_plate"`
	Lat      *float64 `json:"lat" extensions:"x-nullable"`
	Lon      *float64 `json:"lon" extensions:"x-nullable"`
	Bearing  *float64 `json:"bearing" extensions:"x-nullable"`                 // heading for the truck icon
	State    string   `json:"drive_state" enums:"moving,idle,parking,offline"` // moving|idle|parking|offline (icon color)
	Speed    *float64 `json:"speed,omitempty" validate:"optional"`
	Driver   *string  `json:"driver,omitempty" validate:"optional"`
	LastSeen *string  `json:"last_seen,omitempty" validate:"optional"`
	Machine  *bool    `json:"machine_on,omitempty" validate:"optional"`
	Online   bool     `json:"online"`
	// Address is the reverse-geocoded position, coarsest-last
	// ("Jl. Sudirman, Menteng, Jakarta Pusat, DKI Jakarta"), sent only when the
	// link enables the "location" field. Behind a toggle like every other
	// detail here: the map already shows WHERE a truck is, but a street name
	// spells out the delivery address in a way a pin does not, and a share link
	// is public to anyone holding the URL.
	Address *string `json:"address,omitempty" validate:"optional"`
}

// PublicResponse is the share-page payload. SessionExpiresAt is set only for a
// link with an access code.
type PublicResponse struct {
	Name             string          `json:"name"`
	ExpiresAt        *time.Time      `json:"expires_at" extensions:"x-nullable"`
	SessionExpiresAt *time.Time      `json:"session_expires_at,omitempty" validate:"optional"`
	Vehicles         []PublicVehicle `json:"vehicles"`
}

func publicVehicle(v *liveview.VehicleLive, show map[string]bool) PublicVehicle {
	pv := PublicVehicle{Plate: v.LicensePlate, Online: v.Online, State: v.DriveState}
	if v.Position != nil {
		pv.Lat, pv.Lon = v.Position.Lat, v.Position.Lon
		pv.Bearing = v.Position.Bearing
		if show["speed"] {
			pv.Speed = v.Position.Speed
		}
		if show["machine"] {
			pv.Machine = v.Position.Ignition
		}
		if show["last_seen"] {
			t := v.Position.Time.Format(time.RFC3339)
			pv.LastSeen = &t
		}
		if show["location"] {
			if a := formatAddress(v.Position); a != "" {
				pv.Address = &a
			}
		}
	}
	if show["driver"] {
		pv.Driver = v.Driver.Name
	}
	return pv
}

// formatAddress joins the reverse-geocoded parts finest-first, skipping the
// ones the geocoder could not resolve.
//
// Kabupaten is deliberately omitted when Kota is present: for a city address
// the two are the same place under different administrative names, and printing
// both reads as a mistake ("Jakarta Pusat, Jakarta Pusat"). Ordering matches
// liveview's trip-point address so the share page and the trip history describe
// a position the same way.
func formatAddress(p *liveview.Position) string {
	if p == nil {
		return ""
	}
	area := p.Kota
	if area == "" {
		area = p.Kabupaten
	}
	parts := make([]string, 0, 4)
	for _, s := range []string{p.Jalan, p.Kecamatan, area, p.Provinsi} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ", ")
}

func newToken() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func newAccessCode() string {
	max := big.NewInt(int64(len(codeAlphabet)))
	b := make([]byte, codeLength)
	for i := range b {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			panic(err) // crypto/rand does not fail on supported platforms
		}
		b[i] = codeAlphabet[n.Int64()]
	}
	return string(b)
}

func newSessionToken() (string, []byte) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tok := base64.RawURLEncoding.EncodeToString(b)
	return tok, hashToken(tok)
}

func hashToken(tok string) []byte {
	h := sha256.Sum256([]byte(tok))
	return h[:]
}

func codeMatches(entered, code string) bool {
	e := strings.ToUpper(strings.TrimSpace(entered))
	return subtle.ConstantTimeCompare([]byte(e), []byte(code)) == 1
}

func ceilSeconds(d time.Duration) int {
	return int((d + time.Second - 1) / time.Second)
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
