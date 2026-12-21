-- name: RecordSubject :one
-- Inserts the row of one subject and day; it never waits for another
-- transaction. ON CONFLICT alone would wait for one that inserted the same
-- key and is still open, so whoever does not get the lock leaves the row to
-- its holder. A human needs a membership in the organization. existed: the
-- row was there before; it is of an ended transaction or of this one.
WITH have AS (
    SELECT 1 FROM usage_daily u
    WHERE u.org_id = @org_id AND u.day = @day AND u.kind = @kind AND u.subject_id = @subject_id
), ins AS (
    INSERT INTO usage_daily (org_id, day, kind, subject_id)
    SELECT @org_id, @day, @kind, @subject_id
    WHERE NOT EXISTS (SELECT 1 FROM have)
      AND (@kind <> 'human' OR EXISTS (SELECT 1 FROM membership m WHERE m.org_id = @org_id AND m.user_id = @subject_id))
      AND pg_try_advisory_xact_lock(hashtextextended(@lock_key::text, 0))
    ON CONFLICT DO NOTHING
    RETURNING 1
)
SELECT pg_current_xact_id() AS xid, EXISTS (SELECT 1 FROM have) AS existed, EXISTS (SELECT 1 FROM ins) AS inserted;

-- name: CountActive :one
SELECT count(DISTINCT subject_id) FILTER (WHERE kind = 'human') AS humans,
    count(DISTINCT subject_id) FILTER (WHERE kind = 'agent') AS agents
FROM usage_daily
WHERE org_id = @org_id AND day BETWEEN @from_day AND @to_day;

-- name: ListSubjects :many
-- People first, then the last active first. A person who left the
-- organization and a deleted agent have no name, also for werbot_system.
SELECT s.kind, s.subject_id, coalesce(u.name, a.name, '')::text AS name, s.last_day::date AS last_day
FROM (SELECT d.kind, d.subject_id, max(d.day) AS last_day FROM usage_daily d
      WHERE d.org_id = @org_id AND d.day BETWEEN @from_day AND @to_day
      GROUP BY d.kind, d.subject_id) s
LEFT JOIN membership m ON s.kind = 'human' AND m.org_id = @org_id AND m.user_id = s.subject_id
LEFT JOIN users u ON u.id = m.user_id
LEFT JOIN agent a ON s.kind = 'agent' AND a.org_id = @org_id AND a.id = s.subject_id
ORDER BY s.kind DESC, s.last_day DESC, s.subject_id;

-- name: Prune :exec
-- The job (dbx.System): rows of every organization older than the retention.
DELETE FROM usage_daily WHERE day < @before;
