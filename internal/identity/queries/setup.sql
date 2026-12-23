-- name: LockSetup :exec
SELECT pg_advisory_xact_lock(@key::bigint);

-- name: SetupState :one
SELECT (setup_at IS NOT NULL)::bool AS done, EXISTS (SELECT 1 FROM users) AS accounts FROM installation;

-- name: MarkSetUp :execrows
-- No row: the setup is refused. There is an account, or the installation was set up
-- before and again is false.
UPDATE installation SET setup_at = now()
WHERE NOT EXISTS (SELECT 1 FROM users) AND (setup_at IS NULL OR @again::bool);
