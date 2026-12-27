-- name: DisabledMembers :one
-- An expired member counts as disabled, and so does one of people who is no member
-- (any more): a policy denies them all. One row, so a policy snapshot reads it in one
-- round trip (ReadInOrg).
SELECT coalesce(array_agg(d.id ORDER BY d.id), '{}')::uuid[] FROM (
    SELECT m.user_id AS id FROM membership m
    WHERE m.org_id = @org_id AND (m.disabled_at IS NOT NULL OR m.expires_at <= now())
    UNION
    (SELECT unnest(@people::uuid[]) EXCEPT SELECT m.user_id FROM membership m WHERE m.org_id = @org_id)
) d;
