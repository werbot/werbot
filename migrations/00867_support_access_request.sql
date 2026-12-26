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
-- membership in any order. A migration that inserts members, disables or removes them
-- (support_access_over) and then alters the table needs SET CONSTRAINTS ALL IMMEDIATE
-- between the two (SQLSTATE 55006).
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

-- support_end_queue: the key of the advisory lock before the membership of a person in an
-- organization, a temporary or a regular one. A session start and a switch of the
-- organization take it shared, whoever changes the member or ends the access takes it alone,
-- all directly before they lock the membership. With the nil UUID as organization it is the
-- lock before the account: a start takes it shared, whoever deletes the account alone. With
-- the nil UUID as person it lets the changes of the organization pass one after the other.
-- The mapping of an identity provider or a SCIM group takes the queues of its people before it
-- changes their teams and roles, and not the one of the changes.
-- Share locks of a row pass whoever waits for the row, so without it calls that overlap would keep
-- an access from ending; nobody passes a waiter of an advisory lock. Whoever has it waits for nobody outside the organization, or not for long
-- (support_end_all, dbx.EndingSupport): an owner who ends the access waits behind.
-- What only refers to the membership (KEY SHARE) needs no turn: the end of an access does
-- not change the key. The prefix keeps the key apart from the other advisory locks.
CREATE FUNCTION support_end_queue(org uuid, person uuid) RETURNS bigint
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
RETURN hashtextextended('werbot_support_end:' || org::text || ':' || person::text, 0);

-- support_end_all ends every access of a person that still goes on, for reason, in the
-- order of org_id. Whoever has ended one and waits for the next would keep the first
-- organization from ending its access, so the waits take 2 seconds together and then the
-- transaction fails (SQLSTATE 55P03). lock_timeout alone counts each wait anew, and
-- statement_timeout does not run in a COMMIT.
-- +goose StatementBegin
CREATE FUNCTION support_end_all(person uuid, reason text) RETURNS void
LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    was text := current_setting('lock_timeout');
    give_up timestamptz := clock_timestamp() + interval '2 seconds';
    org uuid;
BEGIN
    FOR org IN SELECT org_id FROM membership
      WHERE user_id = person AND support_request_id IS NOT NULL AND disabled_at IS NULL AND expires_at > now() ORDER BY org_id
    LOOP
        PERFORM set_config('lock_timeout', greatest(1, 1000 * extract(epoch FROM give_up - clock_timestamp()))::int::text, true);
        PERFORM pg_advisory_xact_lock(support_end_queue(org, person));
        PERFORM set_config('lock_timeout', greatest(1, 1000 * extract(epoch FROM give_up - clock_timestamp()))::int::text, true);
        UPDATE membership SET expires_at = least(expires_at, now()), disabled_at = now(), disabled_reason = reason
          WHERE org_id = org AND user_id = person AND support_request_id IS NOT NULL AND disabled_at IS NULL;
    END LOOP;
    PERFORM set_config('lock_timeout', was, true);
END $$;
-- +goose StatementEnd

-- Whoever loses the right to support others is refused by every organization at once,
-- as after the end of the time: the access ends now. That is with the first regular
-- membership, in any organization, that is disabled or removed or whose sign-ins the
-- organization ends (sessions_revoked_at), and with the right of an instance admin.
-- By hand two ways end nothing: another user_id for a regular membership, and
-- session_replication_role = replica.
-- disabled_reason of the temporary membership says the first thing that happened, and
-- nothing about the other organization. The rows of another
-- organization are hidden from the one that does it, so the function runs as
-- werbot_owner, which sees the temporary memberships only. It runs at the COMMIT, which
-- can fail then: the accesses are the last locks of the transaction, so nothing that it
-- does at home keeps another organization waiting. No statement of the transaction sees
-- them ended. The sign-ins that it ended come before the accesses in this order, so a
-- switch to such an organization locks the sign-in that it replaces before the access
-- (lockLoginMember).
CREATE POLICY support_end ON membership TO werbot_owner USING (support_request_id IS NOT NULL);
-- +goose StatementBegin
CREATE FUNCTION support_access_over() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    person uuid;
BEGIN
    IF TG_TABLE_NAME = 'users' THEN
        person := OLD.id;
    ELSE
        person := OLD.user_id;
    END IF;
    PERFORM support_end_all(person, TG_ARGV[0]);
    RETURN NULL;
END $$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION support_access_over() FROM PUBLIC;
CREATE CONSTRAINT TRIGGER membership_support_disabled AFTER UPDATE ON membership DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.support_request_id IS NULL AND OLD.disabled_at IS NULL AND NEW.disabled_reason <> 'removed')
    EXECUTE FUNCTION support_access_over('requester_disabled');
-- The first step of a removal disables the membership with the reason 'removed'.
CREATE CONSTRAINT TRIGGER membership_support_removing AFTER UPDATE ON membership DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.support_request_id IS NULL AND OLD.disabled_at IS NULL AND NEW.disabled_reason = 'removed')
    EXECUTE FUNCTION support_access_over('requester_removed');
CREATE CONSTRAINT TRIGGER membership_support_removed AFTER DELETE ON membership DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (OLD.support_request_id IS NULL) EXECUTE FUNCTION support_access_over('requester_removed');
CREATE CONSTRAINT TRIGGER membership_support_signed_out AFTER UPDATE ON membership DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.support_request_id IS NULL AND NEW.disabled_at IS NULL AND NEW.sessions_revoked_at IS DISTINCT FROM OLD.sessions_revoked_at)
    EXECUTE FUNCTION support_access_over('requester_signed_out');
CREATE CONSTRAINT TRIGGER users_support_admin AFTER UPDATE ON users DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (OLD.instance_admin AND NOT NEW.instance_admin) EXECUTE FUNCTION support_access_over('requester_not_admin');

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
DROP TRIGGER users_support_admin ON users;
DROP TRIGGER membership_support_signed_out ON membership;
DROP TRIGGER membership_support_removed ON membership;
DROP TRIGGER membership_support_removing ON membership;
DROP TRIGGER membership_support_disabled ON membership;
DROP FUNCTION support_access_over();
DROP FUNCTION support_end_all(uuid, text);
DROP FUNCTION support_end_queue(uuid, uuid);
DROP POLICY support_end ON membership;
DROP TRIGGER membership_support_fixed ON membership;
DROP FUNCTION membership_support_fixed();
ALTER TABLE membership
    DROP COLUMN support_request_id, -- its foreign key and checks go with it
    DROP COLUMN expires_at;
ALTER TABLE session DROP COLUMN support_request_id;
DROP TABLE support_access_request;
DROP FUNCTION support_request_forget_email();
