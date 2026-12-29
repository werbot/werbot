-- +goose Up
-- A child loses its parent only when whoever runs the server detaches it: as werbot_system,
-- in a transaction whose setting werbot.detach_org names this child. Anybody else is refused
-- as before, and nobody gives a child another parent.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION werbot_org_parent_check() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.parent_id IS NOT DISTINCT FROM OLD.parent_id THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.parent_id IS NOT NULL THEN
        IF NEW.parent_id IS NULL AND current_user = 'werbot_system'
            AND current_setting('werbot.detach_org', true) = OLD.id::text THEN
            RETURN NEW;
        END IF;
        RAISE EXCEPTION 'an organization keeps its parent' USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.parent_id IS NULL THEN
        RETURN NEW;
    END IF;
    PERFORM FROM organization WHERE id = NEW.parent_id AND parent_id IS NULL FOR SHARE;
    IF NOT FOUND OR EXISTS (SELECT 1 FROM organization WHERE parent_id = NEW.id) THEN
        RAISE EXCEPTION 'organization hierarchy is one level' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION werbot_org_parent_check() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.parent_id IS NOT DISTINCT FROM OLD.parent_id THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE' AND OLD.parent_id IS NOT NULL THEN
        RAISE EXCEPTION 'an organization keeps its parent' USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.parent_id IS NULL THEN
        RETURN NEW;
    END IF;
    PERFORM FROM organization WHERE id = NEW.parent_id AND parent_id IS NULL FOR SHARE;
    IF NOT FOUND OR EXISTS (SELECT 1 FROM organization WHERE parent_id = NEW.id) THEN
        RAISE EXCEPTION 'organization hierarchy is one level' USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
