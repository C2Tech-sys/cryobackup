-- 0010_offline_periods
--
-- The times the console did not hear from a device, kept (ADR 0039). The heartbeats table is a
-- 24-hour ring, so by the time somebody asks "was that PC off when it missed its run", the answer
-- is gone. One row is written by the first heartbeat after a silence of ten minutes or more.
--
-- Only a new table: nothing existing is altered, and no row is made up for the past.
--
-- The table text below is copied from replica/schema.sql; a test compares the schema this file
-- produces with the one schema.sql produces (DH20).

CREATE TABLE offline_periods (
  id                  TEXT    PRIMARY KEY CHECK (length(id) = 26),
  device_id           TEXT    NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
  started_at          INTEGER NOT NULL CHECK (started_at >= 1000000000000),          -- server time of the last heartbeat before the silence
  ended_at            INTEGER NOT NULL,                                              -- server time of the first heartbeat after it
  agent_uptime_s      INTEGER CHECK (agent_uptime_s IS NULL OR agent_uptime_s >= 0), -- as that heartbeat reports it: longer than the silence = the agent process lived through it
  clock_shift_ms      INTEGER,                                                       -- change of clock_offset_ms (device minus server) from the first of the two heartbeats to the second; ended_at - started_at + this = the silence by the device's own clock
  console_started_at  INTEGER,                                                       -- set when the console itself started inside the period: the silence may be the console's own
  created_at          INTEGER NOT NULL,
  CHECK (ended_at > started_at),
  CHECK (console_started_at IS NULL OR console_started_at BETWEEN started_at AND ended_at)
);
CREATE INDEX idx_offline_periods_device ON offline_periods(device_id, started_at);
