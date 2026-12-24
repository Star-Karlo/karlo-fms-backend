package dashcam

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/auth"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/httpx"
	"github.com/karlo/fms-backend/internal/platform/mdclient"
)

// DeviceRegister is master data's device register, which knows the owner of a
// device several companies registered.
type DeviceRegister interface {
	ListTrackers(ctx context.Context, companyID, kind string) ([]mdclient.Tracker, error)
}

// WithDeviceRegister lets master data decide who owns a camera. Without it only
// the links in FMS do.
func (h *Handler) WithDeviceRegister(d DeviceRegister) *Handler { h.register = d; return h }

var errRegister = errors.New("master data device register unavailable")

// takenCameras returns the cameras another company has, which only Karlo staff
// may link: whoever links a camera sees the cab and can talk to the driver.
// Empty for Karlo staff. It writes the error answer itself when ok is false.
func (h *Handler) takenCameras(w http.ResponseWriter, r *http.Request) (taken map[string]bool, ok bool) {
	if c, found := auth.FromContext(r.Context()); found && c.Role == auth.RolePlatformAdmin {
		return nil, true
	}
	taken, err := h.camerasOfOthers(r.Context(), auth.EffectiveTenant(r))
	switch {
	case errors.Is(err, errRegister):
		log.Printf("dashcam: %v", err)
		httpx.Error(w, http.StatusBadGateway, "could not check who owns this camera; try again")
	case err != nil:
		log.Printf("dashcam: camera owners: %v", err)
		httpx.Error(w, http.StatusInternalServerError, "could not check who owns this camera")
	}
	return taken, err == nil
}

// camerasOfOthers: master data's primary entry names the owner. A camera it
// gives to no company belongs to whoever links it here, demo copies aside.
func (h *Handler) camerasOfOthers(ctx context.Context, tenantID int64) (map[string]bool, error) {
	ids, err := h.tenantIDs(ctx)
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{}
	var own []string
	for _, id := range ids {
		if err := db.Tx(ctx, h.pool, id, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT vss_device_id FROM dashcams WHERE $1 OR (vehicle_id IS NOT NULL AND NOT is_demo)`, id == tenantID)
			if err != nil {
				return err
			}
			cams, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if id == tenantID {
				own = cams
				return err
			}
			for _, cam := range cams {
				taken[cam] = true
			}
			return err
		}); err != nil {
			return nil, err
		}
	}
	if h.register != nil {
		company, ok := h.dir.CompanyForTenant(ctx, tenantID)
		if !ok {
			return nil, errors.Join(errRegister, errors.New("the caller's company is unknown"))
		}
		devices, err := h.register.ListTrackers(ctx, "", "dashcam")
		if err != nil {
			return nil, errors.Join(errRegister, err)
		}
		for _, d := range devices {
			if d.IsPrimary && !d.Deleted && d.Status != "retired" && d.CompanyID != "" {
				taken[strings.TrimSpace(d.DeviceID)] = d.CompanyID != company
			}
		}
	}
	for _, cam := range own {
		delete(taken, cam)
	}
	return taken, nil
}

func (h *Handler) tenantIDs(ctx context.Context) ([]int64, error) {
	rows, err := h.pool.Query(ctx, `SELECT id FROM tenants`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}
