-- +goose Up
-- The organization's SSH CAs of stage 23: "target" signs the per-session user
-- certificates the gateway logs in to targets with, "host" signs the host
-- certificates of enrolled hosts. The user CA stays in org_ssh_ca (stage 9).
-- Seeds are sealed by secretbox; rows are created lazily.
CREATE TABLE org_ca (
    org_id uuid NOT NULL REFERENCES organization(id) ON DELETE CASCADE,
    purpose text NOT NULL CHECK (purpose IN ('target', 'host')),
    generation int NOT NULL DEFAULT 1,
    ciphertext bytea NOT NULL,
    key_id text NOT NULL,
    public_key text NOT NULL,
    next_ciphertext bytea,
    next_key_id text,
    next_public_key text,
    rotation_state text NOT NULL DEFAULT 'standby' CHECK (rotation_state IN ('standby', 'rotating')),
    rotation_started_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, purpose),
    CHECK ((rotation_state = 'rotating') = (next_public_key IS NOT NULL)),
    CHECK ((rotation_state = 'rotating') = (rotation_started_at IS NOT NULL)),
    CHECK ((next_ciphertext IS NULL) = (next_public_key IS NULL) AND (next_key_id IS NULL) = (next_public_key IS NULL))
);
-- Only the host CA keys are in the gateway snapshot.
CREATE TRIGGER org_ca_changed_insert AFTER INSERT ON org_ca
    FOR EACH ROW WHEN (NEW.purpose = 'host') EXECUTE FUNCTION werbot_notify_org_changed();
CREATE TRIGGER org_ca_changed_update AFTER UPDATE ON org_ca
    FOR EACH ROW WHEN (NEW.purpose = 'host' AND (OLD.public_key IS DISTINCT FROM NEW.public_key
        OR OLD.next_public_key IS DISTINCT FROM NEW.next_public_key))
    EXECUTE FUNCTION werbot_notify_org_changed();

-- +goose Down
DROP TABLE org_ca;
