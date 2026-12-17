-- 0009_console_episodes
--
-- ADR 0037: a critical condition of the console itself (the gateway is unreachable, the worker is
-- down) is an alarm episode like a device's, so it is mailed once, after it has stood for
-- two minutes, and answered by one recovery notice. alarm_episodes gets
-- a third subject, 'console': device_id and customer_id both NULL, and alarm_type a banner id
-- ("C01", "C05.gateway", "host_stalled"). The vocabulary stays in the store, not in a CHECK.
--
-- SQLite cannot widen a CHECK in place, so this is the documented 12-step table rebuild
-- (https://www.sqlite.org/lang_altertable.html#otheralter), as 0002 and 0003 did for runs:
--
--   1  foreign_keys: left ON. The runner executes this file inside BEGIN IMMEDIATE, where the
--      pragma is a no-op. Safe because NOTHING REFERENCES alarm_episodes (no table, trigger or
--      view mentions it; alarm_acks carries its own device and customer columns; a test asserts it
--      on the version-8 schema), so DROP TABLE has no child rows to cascade into or orphan.
--      alarm_episodes itself only references devices and customers, untouched.
--   2  (transaction)   provided by the runner.
--   3  remember the indexes: the two plain ones, the two open-subject unique ones and the three
--      partial ones are recreated below, verbatim. The table has no triggers and no views.
--   4  CREATE TABLE alarm_episodes_new: the definition of replica/schema.sql, with the third subject.
--   5  INSERT INTO alarm_episodes_new SELECT ...: every column by name, every row, in rowid order.
--   6  DROP TABLE alarm_episodes      (drops its indexes with it)
--   7  ALTER TABLE alarm_episodes_new RENAME TO alarm_episodes
--   8  recreate the indexes, and add the one for the console
--   9  (no views)
--  10  PRAGMA foreign_key_check: run by the migration runner before COMMIT.
--  11  (commit)           provided by the runner.
--  12  foreign_keys restored: never changed.
--
-- uq_alarm_episodes_open_console: at most one OPEN console episode per alarm type.
--
-- The table text below is copied from replica/schema.sql; a test compares the schema this file
-- produces with the one schema.sql produces (DH20).

CREATE TABLE alarm_episodes_new (
  id                    TEXT    PRIMARY KEY CHECK (length(id) = 26),
  subject_type          TEXT    NOT NULL CHECK (subject_type IN ('device','customer','console')),
  device_id             TEXT    REFERENCES devices(id) ON DELETE CASCADE,
  customer_id           TEXT    REFERENCES customers(id) ON DELETE CASCADE,
  alarm_type            TEXT    NOT NULL CHECK (length(alarm_type) BETWEEN 1 AND 40),                 -- the state name: FAILED, STALE, MISSING, ...; for the console a banner id: C01, C05.gateway, ...
  opened_at             INTEGER NOT NULL CHECK (opened_at >= 1000000000000),
  state_since           INTEGER NOT NULL CHECK (state_since >= 1000000000000),                        -- the state engine's "since" at the time the episode opened
  notified_at           INTEGER CHECK (notified_at IS NULL OR notified_at >= 1000000000000),          -- NULL = the alert has not gone out yet
  closed_at             INTEGER CHECK (closed_at IS NULL OR closed_at >= 1000000000000),              -- NULL = the alarm is still open
  recovery_notified_at  INTEGER CHECK (recovery_notified_at IS NULL OR (closed_at IS NOT NULL AND recovery_notified_at >= 1000000000000)),
  created_at            INTEGER NOT NULL,
  updated_at            INTEGER NOT NULL,
  CHECK ((subject_type = 'device' AND device_id IS NOT NULL AND customer_id IS NULL)
      OR (subject_type = 'customer' AND customer_id IS NOT NULL AND device_id IS NULL)
      OR (subject_type = 'console' AND device_id IS NULL AND customer_id IS NULL))
);

INSERT INTO alarm_episodes_new (id, subject_type, device_id, customer_id, alarm_type, opened_at, state_since, notified_at, closed_at, recovery_notified_at, created_at, updated_at)
  SELECT id, subject_type, device_id, customer_id, alarm_type, opened_at, state_since, notified_at, closed_at, recovery_notified_at, created_at, updated_at
  FROM alarm_episodes ORDER BY rowid;

DROP TABLE alarm_episodes;
ALTER TABLE alarm_episodes_new RENAME TO alarm_episodes;

CREATE INDEX idx_alarm_episodes_device     ON alarm_episodes(device_id);
CREATE INDEX idx_alarm_episodes_customer   ON alarm_episodes(customer_id);
CREATE UNIQUE INDEX uq_alarm_episodes_open_device   ON alarm_episodes(device_id, alarm_type)   WHERE closed_at IS NULL AND device_id IS NOT NULL;
CREATE UNIQUE INDEX uq_alarm_episodes_open_customer ON alarm_episodes(customer_id, alarm_type) WHERE closed_at IS NULL AND customer_id IS NOT NULL;
CREATE UNIQUE INDEX uq_alarm_episodes_open_console  ON alarm_episodes(alarm_type)              WHERE closed_at IS NULL AND subject_type = 'console';
CREATE INDEX idx_alarm_episodes_open       ON alarm_episodes(opened_at) WHERE closed_at IS NULL;
CREATE INDEX idx_alarm_episodes_unnotified ON alarm_episodes(opened_at) WHERE closed_at IS NULL AND notified_at IS NULL;
CREATE INDEX idx_alarm_episodes_recovery_due ON alarm_episodes(closed_at) WHERE closed_at IS NOT NULL AND notified_at IS NOT NULL AND recovery_notified_at IS NULL;
