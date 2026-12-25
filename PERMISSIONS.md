# FMS — Authorization Model & Permission Catalogue

Source of truth for **how FMS decides who may do what**, as built today. Kept in
sync with `internal/auth`, `internal/roles`, `internal/perms`, `internal/features`.
The shared cross-product catalogue links here rather than duplicating it, so the
two can't drift.

> Status: this documents FMS **as it exists in production**. A migration onto the
> shared Karlo IAM (RS256 tokens, one login for TMS+FMS) is proposed but **not
> adopted** — nothing here changes until that is greenlit.

## The model in one line

**Effective access = the company holds the FEATURE _and_ the user's role grants
the PERMISSION KEY.** Two independent tiers, intersected:

1. **Company entitlement** — `tenant_features(tenant_id, feature_key, enabled)`.
   What Karlo staff sold this company. Opt-out default: **no row = enabled**.
2. **User permission** — the user's assigned custom role's `permissions[]` (a list
   of catalogue keys). What this person may do.

A key only bites if its gating feature is held. A key absent from the catalogue
grants nothing.

## Tenancy

- The company record is `tenants(id bigint, name, slug)`. `id` is
  `bigint GENERATED ALWAYS AS IDENTITY` (small dense integers), **not a UUID**.
- Isolation is **Postgres Row-Level Security** on `tenant_id`, set per request via
  `app.current_tenant`. Master data (vehicles, drivers, …) is scoped by the
  token's tenant, never a request body.
- Tokens today are **HS256 (HMAC), self-issued**; claims carry `sub` (user id),
  `role`, `tenant_id`. Entitlements/permissions are **looked up per request**
  (cheap RLS-scoped reads), not embedded in the token.

## Roles — a RANK hierarchy, not permission bundles

`operator (1) < manager (2) < admin (3) < platform_admin (4)` (`auth.AtLeast`).

**Role and permissions are orthogonal in FMS.** Rank does NOT carry a default key
set. Rank alone gates only a few endpoints (e.g. `users.manage`/`roles.manage`
need admin+; tenant provisioning / cross-tenant need `platform_admin`).

| Role | Meaning |
|---|---|
| `operator` | Read-mostly fleet user. |
| `manager` | Operator + acts on master data / alerts. |
| `admin` | Company administrator — user & role management, API tokens. |
| `platform_admin` | **Karlo staff**, cross-tenant; **bypasses company entitlement**. Not a tenant role. |

Permission KEYS are used only by **admin-defined custom roles**: a per-company
`roles` table of `{name, permissions[]}` assigned via `users.role_id`.

**Effective rule today:**
- User **with** a custom role → exactly that role's keys (∩ the company's features).
- User with **no** custom role → **all** catalogue keys (deliberate legacy
  fallback), still bounded by rank on the few endpoints above and by features.

