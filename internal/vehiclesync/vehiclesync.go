// Package vehiclesync keeps fms_app.vehicles as a PROJECTION of the fleet
// register held in the shared master-data service.
//
// WHY A PROJECTION RATHER THAN DELETING THE TABLE.
//
// Exactly the argument tenantsync makes for `tenants`, with different numbers.
// Sixteen queries across alerts, service schedules, driver-score events,
// documents and notification rules join `vehicles` to put a plate beside a row:
//
//	LEFT JOIN vehicles v ON v.id = a.vehicle_id
//
// They join on the BIGINT, and they have to. alerts.vehicle_id,
// driving_events.vehicle_id, vehicle_telemetry_state.vehicle_id and thirty
// row-level-security policies are all bigint-keyed, over years of history.
// Re-keying that to a Mongo ObjectId is a rewrite of the data plane.
//
// So the SQL stays and the DATA moves. Master data is authoritative — the web
// app creates and edits vehicles there, and so does TMS — and this keeps the
// local copy in step. The table is a cache with a refresher; nothing else
// writes to it.
//
// WHAT IT FIXES. Right now the two copies are identical, because the migration
// just made them so, and nothing looks wrong. The moment somebody adds a truck
// in master data or re-plates one, they diverge: the new truck's alerts render
// with no plate at all, and the re-plated one shows the old number on every
// report. Neither errors. Both are simply wrong, quietly, and stay wrong.
//
// WHAT IT DELIBERATELY DOES NOT DO.
//
//   - It never deletes. A vehicle removed upstream is ARCHIVED here, because
//     alerts, telemetry and driving events still reference its id and a delete
//     would either cascade them away or fail on the foreign key. Archiving is
//     what FMS already does with a retired truck.
//   - It never invents a tenant. A company with no fms_tenant_id is not an FMS
//     customer; its vehicles are skipped rather than landed under tenant 0.
//   - It writes nothing back upstream. Master data does not learn the bigint,
//     which is why the ObjectId is recorded HERE — see 0042.
package vehiclesync

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/karlo/fms-backend/internal/platform/catalog"
	"github.com/karlo/fms-backend/internal/platform/db"
	"github.com/karlo/fms-backend/internal/platform/mdclient"
	"github.com/karlo/fms-backend/internal/platform/tenantdir"
)

// Syncer projects master-data vehicles into fms_app.vehicles.
type Syncer struct {
	pool *db.Pool
	dir  *tenantdir.Directory
	md   *mdclient.Client
	wake chan struct{} // see Wake
	// cat turns master data's brand / truck body / truck head ids into the
	// names FMS stores (manufacturer, box_type, vehicle_type). Nil = names
	// are not projected.
	cat *catalog.Resolver
	// membership: whether Truck.truck_group_id may set or clear
	// vehicles.fleet_group_id (config.GroupMembership).
	membership bool
}

// WithGroupMembership enables projecting group membership. Nil-safe.
func (s *Syncer) WithGroupMembership(on bool) *Syncer {
	if s != nil {
		s.membership = on
	}
	return s
}

// WithCatalog projects catalogue names into the free-text columns. Nil-safe
// so it chains off New's nil.
func (s *Syncer) WithCatalog(c *catalog.Resolver) *Syncer {
	if s != nil {
		s.cat = c
	}
	return s
}

// New returns nil unless both halves are configured — the directory to know
// which companies are FMS customers, and the client to read their fleets.
// A deployment that has not cut over gets no syncer and keeps its own table.
func New(pool *db.Pool, dir *tenantdir.Directory, md *mdclient.Client) *Syncer {
	if dir == nil || md == nil {
		return nil
	}
	return &Syncer{pool: pool, dir: dir, md: md, wake: make(chan struct{}, 1)}
}

// Wake asks for a refresh now rather than at the next tick — a master-data
// change notice (mdevents) or an operator's request. Never blocks; calls
// that land while one is pending coalesce into a single pass.
func (s *Syncer) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run refreshes now, then on a ticker or whenever woken.
func (s *Syncer) Run(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = 5 * time.Minute
	}
	if err := s.pass(ctx); err != nil {
		log.Printf("vehiclesync: first refresh failed, joins will use the existing rows: %v", err)
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.wake:
		}
		if err := s.pass(ctx); err != nil {
			log.Printf("vehiclesync: %v", err)
		}
	}
}

