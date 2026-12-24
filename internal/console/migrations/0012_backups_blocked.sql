-- 0012_backups_blocked
--
-- Why an agent holds every scheduled backup (ADR 0042), from its heartbeat.
--
--   device_presence.backups_blocked        HeartbeatRequest.backups_blocked of the newest heartbeat;
--                                          NULL when that heartbeat carried none. A silent device keeps it.
--   device_presence.backups_blocked_since  server time of the first heartbeat that carried this value;
--                                          the later ones with the same value do not move it.
--
-- No CHECK on the value: the console judges any non-empty one FAILED, so a value it does not know is
-- still an alarm and never a refused write.
--
-- Two nullable columns added with ALTER TABLE ... ADD COLUMN: nothing is rebuilt and no row is made up.
-- The column text is copied from replica/schema.sql; a test compares the schema this file produces
-- with the one schema.sql produces (DH20).

ALTER TABLE device_presence ADD COLUMN backups_blocked TEXT;
ALTER TABLE device_presence ADD COLUMN backups_blocked_since INTEGER CHECK (backups_blocked_since IS NULL OR backups_blocked_since >= 1000000000000);
