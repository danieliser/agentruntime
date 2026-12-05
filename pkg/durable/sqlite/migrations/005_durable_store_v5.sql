-- AgentD 2.6.4: session purge and stored-media redaction.
--
-- Events and receipts stay append-only. A purge or a media rewrite inserts one
-- authorization row for one session, changes that session's rows and deletes
-- the authorization row in the same transaction, so no authorization is ever
-- committed. Every other UPDATE or DELETE is still refused by these triggers.
-- A media rewrite may change only raw, raw_sha256 and payload_json.
CREATE TABLE purge_authorizations (
    session_id TEXT PRIMARY KEY
);

CREATE TABLE media_redaction_authorizations (
    session_id TEXT PRIMARY KEY
);

DROP TRIGGER events_no_delete;
CREATE TRIGGER events_no_delete
BEFORE DELETE ON events
WHEN NOT EXISTS (SELECT 1 FROM purge_authorizations WHERE session_id = OLD.session_id)
BEGIN
    SELECT RAISE(ABORT, 'events are append-only');
END;

DROP TRIGGER events_no_update;
CREATE TRIGGER events_no_update
BEFORE UPDATE ON events
WHEN NOT EXISTS (SELECT 1 FROM media_redaction_authorizations WHERE session_id = OLD.session_id)
  OR NEW.session_id <> OLD.session_id
  OR NEW.sequence <> OLD.sequence
  OR NEW.event_id <> OLD.event_id
  OR NEW.generation <> OLD.generation
  OR NEW.schema_version <> OLD.schema_version
  OR NEW.timestamp_ns <> OLD.timestamp_ns
  OR NEW.type <> OLD.type
  OR NEW.stream <> OLD.stream
BEGIN
    SELECT RAISE(ABORT, 'events are append-only');
END;

DROP TRIGGER receipts_no_delete;
CREATE TRIGGER receipts_no_delete
BEFORE DELETE ON terminal_receipts_v3
WHEN NOT EXISTS (SELECT 1 FROM purge_authorizations WHERE session_id = OLD.session_id)
BEGIN
    SELECT RAISE(ABORT, 'terminal receipts are immutable');
END;

DROP TRIGGER generation_receipts_no_delete;
CREATE TRIGGER generation_receipts_no_delete
BEFORE DELETE ON terminal_receipts
WHEN NOT EXISTS (SELECT 1 FROM purge_authorizations WHERE session_id = OLD.session_id)
BEGIN
    SELECT RAISE(ABORT, 'terminal receipts are immutable');
END;