// passTimeout bounds one pass. A pass has no natural end if a gRPC call or
// a row lock never answers, and a hung pass is silent: no error, no summary
// line, no further ticks — and telemetrysync, which serialises on the same
// per-tenant lock, stalls with it. Passes take seconds; this is a ceiling.
const passTimeout = 3 * time.Minute

// pass runs Once under passTimeout and reports a slow one.
func (s *Syncer) pass(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()
	start := time.Now()
	err := s.Once(ctx)
	if d := time.Since(start); d > 30*time.Second {
		log.Printf("vehiclesync: pass took %s", d.Round(time.Second))
	}
	return err
}

// Result is what one pass changed, for the log and for tests.
type Result struct {
	Companies int
	Seen      int
	Linked    int // matched to an existing row by plate, and stamped
	Inserted  int
	Updated   int
	Archived  int
	Restored  int // master data says live again; was archived here
	Released  int // pairing pointed at a document master data no longer has
	Paired    int // current driver changed to match master data
	Grouped   int // fleet group changed to match master data
	Skipped   int
}

// Once reconciles every FMS company's fleet.
//
// One transaction PER COMPANY, not one for everything, so a customer whose
// pass fails costs that customer's refresh and nothing else. Inside it, a truck
// whose data the database refuses is skipped and logged: without that, one
// impossible length would block its company's fleet on every tick.
func (s *Syncer) Once(ctx context.Context) error {
	companies, err := s.dir.List(ctx)
	if err != nil {
		return err
	}
	if len(companies) == 0 {
		// The same refusal tenantsync makes. An auth service answering 200 with
		// nothing is indistinguishable from every customer having been removed,
		// and acting on it would archive every vehicle on the platform.
		log.Printf("vehiclesync: the company list came back empty; leaving the projection alone")
		return nil
	}

	var total Result
	for _, c := range companies {
		if c.CompanyID == "" || c.ID == 0 {
			continue
		}
		r, err := s.company(ctx, c)
		if err != nil {
			// Logged and carried on, deliberately: one customer's master-data
			// read failing must not stop the other four being refreshed.
			log.Printf("vehiclesync: %s (tenant %d): %v", c.Name, c.ID, err)
			continue
		}
		total.Companies++
		total.Seen += r.Seen
		total.Linked += r.Linked
		total.Inserted += r.Inserted
		total.Updated += r.Updated
		total.Archived += r.Archived
		total.Restored += r.Restored
		total.Released += r.Released
		total.Paired += r.Paired
		total.Grouped += r.Grouped
		total.Skipped += r.Skipped
	}

	if total.Linked+total.Inserted+total.Updated+total.Archived+total.Restored+total.Released+total.Paired+total.Grouped > 0 {
		log.Printf("vehiclesync: %d vehicle(s) across %d companies — %d linked, %d added, %d updated, %d archived, %d restored, %d re-paired, %d driver pairings, %d group changes",
			total.Seen, total.Companies, total.Linked, total.Inserted, total.Updated, total.Archived, total.Restored, total.Released, total.Paired, total.Grouped)
	}
	return nil
}

