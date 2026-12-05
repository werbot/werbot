-- name: ListOrganizationIDs :many
-- Every organization of the installation, for the module connectors' identity
-- providers on the login page.
SELECT id FROM organization ORDER BY id;
