-- name: ListVoiceTemplates :many
SELECT id, text, created_by_name, created_at FROM dashcam_voice_templates ORDER BY created_at, id;

-- name: CreateVoiceTemplate :one
INSERT INTO dashcam_voice_templates (tenant_id, text, created_by, created_by_name)
VALUES (@tenant_id, @text, sqlc.narg('created_by'), sqlc.narg('created_by_name'))
RETURNING id, text, created_by_name, created_at;

-- name: DeleteVoiceTemplate :execrows
DELETE FROM dashcam_voice_templates WHERE id = $1;