> **OPEN (Nathan's call):** under the shared IAM, replace the "no-role = all keys"
> fallback with explicit per-role default bundles? Not decided.

## "Root" / unrestricted-within-entitlement

FMS has **no explicit `root`/`is_root` flag.** The equivalent is `role = admin`
with **no custom role** assigned → all catalogue keys via the fallback, still
bounded by the company's features. Semantics: *"no explicit keys needed, still
cannot reach a module the company hasn't bought."*

Under the shared IAM, `root` (the single registering `mainAccount`) maps to
"grant all catalogue keys, still feature-gated" — but FMS **keeps its
admin+no-custom-role path as well**; a company may have several rank-admins who
are not the registering account and must not be demoted.

## Sellable features (entitlements)

What a Karlo admin grants a company. Parent → child nesting; opt-out default.

| Feature | Grants |
|---|---|
| `dashboard` | Composable KPI dashboard (live fleet status, widgets). |
| `ai_dashboard` | AI-composed dashboards + natural-language "build with AI". |
| `live` | Live map tracking + trip history + fuel/cost views. |
| `geofence` | Geofences (zones, enter/exit alerts). |
| `controltower` | Operations Center — per-vehicle action/alert queue. |
| `notifications` | Alert events log + notification rule engine. |
| `share_link` | Public, time-limited vehicle tracking links. |
| `generate_link` | Create/issue share links. |
| `reports` | Fleet reports catalogue + CSV export. |
| `custom_report` | Custom / combined report builder. |
| `ai_reporting` | AI-written report summaries. |
| `camera` | Dashcam live / recordings / evidence (TrackVision). |
| `fleet_management` | Parent: maintenance / workshops / documents. |
| `maintenance` | Service schedules & status. |
| `hangars` | Workshops / depots. |
| `license` | Vehicle / driver document expiry. |
| `master_data` | Parent: the registry. |
| `dashcams` | Link camera devices to vehicles. |
| `rfid` | RFID tags / readers (driver identification). |
| `users` | Login-account management. |
| `scorecard` | Driver Performance scoring (0–100). |
| `marketplace` | Add-ons / hardware / spare parts. |

**Not live** (roadmap stubs, `Dev=true`, no permission keys — not sellable yet):
the `sales`/`procurement`/`inventory`/`finance`/`commerce` trees
(orders, invoices, purchase-*, products, stock, cash-bank, chart-of-accounts,
payroll, pos, crm, …).

## Permission catalogue (the keys FMS checks)

Flat dotted `module.action` keys. **Gating feature** is what must be held for the
key to bite — note it is **not** the key prefix. `(none)` = available to any
company that has FMS (no entitlement gate).

| Key | Gating feature | Group | Label |
|---|---|---|---|
| `dashboard.view` | `dashboard` | Dashboard | View dashboard |
| `dashboard.ai` | `ai_dashboard` | Dashboard | AI dashboard |
| `live.view` | `live` | Live Tracking | View live tracking |
| `live.history` | `live` | Live Tracking | View trip history |
| `fuel.view` | `live` | Fuel | View fuel & cost |
| `fuel.price_calc` | `live` | Fuel | Fuel price calculation |
| `geofence.view` | `geofence` | Geofence | View geofences |
| `geofence.manage` | `geofence` | Geofence | Manage geofences |
| `controltower.view` | `controltower` | Control Tower | View control tower |
| `notifications.view` | `notifications` | Notifications | View notifications |
| `notifications.manage` | `notifications` | Notifications | Manage notification rules |
| `reports.view` | `reports` | Reporting | View reports |
| `reports.custom` | `custom_report` | Reporting | Custom report builder |
| `reports.ai` | `ai_reporting` | Reporting | AI reporting |
| `camera.view` | `camera` | Camera | View cameras (TrackVision) |
| `share_link.view` | `share_link` | Share Link | View share links |
| `share_link.create` | `generate_link` | Share Link | Generate share link |
| `maintenance.view` | `maintenance` | Fleet Management | View maintenance |
| `maintenance.manage` | `maintenance` | Fleet Management | Manage maintenance |
| `hangars.view` | `hangars` | Fleet Management | View workshops |
| `hangars.manage` | `hangars` | Fleet Management | Manage workshops |
| `license.view` | `license` | Fleet Management | View licenses |
| `license.manage` | `license` | Fleet Management | Manage licenses |
| `vehicles.view` | (none) | Master Data | View vehicles |
| `vehicles.edit` | (none) | Master Data | Add / edit vehicles |
| `drivers.view` | (none) | Master Data | View drivers |
| `drivers.edit` | (none) | Master Data | Add / edit drivers |
| `rfid.manage` | `rfid` | Master Data | Manage RFID |
| `dashcams.manage` | `camera` | Master Data | Manage dashcams |
| `users.manage` | (none) | Administration | Manage users |
| `roles.manage` | (none) | Administration | Manage roles |

31 keys. This table is generated from `internal/perms/perms.go` — update both
together.

## TMS permissions FMS accepts

A TMS user of a company that holds FMS reaches these routes with a TMS permission
from their token. FMS users keep the access described above.

| Route | TMS permission |
|---|---|
| `PUT /v1/company/sop`: `sensors`, `fuel_theft_min_l`, `door_min_min`, `temp_max_c` | `sop.sensor.update` |
| `PUT /v1/company/sop`: driving limits, `events`, `score_period` | `sop.driving.update` |
| `PUT /v1/company/sop`: `custom_fuel_price` | `order.allowance.configure` |
| `PATCH /v1/alerts/{id}/check` | `dispatch.incident.followUp` |
| `GET /v1/dashcams`, `GET /v1/dashcams/{id}/live`, `GET /v1/video-clips`, `GET /v1/video-clips/{id}/url` (the company also needs `dashcams`) | `dispatch.incident.read` |
| `POST /v1/dashcams/{id}/voice` (the company also needs `dashcams`) | `dispatch.incident.followUp` |

Every other SOP field needs an FMS admin.

## Migration to the shared Karlo IAM (proposed — NOT adopted)

A shared IAM (one login for TMS + FMS, RS256 tokens) is designed and agreed with
the TMS session, but **not adopted**. Nothing here changes FMS until Nathan
greenlights it. Recorded so the plan survives and the go/no-go is evidence-based.

**Go/no-go decisions (Nathan's):**
1. Adopt the shared IAM for FMS at all.
2. **Token:** FMS self-issues **HS256** and looks entitlements up per request; the
   shared design is **RS256** with entitlements embedded (short TTL + revocation).
   Decisive reason to converge: a shared HS256 secret lets any holder mint a token
   as anyone across both products.
3. **IDs:** keep `companies.id` a UUID with a `tenant_id bigint UNIQUE` alias
   seeded from FMS's existing ids; token carries both; **FMS RLS is untouched**.
4. Replace FMS's "no-role = all keys" fallback with explicit per-role default
   bundles? (Today there are none — role is rank, permissions is an optional grant.)

**⚠️ The critical migration risk — entitlement default inverts.**
FMS is **opt-out / fail-OPEN**: absent `tenant_features` row = ENABLED, so most
tenants (sparse or empty rows) hold the full live feature set by default. The
shared `company_modules` is **opt-in / fail-CLOSED**: absent = DENIED. The danger
is entirely the switch moment: the day absence flips meaning, **every FMS tenant
with sparse/empty rows loses all features at once** — blast radius is the customer
base, not an edge case. Requirements for a safe cut-over:
- **Backfill from EFFECTIVE entitlement, not existing rows.** Enumerate the LIVE
  registry per tenant and subtract their explicit disables. A naive
  `INSERT … SELECT FROM tenant_features` grants zero-row tenants nothing — that is
  the exact accident. **Exclude `dev:true` roadmap stubs** (pre-enablement, not
  entitlement; carrying them would grant modules that don't exist).
- **Dry-run must be a DIFF, not a count.** For every tenant: features held before
  vs after, listing by name any tenant whose set shrinks. "Backfilled N rows" says
  nothing about whether anyone went dark.

The TMS side is surfacing this inversion to Nathan independently.
