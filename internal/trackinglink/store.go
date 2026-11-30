package trackinglink

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/store"
)

// pgStore implements linkStore. Every call runs in the tenant's RLS scope,
// except ByToken, which resolves the tenant from the token.
type pgStore struct{ pool *db.Pool }

func fromRow(r store.TrackingLink) Link {
	var ids []int64
	_ = json.Unmarshal(r.VehicleIds, &ids)
	l := Link{
		ID: r.ID, TenantID: r.TenantID, Token: r.Token, Name: r.Name, Note: r.Note, Status: r.Status,
		ExpiresAt: r.ExpiresAt.Time, ShowFields: json.RawMessage(r.ShowFields), VehicleIDs: ids,
		AccessCode: r.AccessCode, CreatedAt: r.CreatedAt.Time,
	}
	if len(l.ShowFields) == 0 {
		l.ShowFields = json.RawMessage("{}")
	}
	return l
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	return err
}

func ts(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

func idsJSON(ids []int64) []byte {
	if ids == nil {
		return nil
	}
	b, _ := json.Marshal(ids)
	return b
}

func (s *pgStore) List(ctx context.Context, tenantID int64, q *string, limit, offset int) ([]Link, int64, error) {
	var out []Link
	var total int64
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		st := store.New(tx)
		rows, err := st.ListTrackingLinks(ctx, store.ListTrackingLinksParams{Q: q, Lim: int32(limit), Off: int32(offset)})
		if err != nil {
			return err
		}
		out = make([]Link, 0, len(rows))
		for _, r := range rows {
			out = append(out, fromRow(r))
		}
		total, err = st.CountTrackingLinks(ctx, q)
		return err
	})
	return out, total, err
}

func (s *pgStore) Get(ctx context.Context, tenantID, id int64) (Link, error) {
	var l Link
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		r, err := store.New(tx).GetTrackingLink(ctx, id)
		l = fromRow(r)
		return notFound(err)
	})
	return l, err
}

func (s *pgStore) Create(ctx context.Context, tenantID int64, token, code string, w linkWrite) (Link, error) {
	var l Link
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var status any
		if w.Status != nil {
			status = *w.Status
		}
		r, err := store.New(tx).CreateTrackingLink(ctx, store.CreateTrackingLinkParams{
			TenantID: tenantID, Token: token, Name: *w.Name, Note: w.Note, Status: status,
			ExpiresAt: ts(w.ExpiresAt), ShowFields: w.ShowFields, VehicleIds: idsJSON(w.VehicleIDs),
			AccessCode: &code,
		})
		l = fromRow(r)
		return err
	})
	return l, err
}

func (s *pgStore) Update(ctx context.Context, tenantID, id int64, w linkWrite) (Link, error) {
	var l Link
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		r, err := store.New(tx).UpdateTrackingLink(ctx, store.UpdateTrackingLinkParams{
			ID: id, Name: w.Name, Note: w.Note, Status: w.Status, ExpiresAt: ts(w.ExpiresAt),
			ShowFields: w.ShowFields, VehicleIds: idsJSON(w.VehicleIDs),
		})
		l = fromRow(r)
		return notFound(err)
	})
	return l, err
}

func (s *pgStore) Delete(ctx context.Context, tenantID, id int64) error {
	return db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		return store.New(tx).DeleteTrackingLink(ctx, id)
	})
}

func (s *pgStore) Plates(ctx context.Context, tenantID int64, ids []int64) (map[int64]string, error) {
	out := map[int64]string{}
	if len(ids) == 0 {
		return out, nil
	}
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := store.New(tx).ListPlates(ctx, ids)
		for _, r := range rows {
			out[r.ID] = r.LicensePlate
		}
		return err
	})
	return out, err
}

// ByToken runs unscoped: tracking_links' permissive policy allows the token lookup.
func (s *pgStore) ByToken(ctx context.Context, token string) (Link, error) {
	var l Link
	err := db.SystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		r, err := store.New(tx).GetTrackingLinkByToken(ctx, token)
		l = fromRow(r)
		return notFound(err)
	})
	return l, err
}

func (s *pgStore) Session(ctx context.Context, tenantID, linkID int64, hash []byte) (time.Time, error) {
	var exp time.Time
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		t, err := store.New(tx).GetTrackingLinkSession(ctx, store.GetTrackingLinkSessionParams{TokenHash: hash, LinkID: linkID})
		exp = t.Time
		return notFound(err)
	})
	return exp, err
}

func (s *pgStore) WithLinkLock(ctx context.Context, tenantID, linkID int64, fn func(unlockTx) error) error {
	return db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.LockTrackingLink(ctx, linkID); err != nil {
			return notFound(err)
		}
		return fn(&pgUnlockTx{q: q, tenantID: tenantID, linkID: linkID})
	})
}

func (s *pgStore) AccessLog(ctx context.Context, tenantID, linkID int64) (AccessLog, error) {
	out := AccessLog{Items: []AccessEntry{}}
	err := db.Tx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		q := store.New(tx)
		if _, err := q.GetTrackingLink(ctx, linkID); err != nil {
			return notFound(err)
		}
		rows, err := q.ListTrackingLinkAccess(ctx, linkID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			out.Items = append(out.Items, AccessEntry{ID: r.ID, IP: r.Ip, UserAgent: r.UserAgent, Result: r.Result, At: r.CreatedAt.Time})
		}
		t, err := q.TrackingLinkAccessTotals(ctx, linkID)
		out.Total, out.UniqueIPs, out.Opened = t.Total, t.UniqueIps, t.Opened
		return err
	})
	return out, err
}

type pgUnlockTx struct {
	q                *store.Queries
	tenantID, linkID int64
}

func (u *pgUnlockTx) BlockState(ctx context.Context, ip string) (*time.Time, int64, error) {
	r, err := u.q.AccessBlockState(ctx, store.AccessBlockStateParams{LinkID: u.linkID, Ip: ip})
	if err != nil {
		return nil, 0, err
	}
	if !r.BlockedUntil.Valid {
		return nil, r.WrongTries, nil
	}
	t := r.BlockedUntil.Time
	return &t, r.WrongTries, nil
}

func (u *pgUnlockTx) AddAccess(ctx context.Context, a attempt) error {
	return u.q.AddTrackingLinkAccess(ctx, store.AddTrackingLinkAccessParams{
		TenantID: u.tenantID, LinkID: u.linkID, Ip: a.IP, UserAgent: a.UserAgent, Result: a.Result,
		BlockedUntil: ts(a.BlockedUntil),
	})
}

func (u *pgUnlockTx) CreateSession(ctx context.Context, hash []byte, expiresAt time.Time) error {
	return u.q.CreateTrackingLinkSession(ctx, store.CreateTrackingLinkSessionParams{
		TenantID: u.tenantID, LinkID: u.linkID, TokenHash: hash, ExpiresAt: ts(&expiresAt),
	})
}