func (s *Syncer) company(ctx context.Context, c tenantdir.Tenant) (Result, error) {
	var r Result
	vehicles, err := s.md.ListVehicles(ctx, c.CompanyID)
	if err != nil {
		return r, err
	}
	r.Seen = len(vehicles)
	if len(vehicles) == 0 {
		// Same reasoning as the empty company list: a company that genuinely
		// has no vehicles and a read that returned none look identical here,
		// and the destructive reading would archive their whole fleet.
		return r, nil
	}

	// db.Tx, NOT db.SystemTx — scoped to this company's tenant.
	//
	// tenantsync can use SystemTx because `tenants` has no RLS policy; `vehicles`
	// has one, and it applies to INSERT as a WITH CHECK. Under SystemTx
	// app.current_tenant is deliberately blank, so every insert here failed with
	// "new row violates row-level security policy for table vehicles" — all five
	// companies, every tick.
	//
	// Running each company's pass AS that tenant is not a workaround for the
	// policy, it is the correct reading of it: this projection genuinely is
	// writing one customer's rows, and a bug that tried to write another's
	// should be refused exactly as any request would be.
	// Every ObjectId master data currently holds for this company, built BEFORE
	// the loop so the stale-pairing sweep below can run first.
	incoming := make([]string, 0, len(vehicles))
	for _, v := range vehicles {
		if !v.Deleted && strings.TrimSpace(v.LicensePlate) != "" {
			incoming = append(incoming, v.ID)
		}
	}
	gone, err := s.gone(ctx, c, incoming)
	if err != nil {
		return r, err
	}

	err = db.Tx(ctx, s.pool, c.ID, func(tx pgx.Tx) error {
		// Serialise against telemetrysync, which writes the same rows in an
		// order this job cannot match. Taken first, before any row lock.
		if err := db.LockFleetProjection(ctx, tx, c.ID); err != nil {
			return err
		}

		// RELEASE PAIRINGS THAT POINT AT A DOCUMENT THAT NO LONGER EXISTS.
		//
		// Without this the projection DUPLICATES THE ENTIRE FLEET the first time
		// master data is rebuilt. Rebuilding gives every vehicle a fresh
		// ObjectId; the local row still carries the old one, so the adopt step
		// below — which only considers rows with master_data_id IS NULL — skips
		// it, the insert fires instead, and the sweep at the end archives the
		// original. The result reads as a healthy fleet: same plates, all
		// active, all paired. Underneath, every alert, telemetry row and
		// driving event still references the ARCHIVED twin, so history detaches
		// from the vehicle it belongs to and nothing reports a problem.
		//
		// Observed exactly that locally: 1,988 vehicles became 3,975 — 1,987
		// archived originals and 1,988 new actives — after master data was
		// dropped and reloaded between runs. In production that is a plausible
		// sequence, not a contrived one: re-run 05 after fixing a data problem
		// and this would double the table.
		//
		// Clearing the id lets the plate adopt the row again, which is what
		// should have happened. A row in `gone` that no plate adopts again was
		// removed upstream, and step 4 archives it.
		goneRows, err := tx.Query(ctx, `
			SELECT id FROM vehicles WHERE tenant_id = $1 AND master_data_id = ANY($2::text[])`,
			c.ID, gone)
		if err != nil {
			return err
		}
		removed, err := pgx.CollectRows(goneRows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		relCt, err := tx.Exec(ctx, `
			UPDATE vehicles SET master_data_id = NULL
			 WHERE tenant_id = $1
			   AND master_data_id IS NOT NULL
			   AND NOT (master_data_id = ANY($2::text[]))
			   AND EXISTS (SELECT 1 FROM vehicles w
			                WHERE w.tenant_id = $1 AND w.master_data_id = ANY($2::text[])
			                  AND upper(regexp_replace(w.license_plate, '[^A-Za-z0-9]', '', 'g'))
			                    = upper(regexp_replace(vehicles.license_plate, '[^A-Za-z0-9]', '', 'g'))
			              ) IS NOT TRUE`,
			c.ID, incoming)
		if err != nil {
			return err
		}
		r.Released = int(relCt.RowsAffected())

		live := make([]string, 0, len(vehicles))
		skipped := []string{}

		saveTruck := func(tx pgx.Tx, v mdclient.Vehicle, plate string) error {
			// 1. Adopt by normalised plate, ONCE. Every vehicle the migration
			//    moved already exists here; this is what pairs the two without
			//    a second import. Only rows not yet claimed by another
			//    ObjectId are eligible.
			ct, err := tx.Exec(ctx, `
				UPDATE vehicles SET master_data_id = $1, updated_at = now()
				 WHERE id = (SELECT id FROM vehicles
				              WHERE tenant_id = $2
				                AND master_data_id IS NULL
				                AND upper(regexp_replace(license_plate, '[^A-Za-z0-9]', '', 'g'))
				                  = upper(regexp_replace($3,            '[^A-Za-z0-9]', '', 'g'))
				              ORDER BY status = 'archive', tracker_id IS NULL, id
				              LIMIT 1)
				   AND NOT EXISTS (SELECT 1 FROM vehicles w WHERE w.master_data_id = $1)`,
				v.ID, c.ID, plate)
			if err != nil {
				return fmt.Errorf("link by plate: %w", err)
			}
			if ct.RowsAffected() > 0 {
				r.Linked += int(ct.RowsAffected())
			}

			// 2. Insert when still unknown. id is GENERATED ALWAYS and this
			//    table DOES still allocate its own — unlike tenants, whose ids
			//    come from upstream. Master data has no bigint to offer, so FMS
			//    mints one and remembers which ObjectId it belongs to.
			// $5 is CAST, and it has to be. In `INSERT ... SELECT` Postgres
			// does not infer a parameter's type from the target column the
			// way it does for `VALUES` — the select list is planned on its
			// own — so a bare $5 here has no type at all and the statement
			// fails with "could not determine data type of parameter $5"
			// (SQLSTATE 42P08) before it reaches the table.
			//
			// It failed for EVERY tenant on EVERY pass, so the whole vehicle
			// projection was frozen: a truck added in master data never
			// appeared, a re-plated one kept its old number, and the driver
			// pairing below was never reached — which is why FMS showed
			// "Unassigned Driver" for a truck TMS had a driver on. None of it
			// errored anywhere a person would look; the sync simply logged
			// and moved to the next tenant.
			ct, err = tx.Exec(ctx, `
				INSERT INTO vehicles (tenant_id, license_plate, hull_no, unit_year, status, master_data_id)
				SELECT $1, $2, NULLIF($3,''), NULLIF($4,0)::int, 'active', $5::text
				 WHERE NOT EXISTS (SELECT 1 FROM vehicles w WHERE w.master_data_id = $5::text)`,
				c.ID, plate, v.ChassisNumber, v.Year, v.ID)
			if err != nil {
				return fmt.Errorf("insert: %w", err)
			}
			r.Inserted += int(ct.RowsAffected())

			// 3. Keep the projected fields in step.
			//
			//    Colour, the two lifetime counters, the two fuel figures and
			//    notes were excluded here until the Truck contract could carry
			//    them — this comment used to read "odometer, fuel figures,
			//    tracker link and notes are FMS's own", which was true only
			//    because there was no way to receive them. Master data has
			//    held all six since the vehicle register was written, and FMS
			//    has a column for each, so the fleet had two copies of every
			//    one with nothing keeping them honest. The tracker link is
			//    still FMS's; trackersync owns it, and the id spaces differ.
			//
			//    THE SIX ARE PROJECTED NON-DESTRUCTIVELY, and that is not a
			//    nicety. Master data is empty for almost the whole fleet,
			//    because until this week nothing in TMS could even enter a
			//    tank size. A plain assignment would write those nulls over
			//    every figure an FMS operator has typed, across every vehicle,
			//    on the first pass, with no error anywhere. COALESCE means
			//    master data wins where it HAS an opinion and FMS keeps what
			//    it has where master data does not — so the authority moves
			//    across as values are entered rather than all at once.
			//
			//    This relies on presence surviving the whole way: optional in
			//    the proto, pointers through mdclient, NULL on the wire here.
			//    Flatten it anywhere and a nil becomes 0.0, which COALESCE
			//    treats as an opinion — and a zero-litre tank divides into
			//    every fuel figure derived from it.
			//
			//    The WHERE clause makes this a no-op when nothing changed, so
			//    the count means "actually differed" rather than "row visited"
			//    — a sync that reports 1,988 updates every five minutes tells
			//    nobody anything.
			//
			//    EVERY OPTIONAL FIELD IS COMPARED THROUGH COALESCE, and that
			//    shape is load-bearing rather than stylistic. It used to read
			//    `($5 IS NOT NULL AND color IS DISTINCT FROM $5)`, and
			//    `$5 IS NOT NULL` gives Postgres nothing to infer a type
			//    from — the COALESCE in the SET clause does not reach it,
			//    because each expression is analysed on its own. The
			//    statement failed at PREPARE with "could not determine data
			//    type of parameter $5" (SQLSTATE 42P08), for every tenant,
			//    on every pass, and the whole projection stopped here: no
			//    new vehicle, no re-plate, and never the driver pairing in
			//    3c — which is what showed up as "Unassigned Driver" in FMS
			//    for a truck TMS had a driver on.
			//
			//    `col IS DISTINCT FROM COALESCE($n, col)` says the same
			//    thing: nil leaves the column compared against itself, which
			//    is false, so nil is still a no-op. It takes its type from
			//    the column, so nothing has to be cast and no Go type has to
			//    be guessed at.
			ct, err = tx.Exec(ctx, `
				UPDATE vehicles SET license_plate    = $2,
				                    hull_no          = COALESCE(NULLIF($3,''), hull_no),
				                    unit_year        = COALESCE(NULLIF($4,0)::int, unit_year),
				                    color            = COALESCE($5, color),
				                    odometer         = COALESCE($6, odometer),
				                    hourmeter        = COALESCE($7, hourmeter),
				                    fuel_tank_liters = COALESCE($8, fuel_tank_liters),
				                    fuel_ratio_kmpl  = COALESCE($9, fuel_ratio_kmpl),
				                    notes            = COALESCE($10, notes),
				                    updated_at       = now()
				 WHERE master_data_id = $1
				   AND (license_plate IS DISTINCT FROM $2
				        OR (NULLIF($3,'') IS NOT NULL AND hull_no   IS DISTINCT FROM $3)
				        OR (NULLIF($4,0)  IS NOT NULL AND unit_year IS DISTINCT FROM $4::int)
				        OR color            IS DISTINCT FROM COALESCE($5, color)
				        OR odometer         IS DISTINCT FROM COALESCE($6, odometer)
				        OR hourmeter        IS DISTINCT FROM COALESCE($7, hourmeter)
				        OR fuel_tank_liters IS DISTINCT FROM COALESCE($8, fuel_tank_liters)
				        OR fuel_ratio_kmpl  IS DISTINCT FROM COALESCE($9, fuel_ratio_kmpl)
				        OR notes            IS DISTINCT FROM COALESCE($10, notes))`,
				v.ID, plate, v.ChassisNumber, v.Year,
				v.Color, v.OdometerKm, v.HourmeterHours,
				v.FuelTankLiters, v.FuelRatioKmpl, v.Notes)
			if err != nil {
				return fmt.Errorf("update projected fields: %w", err)
			}
			r.Updated += int(ct.RowsAffected())

			// 3a. Catalogue names. Master data models a truck as head + body;
			//     FMS shows manufacturer / vehicle_type / box_type as text.
			//     manufacturer ← brand, box_type ← body, vehicle_type ← head
			//     when the truck has one, else the body name. Only when master
			//     data carries the id: an FMS-only free-text value stays.
			// Most of the fleet was created in FMS and carries no catalogue
			// id upstream: no statement for those, or the pass takes 30 s
			// instead of 6 (one no-op UPDATE per vehicle, 2,000 of them).
			if s.cat != nil && (v.BrandID != "" || v.TruckBodyID != "" || v.TruckHeadID != "") {
				brand := s.cat.Name(ctx, c.CompanyID, mdclient.KindBrand, v.BrandID)
				body := s.cat.Name(ctx, c.CompanyID, mdclient.KindTruckBody, v.TruckBodyID)
				head := s.cat.Name(ctx, c.CompanyID, mdclient.KindTruckHead, v.TruckHeadID)
				vtype := head
				if vtype == "" {
					vtype = body
				}
				ct, err = tx.Exec(ctx, `
					UPDATE vehicles SET manufacturer = COALESCE(NULLIF($2,''), manufacturer),
					                    box_type     = COALESCE(NULLIF($3,''), box_type),
					                    vehicle_type = COALESCE(NULLIF($4,''), vehicle_type),
					                    updated_at   = now()
					 WHERE master_data_id = $1
					   AND ((NULLIF($2,'') IS NOT NULL AND manufacturer IS DISTINCT FROM $2)
					     OR (NULLIF($3,'') IS NOT NULL AND box_type     IS DISTINCT FROM $3)
					     OR (NULLIF($4,'') IS NOT NULL AND vehicle_type IS DISTINCT FROM $4))`,
					v.ID, brand, body, vtype)
				if err != nil {
					return fmt.Errorf("update tracker link: %w", err)
				}
				r.Updated += int(ct.RowsAffected())
			}

			// 3a''. Axles and dimensions, once master data carries them.
			//
			//       AXLES IS THE TOLL KEY. Every Indonesian tariff is priced
			//       on golongan, and golongan for a goods vehicle is its axle
			//       count: 2 -> II, 3 -> III, 4 -> IV, 5 or more -> V. Without
			//       it a route's toll can be computed but not attributed to a
			//       class, so a quote comes back as five numbers.
			//
			//       The dimensions are what Valhalla needs to apply the OSM
			//       height, width and weight restrictions it already knows.
			//
			//       NIL KEEPS WHAT FMS HOLDS, as with every other optional
			//       field here — so a value an operator entered in FMS is not
			//       erased on the first pass, and master data takes over the
			//       moment it starts sending one. Until then these are all nil
			//       and this statement is a no-op, which is why it can ship
			//       before the upstream field exists.
			//
			//       The truck type and the cargo types ride along here
			//       because this statement runs for every truck, and one more
			//       per truck is what makes a pass slow. They keep their ids:
			//       an SOP event's scope is a list of master-data ids.
			var truckType *string
			if v.TruckTypeID != "" {
				truckType = &v.TruckTypeID
			}
			// A truck's own cargo types win over its body's. With neither the
			// column is cleared, or types an admin removed would stay for good.
			cargoTypes := v.CargoTypeIDs
			if len(cargoTypes) == 0 {
				cargoTypes = []string{}
				if v.TruckBodyID != "" {
					cargoTypes, _ = s.cat.CargoTypes(ctx, c.CompanyID, v.TruckBodyID) // nil = not known: keep
				}
			}
			ct, err = tx.Exec(ctx, `
				UPDATE vehicles SET axles         = COALESCE($2, axles),
				                    length_m      = COALESCE($3, length_m),
				                    width_m       = COALESCE($4, width_m),
				                    height_m      = COALESCE($5, height_m),
				                    max_weight_kg = COALESCE($6, max_weight_kg),
				                    md_truck_type_id  = COALESCE($7, md_truck_type_id),
				                    md_cargo_type_ids = COALESCE($8, md_cargo_type_ids),
				                    updated_at    = now()
				 WHERE master_data_id = $1
				   AND (axles         IS DISTINCT FROM COALESCE($2, axles)
				     OR length_m      IS DISTINCT FROM COALESCE($3, length_m)
				     OR width_m       IS DISTINCT FROM COALESCE($4, width_m)
				     OR height_m      IS DISTINCT FROM COALESCE($5, height_m)
				     OR max_weight_kg IS DISTINCT FROM COALESCE($6, max_weight_kg)
				     OR md_truck_type_id  IS DISTINCT FROM COALESCE($7, md_truck_type_id)
				     OR md_cargo_type_ids IS DISTINCT FROM COALESCE($8, md_cargo_type_ids))`,
				v.ID, v.Axles, v.LengthM, v.WidthM, v.HeightM, v.MaxWeightKg, truckType, cargoTypes)
			if err != nil {
				return fmt.Errorf("update dimensions: %w", err)
			}
			r.Updated += int(ct.RowsAffected())

			// 3a'. Group membership — master data's vehicle group becomes the
			//      fleet group, resolved through fleet_groups.master_data_id
			//      (groupsync fills it on the same notice; an unknown group
			//      leaves the field for the next pass). Empty upstream clears.
			if s.membership {
				if v.TruckGroupID == "" {
					ct, err = tx.Exec(ctx, `
						UPDATE vehicles SET fleet_group_id = NULL, updated_at = now()
						 WHERE master_data_id = $1 AND fleet_group_id IS NOT NULL`, v.ID)
				} else {
					ct, err = tx.Exec(ctx, `
						UPDATE vehicles SET fleet_group_id = g.id, updated_at = now()
						  FROM fleet_groups g
						 WHERE vehicles.master_data_id = $1
						   AND g.tenant_id = vehicles.tenant_id AND g.master_data_id = $2
						   AND vehicles.fleet_group_id IS DISTINCT FROM g.id`, v.ID, v.TruckGroupID)
				}
				if err != nil {
					return fmt.Errorf("update group membership: %w", err)
				}
				r.Grouped += int(ct.RowsAffected())
			}

			// 3b. Un-archive when master data says the truck is live again.
			//
			// Without this the projection is one-directional on status: the
			// sweep below archives a vehicle master data has retired, but
			// nothing ever reverses it, so restoring a truck upstream leaves it
			// invisible in FMS forever.
			//
			// ONLY from 'archive', never touching 'active' or 'repair'. Those
			// two are FMS's own vocabulary — master data has no notion of a
			// truck being in the workshop — and overwriting 'repair' with
			// 'active' every five minutes would quietly undo a decision a
			// depot made.
			ct, err = tx.Exec(ctx, `
				UPDATE vehicles SET status = 'active', updated_at = now()
				 WHERE master_data_id = $1 AND status = 'archive'`, v.ID)
			if err != nil {
				return fmt.Errorf("pair current driver: %w", err)
			}
			r.Restored += int(ct.RowsAffected())

			// 3c. Current driver. Master data owns the pairing (TMS assigns
			//     it for trips; FMS's assign-driver writes through to it),
			//     so it is projected like the plate: the driver's ObjectId
			//     resolves to the local employees row driversync created.
			//     A driver not yet projected leaves the field as it is, so
			//     the next pass — after driversync — pairs it rather than
			//     clearing a pairing that exists upstream.
			if len(v.DriverIDs) == 0 {
				ct, err = tx.Exec(ctx, `
					UPDATE vehicles SET current_driver_id = NULL, updated_at = now()
					 WHERE master_data_id = $1 AND current_driver_id IS NOT NULL`, v.ID)
			} else {
				ct, err = tx.Exec(ctx, `
					UPDATE vehicles SET current_driver_id = e.id, updated_at = now()
					  FROM employees e
					 WHERE vehicles.master_data_id = $1
					   AND e.tenant_id = vehicles.tenant_id AND e.master_data_id = $2
					   AND vehicles.current_driver_id IS DISTINCT FROM e.id`, v.ID, v.DriverIDs[0])
			}
			if err != nil {
				return fmt.Errorf("archive or restore: %w", err)
			}
			r.Paired += int(ct.RowsAffected())
			return nil
		}

		for _, v := range vehicles {
			plate := strings.TrimSpace(v.LicensePlate)
			if v.Deleted {
				continue // handled by the archive sweep below
			}
			if plate == "" {
				r.Skipped++
				continue
			}
			live = append(live, v.ID) // before saving: a skipped truck must not be archived below

			// One savepoint per truck: a value FMS's constraints refuse costs
			// that truck its refresh, not the whole company.
			before := r
			err := pgx.BeginFunc(ctx, tx, func(tx pgx.Tx) error { return saveTruck(tx, v, plate) })
			if db.IsDataError(err) {
				r = before
				r.Skipped++
				skipped = append(skipped, plate)
				log.Printf("vehiclesync: %s (tenant %d): truck %s skipped: %v", c.Name, c.ID, v.ID, err)
				continue
			}
			if err != nil {
				return err
			}
		}

		// 4. Anything this company has here, already paired with master data,
		//    that master data no longer lists as live. Archived, never deleted.
		//
		//    A removed row counts too, unless a truck with its plate was skipped
		//    above: then the row may be that truck's.
		//
		//    Any other row needs a master_data_id on purpose: a vehicle
		//    that has never been paired might simply not have been reached by
		//    step 1 yet, and archiving those would take out the whole fleet on
		//    the first run against a company whose plates do not match.
		ct, err := tx.Exec(ctx, `
			UPDATE vehicles SET status = 'archive', updated_at = now()
			 WHERE tenant_id = $1
			   AND status <> 'archive'
			   AND ((master_data_id IS NOT NULL AND NOT (master_data_id = ANY($2::text[])))
			     OR (id = ANY($3::bigint[]) AND master_data_id IS NULL
			         AND upper(regexp_replace(license_plate, '[^A-Za-z0-9]', '', 'g')) NOT IN (
			             SELECT upper(regexp_replace(p, '[^A-Za-z0-9]', '', 'g')) FROM unnest($4::text[]) p)))`,
			c.ID, live, removed, skipped)
		if err != nil {
			return err
		}
		r.Archived = int(ct.RowsAffected())
		return nil
	})
	return r, err
}

// gone returns the linked ids master data no longer has. An id missing from the
// list is checked against a second read: the first is paged, and a truck can be
// linked or another one deleted while it runs.
func (s *Syncer) gone(ctx context.Context, c tenantdir.Tenant, incoming []string) ([]string, error) {
	var missing []string
	err := db.Tx(ctx, s.pool, c.ID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT master_data_id FROM vehicles
			 WHERE tenant_id = $1 AND master_data_id IS NOT NULL AND NOT (master_data_id = ANY($2::text[]))`,
			c.ID, incoming)
		if err != nil {
			return err
		}
		missing, err = pgx.CollectRows(rows, pgx.RowTo[string])
		return err
	})
	if err != nil || len(missing) == 0 {
		return nil, err
	}
	again, err := s.md.ListVehicles(ctx, c.CompanyID)
	if err != nil || len(again) == 0 {
		return nil, err
	}
	return slices.DeleteFunc(missing, func(id string) bool {
		return slices.ContainsFunc(again, func(v mdclient.Vehicle) bool { return v.ID == id && !v.Deleted })
	}), nil
}
