-- +goose Up
-- bound_to: the marks of the database and of the address for which this installation is
-- confirmed (internal/system/binding.go). NULL: a server records them at its next start;
-- {}: nothing was confirmed yet. stopped: since when a server is held, and the marks it
-- saw. Only werbot_system writes both, as every column of this table (00761).
--
-- One of the marks is the number (OID) of this table. A migration must never create the
-- table again or rename another one to its name: every installation would stop at its
-- update (TestInstallationTableKeepsOID).
ALTER TABLE installation
    ADD COLUMN bound_to jsonb NULL,
    ADD COLUMN stopped jsonb NULL;

-- +goose Down
ALTER TABLE installation
    DROP COLUMN stopped,
    DROP COLUMN bound_to;
