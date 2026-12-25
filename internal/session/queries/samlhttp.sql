-- The public SAML routes (К3): nobody is signed in, the organization comes
-- from the path.

-- name: SAMLConsole :one
-- The only console of the organization with this entity ID and, when acs_url is
-- not empty, this ACS URL; no row when there is none or several.
-- ponytail: reads every resource of the organization, an index on the entity ID
-- when that gets slow (1.3 ms with 20 000 resources).
SELECT (array_agg(id))[1]::uuid AS id FROM resource
WHERE org_id = @org_id AND type IN ('gcp_console', 'azure_portal') AND config->>'spEntityId' = @issuer::text
  AND (@acs_url::text = '' OR config->>'acsUrl' = @acs_url::text)
HAVING count(*) = 1;
