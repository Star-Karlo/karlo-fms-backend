-- name: ListTrackingLinks :many
SELECT * FROM tracking_links
WHERE (sqlc.narg('q')::text IS NULL OR name ILIKE '%' || sqlc.narg('q') || '%')
ORDER BY created_at DESC
LIMIT sqlc.arg('lim') OFFSET sqlc.arg('off');

-- name: CountTrackingLinks :one
SELECT count(*) FROM tracking_links
WHERE (sqlc.narg('q')::text IS NULL OR name ILIKE '%' || sqlc.narg('q') || '%');

-- name: GetTrackingLink :one
SELECT * FROM tracking_links WHERE id = $1;

-- name: CreateTrackingLink :one
INSERT INTO tracking_links (tenant_id, token, name, note, status, expires_at, show_fields, vehicle_ids, access_code)
VALUES ($1, $2, $3, NULLIF(sqlc.narg('note')::text, ''), COALESCE(sqlc.narg('status'),'active'), $4,
        COALESCE(sqlc.narg('show_fields')::jsonb, '{}'::jsonb), COALESCE(sqlc.narg('vehicle_ids')::jsonb, '[]'::jsonb),
        sqlc.narg('access_code'))
RETURNING *;

-- name: UpdateTrackingLink :one
-- Never touches token or access_code: the link and its code stay the same on edit.
-- An empty note clears it; NULL keeps it.
UPDATE tracking_links
SET name        = COALESCE(sqlc.narg('name'), name),
    note        = NULLIF(COALESCE(sqlc.narg('note'), note), ''),
    status      = COALESCE(sqlc.narg('status'), status),
    expires_at  = COALESCE(sqlc.narg('expires_at'), expires_at),
    show_fields = COALESCE(sqlc.narg('show_fields')::jsonb, show_fields),
    vehicle_ids = COALESCE(sqlc.narg('vehicle_ids')::jsonb, vehicle_ids)
WHERE id = $1
RETURNING *;

-- name: DeleteTrackingLink :exec
DELETE FROM tracking_links WHERE id = $1;

-- name: GetTrackingLinkByToken :one
-- Public lookup (no tenant scope) — used by the share endpoint.
SELECT * FROM tracking_links WHERE token = $1;

-- name: LockTrackingLink :one
-- Serialises unlock attempts on one link so parallel guesses are counted one at a time.
SELECT id FROM tracking_links WHERE id = $1 FOR UPDATE;

-- name: ListPlates :many
SELECT id, license_plate FROM vehicles WHERE id = ANY(sqlc.arg('ids')::bigint[]);

-- name: CreateTrackingLinkSession :exec
INSERT INTO tracking_link_sessions (tenant_id, link_id, token_hash, expires_at)
VALUES ($1, $2, $3, $4);

-- name: GetTrackingLinkSession :one
SELECT expires_at FROM tracking_link_sessions
WHERE token_hash = $1 AND link_id = $2 AND expires_at > now();

-- name: AddTrackingLinkAccess :exec
-- clock_timestamp, not now(): rows must be ordered by when the link lock was
-- held, not by when their transactions began.
INSERT INTO tracking_link_access_logs (tenant_id, link_id, ip, user_agent, result, blocked_until, created_at)
VALUES ($1, $2, $3, $4, $5, $6, clock_timestamp());

-- name: AccessBlockState :one
-- For one link and IP: the latest block, and the wrong tries in the last 15
-- minutes since that IP's last open or block.
SELECT
  (SELECT max(b.blocked_until) FROM tracking_link_access_logs b
     WHERE b.link_id = sqlc.arg('link_id') AND b.ip = sqlc.arg('ip'))::timestamptz AS blocked_until,
  (SELECT count(*) FROM tracking_link_access_logs w
     WHERE w.link_id = sqlc.arg('link_id') AND w.ip = sqlc.arg('ip') AND w.result = 'wrong_code'
       AND w.created_at > clock_timestamp() - interval '15 minutes'
       AND w.created_at > COALESCE((
         SELECT max(r.created_at) FROM tracking_link_access_logs r
         WHERE r.link_id = sqlc.arg('link_id') AND r.ip = sqlc.arg('ip')
           AND (r.result = 'opened' OR r.blocked_until IS NOT NULL)), '-infinity'::timestamptz))::bigint AS wrong_tries;

-- name: ListTrackingLinkAccess :many
SELECT id, ip, user_agent, result, created_at FROM tracking_link_access_logs
WHERE link_id = $1
ORDER BY created_at DESC, id DESC
LIMIT 500;

-- name: TrackingLinkAccessTotals :one
SELECT count(*)::bigint AS total,
       count(DISTINCT ip)::bigint AS unique_ips,
       count(*) FILTER (WHERE result = 'opened')::bigint AS opened
FROM tracking_link_access_logs
WHERE link_id = $1;
