-- +goose Up
-- support_access_request: an instance admin asks to work in an organization for a
-- short time, and an owner decides. expires_at: until when an owner can decide
-- (pending), else when the access ends or has ended. started_at counts for the
-- limit on emergency access, so nothing that has begun is without it.
-- requested_by, requester_name, requester_email: the account and what it was
-- called then. When the account is deleted the row stays as history of the
-- organization with the name, and the address is wiped, so the name must not be the
-- address. An open request keeps the account: the access has to end first.
-- granted_to: the person who has access now, for the foreign key of membership.
-- mail_failed_at: an owner did not get the message about it.
CREATE TABLE support_access_request (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    org_id uuid NOT NULL REFERENCES organization (id) ON DELETE CASCADE,
    requested_by uuid NULL REFERENCES users (id) ON DELETE SET NULL,
    requester_name text NOT NULL,
    requester_email text NOT NULL,
    reason text NOT NULL CHECK (length(reason) BETWEEN 10 AND 1000),
    ticket text NOT NULL DEFAULT '' CHECK (length(ticket) <= 256),
    role text NOT NULL CHECK (role IN ('admin', 'member')),
    duration interval NOT NULL CHECK (duration BETWEEN '15 minutes' AND '4 hours'),
    emergency boolean NOT NULL DEFAULT false,
    status text NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'approved', 'denied', 'expired', 'active', 'ended', 'revoked')),
    decided_by uuid NULL,
    decided_at timestamptz NULL,
    started_at timestamptz NULL,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    mail_failed_at timestamptz NULL,
    granted_to uuid NULL GENERATED ALWAYS AS (CASE WHEN status = 'active' THEN requested_by END) STORED,
    UNIQUE (id, org_id, granted_to, role),
    CONSTRAINT support_access_request_name CHECK (requester_email = '' OR lower(requester_name) <> lower(requester_email)),
    CONSTRAINT support_access_request_emergency CHECK (NOT emergency OR duration <= '1 hour'),
    CONSTRAINT support_access_request_started CHECK (started_at IS NOT NULL OR status NOT IN ('active', 'ended', 'revoked')),
    CONSTRAINT support_access_request_account CHECK (requested_by IS NOT NULL OR status NOT IN ('pending', 'active'))
);
CREATE UNIQUE INDEX support_access_open ON support_access_request (org_id, requested_by) WHERE status IN ('pending', 'active');
CREATE INDEX support_access_due ON support_access_request (expires_at) WHERE status IN ('pending', 'active');
CREATE INDEX support_access_org ON support_access_request (org_id, created_at DESC);
-- An emergency access looks for the last ones and for the last denials.
CREATE INDEX support_access_emergency ON support_access_request (org_id, started_at) WHERE emergency;
CREATE INDEX support_access_denied ON support_access_request (org_id, decided_at) WHERE status = 'denied';
-- Deleting an account looks for its requests.
CREATE INDEX support_access_requester ON support_access_request (requested_by) WHERE requested_by IS NOT NULL;
SELECT werbot_org_rls('support_access_request');
-- werbot_app only reads: the requests are the history of the organization, and the
-- limit on emergency access counts them.
REVOKE INSERT, UPDATE, DELETE ON support_access_request FROM werbot_app;

-- +goose StatementBegin
CREATE FUNCTION support_request_forget_email() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    NEW.requester_email := '';
    RETURN NEW;
END $$;
-- +goose StatementEnd
-- BEFORE: it runs inside the update of the foreign key, which clears requested_by.
CREATE TRIGGER support_request_forget_email BEFORE INSERT OR UPDATE ON support_access_request
    FOR EACH ROW WHEN (NEW.requested_by IS NULL) EXECUTE FUNCTION support_request_forget_email();

-- expires_at, support_request_id: a temporary member, and the request that gives the
-- access. Both or neither: a membership cannot have an end without a request, nor a
-- request without an end. The foreign key lets nobody be a member by the request of
-- somebody else, with another role, or by one that is not active. It is checked at the
-- commit: a transaction that ends an access closes the request and deletes the
-- membership in any order. A migration that inserts members and then alters the table
-- needs SET CONSTRAINTS ALL IMMEDIATE between the two (SQLSTATE 55006).
ALTER TABLE membership
    ADD COLUMN expires_at timestamptz NULL,
    ADD COLUMN support_request_id uuid NULL,
    ADD CONSTRAINT membership_support_request_fk FOREIGN KEY (support_request_id, org_id, user_id, role)
        REFERENCES support_access_request (id, org_id, granted_to, role) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT membership_support_temporary CHECK ((support_request_id IS NULL) = (expires_at IS NULL)),
    ADD CONSTRAINT membership_support_limit CHECK (expires_at - created_at <= interval '4 hours'),
    ADD CONSTRAINT membership_support_role CHECK (support_request_id IS NULL OR role <> 'owner');

-- A temporary member does not become a permanent one, nor the other way round, and
-- neither the begin nor the end of a temporary membership moves to a later time.
-- +goose StatementBegin
CREATE FUNCTION membership_support_fixed() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    RAISE EXCEPTION 'a membership keeps its support request, and a temporary one does not get longer' USING ERRCODE = 'check_violation';
END $$;
-- +goose StatementEnd
CREATE TRIGGER membership_support_fixed BEFORE UPDATE ON membership
    FOR EACH ROW WHEN (NEW.support_request_id IS DISTINCT FROM OLD.support_request_id
        OR NEW.support_request_id IS NOT NULL AND (NEW.created_at > OLD.created_at OR NEW.expires_at > OLD.expires_at))
    EXECUTE FUNCTION membership_support_fixed();

-- The request whose temporary member the session was started by. It is history, as
-- decided_by, and has no foreign key: the membership it is copied from has one.
ALTER TABLE session ADD COLUMN support_request_id uuid NULL;

-- +goose Down
-- The lock waits for a server that is starting an access and stops the next one.
LOCK TABLE membership, support_access_request IN ACCESS EXCLUSIVE MODE;
-- Without the columns a temporary member would be one for good, so the membership
-- goes, with the sign-ins and everything else that hangs on it. Row-level security
-- hides the rows from the owner, so werbot_system deletes.
SET LOCAL ROLE werbot_system;
DELETE FROM membership WHERE support_request_id IS NOT NULL;
SET LOCAL ROLE werbot_owner;
DROP TRIGGER membership_support_fixed ON membership;
DROP FUNCTION membership_support_fixed();
ALTER TABLE membership
    DROP COLUMN support_request_id, -- its foreign key and checks go with it
    DROP COLUMN expires_at;
ALTER TABLE session DROP COLUMN support_request_id;
DROP TABLE support_access_request;
DROP FUNCTION support_request_forget_email();
