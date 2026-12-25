-- 0012_backups_blocked
--
-- Why an agent holds every scheduled backup (ADR 0042), from its heartbeat.
--
--   device_presence.backups_blocked        HeartbeatRequest.backups_blocked of the newest heartbeat;
--                                          NULL when that heartbeat carried none. A silent device keeps it.
--   device_presence.backups_blocked_since  server time of the first heartbeat that carried this value;
--                                          the later ones with the same value do not move it.
--   device_presence.backups_blocked_cleared_at  server time of the first heartbeat without the field
--                                          after one with it; later ones without it do not move it, one
--                                          with a value sets it NULL, and a device that never had a value
--                                          has NULL. The notifier holds the episodes the block raised on it.
--
-- No CHECK on the value: the API refuses a value this console does not know, so only a stored one can
-- be unknown (after a console downgrade, for example), and the console judges any non-empty one FAILED.
--
-- Three nullable columns added with ALTER TABLE ... ADD COLUMN: nothing is rebuilt and no row is made up.
-- The column text is copied from replica/schema.sql; a test compares the schema this file produces
-- with the one schema.sql produces (DH20).

ALTER TABLE device_presence ADD COLUMN backups_blocked TEXT;
ALTER TABLE device_presence ADD COLUMN backups_blocked_since INTEGER CHECK (backups_blocked_since IS NULL OR backups_blocked_since >= 1000000000000);
ALTER TABLE device_presence ADD COLUMN backups_blocked_cleared_at INTEGER CHECK (backups_blocked_cleared_at IS NULL OR backups_blocked_cleared_at >= 1000000000000);
