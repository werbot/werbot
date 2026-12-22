-- name: FindRecordings :many
-- The finished recordings of the organization of any of the sessions, users
-- or resources whose [started_at, ended_at] intersects (after, before); a
-- NULL bound is open. A recording finished before its session ended ends
-- when it was finished (verified_at).
SELECT r.session_id, r.org_id, s.user_id, s.resource_id, s.started_at,
       coalesce(s.ended_at, r.verified_at, s.started_at)::timestamptz AS ended_at,
       r.chunks, r.chunk_versions, r.manifest_version, r.store, r.enc_version, r.enc_key,
       coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l
                 WHERE l.resource_id = s.resource_id AND l.org_id = r.org_id), '{}')::jsonb AS labels
FROM recording r
JOIN session s ON s.id = r.session_id AND s.org_id = r.org_id
WHERE r.org_id = @org_id AND r.manifest_signature IS NOT NULL
  AND (s.id = ANY(@session_ids::uuid[]) OR s.user_id = ANY(@user_ids::uuid[]) OR s.resource_id = ANY(@resource_ids::uuid[]))
  AND (sqlc.narg('after')::timestamptz IS NULL OR coalesce(s.ended_at, r.verified_at, s.started_at) > sqlc.narg('after'))
  AND (sqlc.narg('before')::timestamptz IS NULL OR s.started_at < sqlc.narg('before'))
ORDER BY s.started_at, s.id;

-- name: RecordingObject :one
-- What a recording knows about its chunk seq and its manifest object.
SELECT store, enc_version, chunks, coalesce(chunk_versions[sqlc.arg('seq')::int + 1], '')::text AS chunk_version, manifest_version
FROM recording
WHERE session_id = @session_id AND org_id = @org_id;

-- name: SetRecordingRetainUntil :exec
-- A lock never shortens the time a recording is kept until.
UPDATE recording
SET retain_until = greatest(coalesce(retain_until, @retain_until::timestamptz), @retain_until::timestamptz)
WHERE session_id = @session_id AND org_id = @org_id;

-- Recording retention (recording.retention). A system job that takes one
-- organization at a time.

-- name: RecordingRetentionOrgs :many
-- The organizations with recordings, in random order: none is always the last.
SELECT o.id FROM organization o
WHERE EXISTS (SELECT 1 FROM recording r WHERE r.org_id = o.id)
ORDER BY random();

-- name: RecordingRetentionCutoff :many
-- The recordings of the organization that ended before it are due: now minus
-- the shorter of its recording_retention and the plan's keep_secs (0: the plan
-- sets none). No row: neither sets one, recordings are kept for ever.
SELECT (sqlc.arg('now')::timestamptz - k.keep)::timestamptz AS before
FROM (SELECT least((SELECT recording_retention FROM org_setting WHERE org_id = @org_id),
                   make_interval(secs => nullif(@keep_secs::float8, 0))) AS keep) k
WHERE k.keep IS NOT NULL;

-- name: RetentionCandidates :many
-- One page of the recordings of the organization due for deletion at now,
-- after the (ended_at, session_id) cursor: retain_until passed, or no
-- retain_until and the session ended before the cutoff (NULL: none is due by
-- age). left_out are the stores and data keys whose recordings the pass leaves
-- as they are. The columns are those of FindRecordings.
SELECT r.session_id, r.org_id, s.user_id, s.resource_id, s.started_at,
       coalesce(s.ended_at, r.verified_at, s.started_at)::timestamptz AS ended_at,
       r.chunks, r.chunk_versions, r.manifest_version, r.store, r.enc_version, r.enc_key,
       coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l
                 WHERE l.resource_id = s.resource_id AND l.org_id = r.org_id), '{}')::jsonb AS labels
FROM recording r
JOIN session s ON s.id = r.session_id AND s.org_id = r.org_id
WHERE r.org_id = @org_id AND s.ended_at IS NOT NULL
  AND ((r.retain_until IS NOT NULL AND r.retain_until <= sqlc.arg('now')::timestamptz)
    OR (r.retain_until IS NULL AND s.ended_at < sqlc.narg('before')::timestamptz))
  AND r.store <> ALL(@left_out::text[]) AND (r.enc_key IS NULL OR r.enc_key <> ALL(@left_out::text[]))
  AND (s.ended_at, r.session_id) > (@after_ended::timestamptz, @after_session::uuid)
ORDER BY s.ended_at, r.session_id
LIMIT @lim::int;

-- name: DeleteRecordings :execrows
DELETE FROM recording WHERE org_id = @org_id AND session_id = ANY(@session_ids::uuid[]);
