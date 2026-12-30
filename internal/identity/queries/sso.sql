-- name: GetLoginOrg :one
-- The organization an email with domain signs in to before the user is known:
-- the one that verified the domain, else the only one of the installation. It
-- reads no user and no membership.
SELECT org_id, sso_enforced FROM org_setting WHERE org_id = coalesce(
    (SELECT d.org_id FROM org_domain d WHERE d.domain = @domain AND d.verified_at IS NOT NULL),
    (SELECT (array_agg(o.id))[1] FROM (SELECT id FROM organization LIMIT 2) o HAVING count(*) = 1));
