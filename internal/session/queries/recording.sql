-- name: FindRecordings :many
-- The finished recordings of the organization of any of the sessions, users
-- or resources whose [started_at, ended_at] intersects (after, before); a
-- NULL bound is open. A recording finished before its session ended ends
-- when it was finished (verified_at).
SELECT r.session_id, r.org_id, s.user_id, s.resource_id, s.started_at,
       coalesce(s.ended_at, r.verified_at, s.started_at)::timestamptz AS ended_at,
       r.chunks, r.chunk_versions, r.manifest_version,
       coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l
                 WHERE l.resource_id = s.resource_id AND l.org_id = r.org_id), '{}')::jsonb AS labels
FROM recording r
JOIN session s ON s.id = r.session_id AND s.org_id = r.org_id
WHERE r.org_id = @org_id AND r.manifest_signature IS NOT NULL
  AND (s.id = ANY(@session_ids::uuid[]) OR s.user_id = ANY(@user_ids::uuid[]) OR s.resource_id = ANY(@resource_ids::uuid[]))
  AND (sqlc.narg('after')::timestamptz IS NULL OR coalesce(s.ended_at, r.verified_at, s.started_at) > sqlc.narg('after'))
  AND (sqlc.narg('before')::timestamptz IS NULL OR s.started_at < sqlc.narg('before'))
ORDER BY s.started_at, s.id;

-- name: SetRecordingRetainUntil :exec
-- A lock never shortens the time a recording is kept until.
UPDATE recording
SET retain_until = greatest(coalesce(retain_until, @retain_until::timestamptz), @retain_until::timestamptz)
WHERE session_id = @session_id AND org_id = @org_id;

-- Recording retention (recording.retention). A system job over every
-- organization with recording_retention set.

-- name: RecordingRetentionOrgs :many
SELECT org_id, (now() - recording_retention)::timestamptz AS before
FROM org_setting
WHERE recording_retention IS NOT NULL;

-- name: RetentionCandidates :many
-- One page of the recordings due for deletion at now, of every organization,
-- after the (ended_at, session_id) cursor: retain_until passed, or no
-- retain_until and the organization's recording_retention elapsed. The
-- columns are those of FindRecordings.
SELECT r.session_id, r.org_id, s.user_id, s.resource_id, s.started_at,
       coalesce(s.ended_at, r.verified_at, s.started_at)::timestamptz AS ended_at,
       r.chunks, r.chunk_versions, r.manifest_version,
       coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l
                 WHERE l.resource_id = s.resource_id AND l.org_id = r.org_id), '{}')::jsonb AS labels
FROM recording r
JOIN session s ON s.id = r.session_id AND s.org_id = r.org_id
LEFT JOIN org_setting o ON o.org_id = r.org_id
WHERE s.ended_at IS NOT NULL
  AND ((r.retain_until IS NOT NULL AND r.retain_until <= sqlc.arg('now')::timestamptz)
    OR (r.retain_until IS NULL AND s.ended_at + o.recording_retention < sqlc.arg('now')::timestamptz))
  AND (s.ended_at, r.session_id) > (@after_ended::timestamptz, @after_session::uuid)
ORDER BY s.ended_at, r.session_id
LIMIT @lim::int;

-- name: DeleteRecordings :execrows
DELETE FROM recording WHERE org_id = @org_id AND session_id = ANY(@session_ids::uuid[]);
