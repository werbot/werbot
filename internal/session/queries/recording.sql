-- name: FindRecordings :many
-- The finished recordings of the organization of any of the sessions, users
-- or resources whose [started_at, ended_at] intersects (after, before); a
-- NULL bound is open. A recording ends when it was finished (verified_at), if
-- its session ended before: the server ends the session of a silent gateway,
-- which goes on and sends the rest later.
SELECT r.session_id, r.org_id, s.user_id, s.resource_id, s.started_at,
       coalesce(greatest(s.ended_at, r.verified_at), s.started_at)::timestamptz AS ended_at,
       r.chunks, r.chunk_versions, r.manifest_version, r.store, r.enc_version, r.enc_key,
       coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l
                 WHERE l.resource_id = s.resource_id AND l.org_id = r.org_id), '{}')::jsonb AS labels
FROM recording r
JOIN session s ON s.id = r.session_id AND s.org_id = r.org_id
WHERE r.org_id = @org_id AND r.manifest_signature IS NOT NULL
  AND (s.id = ANY(@session_ids::uuid[]) OR s.user_id = ANY(@user_ids::uuid[]) OR s.resource_id = ANY(@resource_ids::uuid[]))
  AND (sqlc.narg('after')::timestamptz IS NULL OR coalesce(greatest(s.ended_at, r.verified_at), s.started_at) > sqlc.narg('after'))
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
-- One that is blocked or to be deleted keeps its recordings: it can come back.
SELECT o.id FROM organization o
WHERE o.state IN ('active', 'suspended') AND EXISTS (SELECT 1 FROM recording r WHERE r.org_id = o.id)
ORDER BY random();

-- name: RecordingRetentionCutoff :many
-- The recordings of the organization whose last data came before it are due: now minus
-- the shorter of its recording_retention and the plan's keep_secs (0: the plan
-- sets none). No row: neither sets one, recordings are kept for ever.
SELECT (sqlc.arg('now')::timestamptz - k.keep)::timestamptz AS before
FROM (SELECT least((SELECT recording_retention FROM org_setting WHERE org_id = @org_id),
                   make_interval(secs => nullif(@keep_secs::float8, 0))) AS keep) k
WHERE k.keep IS NOT NULL;

-- name: MarkRecordingDeleting :execrows
-- Only a recording that has the chunks and the manifest, or none, that were read
-- before, and that nobody writes now: later objects need the row. Its session is over with
-- the end that was read: a later one starts its age anew, and a lost one (lost_at) can come
-- back, unless its instance is deleted.
UPDATE recording SET deleting_at = now()
WHERE session_id = (SELECT r.session_id FROM recording r
                    WHERE r.session_id = @session_id AND r.org_id = @org_id
                      AND r.chunks = @chunks AND (r.manifest_version IS NOT NULL) = @finished::bool
                      AND EXISTS (SELECT 1 FROM session s WHERE s.id = r.session_id AND s.org_id = r.org_id
                                    AND s.ended_at = @session_ended::timestamptz AND (s.lost_at IS NULL OR s.gateway_instance_id IS NULL))
                    FOR UPDATE SKIP LOCKED);

-- name: UnmarkRecording :execrows
-- Only a mark older than stale_secs: a younger one can be that of a pass which deletes now.
UPDATE recording SET deleting_at = NULL, incomplete_at = CASE WHEN @whole::bool THEN incomplete_at ELSE coalesce(incomplete_at, now()) END
WHERE session_id = @session_id AND org_id = @org_id AND deleting_at < now() - make_interval(secs => @stale_secs::float8);

-- name: DeleteRecordings :execrows
-- A mark keeps later chunks away, so the objects that were deleted are all there were. A
-- row without it is kept: another run took the mark because of a hold.
DELETE FROM recording WHERE org_id = @org_id AND session_id = ANY(@session_ids::uuid[]) AND deleting_at IS NOT NULL;
