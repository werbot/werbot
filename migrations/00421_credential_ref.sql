-- +goose Up
-- A credential holds exactly one of a sealed value (ciphertext, key_id) and a
-- vault:// reference resolved by the gateway per session; ssh_ca may hold
-- neither. Credential changes notify the organization: the snapshot lists the
-- resources of each secret store.
ALTER TABLE credential
    ALTER COLUMN ciphertext DROP NOT NULL,
    ALTER COLUMN key_id DROP NOT NULL,
    ADD COLUMN ref text NULL CHECK (ref IS NULL OR (ref LIKE 'vault://%' AND length(ref) <= 1024)),
    ADD CONSTRAINT credential_value_xor_ref
        CHECK (num_nonnulls(ciphertext, ref) = 1 OR (kind = 'ssh_ca' AND num_nonnulls(ciphertext, ref) = 0)),
    ADD CONSTRAINT credential_key_with_ciphertext CHECK ((ciphertext IS NULL) = (key_id IS NULL));
CREATE TRIGGER credential_org_changed AFTER INSERT OR UPDATE OR DELETE ON credential
    FOR EACH ROW EXECUTE FUNCTION werbot_notify_org_changed();

-- +goose Down
-- NOT NULL comes back only when every credential holds a sealed value.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM credential WHERE ref IS NOT NULL OR ciphertext IS NULL) THEN
        RAISE EXCEPTION 'credential refs exist';
    END IF;
END;
$$;
-- +goose StatementEnd
DROP TRIGGER credential_org_changed ON credential;
ALTER TABLE credential
    DROP CONSTRAINT credential_key_with_ciphertext,
    DROP CONSTRAINT credential_value_xor_ref,
    DROP COLUMN ref,
    ALTER COLUMN ciphertext SET NOT NULL,
    ALTER COLUMN key_id SET NOT NULL;
