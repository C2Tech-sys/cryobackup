-- 0011_agent_updates
--
-- Agent self-update, the console side (ADR 0041 decisions 3, 5 and 6).
--
--   device_update_state   one row per device: the self-update state its agent last reported in a heartbeat
--                         (HeartbeatRequest.update). No row = "not seen". state and reason are the
--                         internal/api vocabularies (UpdateState, UpdateReason); internal/api/enums_test.go
--                         holds them equal to these CHECK lists.
--   device_update_blocks  (device, version) pairs that rolled back on that device and are not offered to it
--                         again until the operator retries them (decision 5).
--   agent_releases        gains promoted_at, when the operator promoted the release from pilot to stable.
--
-- Two new tables and one nullable column added with ALTER TABLE ... ADD COLUMN: nothing existing is rebuilt,
-- no existing CHECK changes and no row is made up. Both tables cascade with the device, like every
-- per-device table a purge deletes (ADR 0019).
--
-- The table text below is copied from replica/schema.sql; a test compares the schema this file
-- produces with the one schema.sql produces (DH20).

CREATE TABLE device_update_state (
  device_id          TEXT    PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
  target_version     TEXT    NOT NULL CHECK (length(target_version) BETWEEN 5 AND 17),        -- the release X.Y.Z the attempt is about
  state              TEXT    NOT NULL CHECK (state IN ('pending','waiting','downloading','verifying','installing','updated','failed','rolled_back')),
  reason             TEXT    CHECK (reason IN ('busy','window','before_backup','download_failed','size_mismatch','hash_mismatch','unknown_key','signature_invalid','manifest_invalid','authenticode_invalid','publisher_mismatch','downgrade_refused','unsupported_os','disk_full','install_failed','not_confirmed','internal')),
  attempt            INTEGER NOT NULL CHECK (attempt >= 1),                                     -- attempts at this target, from 1
  install_exit_code  INTEGER,                                                                   -- msiexec's exit code, only with reason install_failed
  since              INTEGER NOT NULL,                                                          -- when the agent entered state, by the agent's clock
  reported_at        INTEGER NOT NULL CHECK (reported_at >= 1000000000000),                     -- server time of the heartbeat that carried it
  rollback_evaluated INTEGER NOT NULL DEFAULT 0 CHECK (rollback_evaluated IN (0,1)),            -- 1: this rolled_back report was judged against a registered release (blocked, or its block retried); a repeat of it blocks nothing
  created_at         INTEGER NOT NULL,
  updated_at         INTEGER NOT NULL,
  CHECK ((state IN ('waiting','failed','rolled_back')) = (reason IS NOT NULL)),                 -- a reason exactly with waiting, failed and rolled_back
  CHECK (install_exit_code IS NULL OR reason = 'install_failed')
);

CREATE TABLE device_update_blocks (
  device_id   TEXT    NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
  version     TEXT    NOT NULL CHECK (length(version) BETWEEN 5 AND 17),                       -- the release that rolled back on this device
  reason      TEXT    NOT NULL CHECK (reason IN ('not_confirmed','install_failed')),           -- the rollback's reason, as the agent reported it
  blocked_at  INTEGER NOT NULL CHECK (blocked_at >= 1000000000000),                            -- server time of the heartbeat that reported the rollback
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  PRIMARY KEY (device_id, version)
);

ALTER TABLE agent_releases ADD COLUMN promoted_at INTEGER CHECK (promoted_at IS NULL OR channel = 'stable');
