-- name: GetEmailTrust :one
-- What organization org_id may say about the user with email; domain is the
-- domain of email. Only werbot_system sees the domains and memberships of the
-- other organizations: run it under dbx.System.
SELECT EXISTS (SELECT 1 FROM org_domain d WHERE d.domain = @domain AND d.verified_at IS NOT NULL AND d.org_id = @org_id) AS domain_here,
    EXISTS (SELECT 1 FROM org_domain d WHERE d.domain = @domain AND d.verified_at IS NOT NULL AND d.org_id <> @org_id) AS domain_elsewhere,
    EXISTS (SELECT 1 FROM membership m JOIN users u ON u.id = m.user_id WHERE lower(u.email) = @email AND m.org_id = @org_id) AS member,
    EXISTS (SELECT 1 FROM membership m JOIN users u ON u.id = m.user_id WHERE lower(u.email) = @email AND m.org_id = @org_id
        AND m.support_request_id IS NOT NULL) AS support,
    EXISTS (SELECT 1 FROM membership m JOIN users u ON u.id = m.user_id WHERE lower(u.email) = @email AND m.org_id <> @org_id) AS other_membership,
    EXISTS (SELECT 1 FROM users u WHERE lower(u.email) = @email AND u.instance_admin) AS instance_admin,
    EXISTS (SELECT 1 FROM users u WHERE lower(u.email) = @email AND u.email_verified_at IS NULL
        AND (u.password_hash <> '' OR EXISTS (SELECT 1 FROM membership m WHERE m.user_id = u.id AND m.org_id <> @org_id))) AS unproved,
    (SELECT count(*) FROM (SELECT 1 FROM organization LIMIT 2) o) = 1 AS only_org;

-- name: DomainVerified :one
-- It reads no account, so its answer and its time are the same whether or not an address
-- under domain has one.
SELECT EXISTS (SELECT 1 FROM org_domain WHERE domain = @domain AND verified_at IS NOT NULL AND org_id = @org_id);
