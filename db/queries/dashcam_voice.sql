-- name: ListVoiceTemplates :many
SELECT id, text, created_by_name, created_at FROM dashcam_voice_templates ORDER BY created_at, id;

-- name: CreateVoiceTemplate :one
INSERT INTO dashcam_voice_templates (tenant_id, text, created_by, created_by_name)
VALUES (@tenant_id, @text, sqlc.narg('created_by'), sqlc.narg('created_by_name'))
RETURNING id, text, created_by_name, created_at;

-- name: DeleteVoiceTemplate :execrows
DELETE FROM dashcam_voice_templates WHERE id = $1;

-- name: LastVoiceSlot :one
SELECT slot FROM dashcam_voice_messages WHERE dashcam_id = @dashcam_id ORDER BY created_at DESC, id DESC LIMIT 1;

-- name: TakeVoiceSlot :one
-- No row when the slot is busy, also with another company's message.
INSERT INTO dashcam_voice_messages (tenant_id, dashcam_id, vss_device_id, slot, created_by, created_by_name)
VALUES (@tenant_id, @dashcam_id, @vss_device_id, @slot, sqlc.narg('created_by'), sqlc.narg('created_by_name'))
ON CONFLICT DO NOTHING
RETURNING id;

-- name: SetVoiceIssued :exec
UPDATE dashcam_voice_messages SET package_no = @package_no::text, issue_job_id = @issue_job_id::text WHERE id = @id;

-- name: DeleteVoiceMessage :exec
DELETE FROM dashcam_voice_messages WHERE id = $1;

-- name: ListOpenVoiceMessages :many
SELECT id FROM dashcam_voice_messages
WHERE status IN ('delivering', 'playing') AND issue_job_id IS NOT NULL ORDER BY id;

-- name: LockOpenVoiceMessage :one
SELECT id, vss_device_id, slot, package_no, issue_job_id, play_job_id, status FROM dashcam_voice_messages
WHERE id = $1 AND status IN ('delivering', 'playing')
FOR UPDATE SKIP LOCKED;

-- name: SetVoiceStatus :exec
UPDATE dashcam_voice_messages SET status = @status, play_job_id = COALESCE(sqlc.narg('play_job_id'), play_job_id) WHERE id = @id;

-- name: DeleteOldVoiceMessages :exec
-- A message without a delivery job after 5 minutes was cut off while it was
-- sent; removing it frees its slot.
DELETE FROM dashcam_voice_messages
WHERE created_at < now() - interval '30 days'
   OR (status = 'delivering' AND issue_job_id IS NULL AND created_at < now() - interval '5 minutes');

-- name: ListVoiceMessages :many
SELECT id, status, created_by_name, created_at FROM dashcam_voice_messages
WHERE dashcam_id = @dashcam_id ORDER BY created_at DESC, id DESC LIMIT @max_rows;
