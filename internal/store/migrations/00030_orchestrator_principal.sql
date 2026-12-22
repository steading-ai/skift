-- A fourth kind of principal: orchestrator. See
-- docs/adrs/019-an-orchestrator-is-its-own-kind-of-principal.md.
--
-- Three checks name the kinds, and each widens by one value. Every row that
-- passed the old check passes the new one, and a release that does not know
-- the kind still serves this schema: its policy lets an orchestrator do no
-- work there. So the compatibility floor stays where it is.
--
-- Each table's swap is one statement, so a check is never absent, and NOT
-- VALID makes it a catalog change however many events there are. squawk
-- warns that a dropped constraint may take a guarantee with it; here the
-- same statement puts the wider one in its place, so each is ignored. The
-- validation then scans under a lock that lets reads and writes through. It
-- runs outside a transaction so that no statement holds another's lock, and
-- every statement can run again if a lock timeout ends the run part way.

-- +goose NO TRANSACTION

-- +goose Up

ALTER TABLE principals
    -- squawk-ignore ban-drop-constraint
    DROP CONSTRAINT IF EXISTS principals_kind_check,
    ADD CONSTRAINT principals_kind_check
        CHECK (kind IN ('user', 'agent', 'orchestrator', 'service')) NOT VALID;
ALTER TABLE events
    -- squawk-ignore ban-drop-constraint
    DROP CONSTRAINT IF EXISTS events_principal_kind_check,
    ADD CONSTRAINT events_principal_kind_check
        CHECK (principal_kind IN ('user', 'agent', 'orchestrator', 'service')) NOT VALID;
ALTER TABLE policy_denials
    -- squawk-ignore ban-drop-constraint
    DROP CONSTRAINT IF EXISTS policy_denials_principal_kind_check,
    ADD CONSTRAINT policy_denials_principal_kind_check
        CHECK (principal_kind IN ('user', 'agent', 'orchestrator', 'service')) NOT VALID;

ALTER TABLE principals VALIDATE CONSTRAINT principals_kind_check;
ALTER TABLE events VALIDATE CONSTRAINT events_principal_kind_check;
ALTER TABLE policy_denials VALIDATE CONSTRAINT policy_denials_principal_kind_check;

-- +goose Down

-- Once an orchestrator exists this fails on principals, the first
-- statement, and changes nothing: its events and denials are history, and
-- no other kind would be true of them.
ALTER TABLE principals
    DROP CONSTRAINT IF EXISTS principals_kind_check,
    ADD CONSTRAINT principals_kind_check
        CHECK (kind IN ('user', 'agent', 'service'));
ALTER TABLE events
    DROP CONSTRAINT IF EXISTS events_principal_kind_check,
    ADD CONSTRAINT events_principal_kind_check
        CHECK (principal_kind IN ('user', 'agent', 'service'));
ALTER TABLE policy_denials
    DROP CONSTRAINT IF EXISTS policy_denials_principal_kind_check,
    ADD CONSTRAINT policy_denials_principal_kind_check
        CHECK (principal_kind IN ('user', 'agent', 'service'));
