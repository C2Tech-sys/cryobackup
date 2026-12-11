// Package config loads and validates the console configuration: a JSON file
// (--config) with a CRYO_* environment override for every key. The file is JSON
// rather than the TOML that architecture §1.1 and §7.1 mention because the Go
// standard library has no TOML parser and the dependency budget (§1.2) does not
// stretch to one; this supersedes those sentences.
//
// config.example.json in this directory is the authoritative example and the
// schema: a test loads it, proves every key in it exists in Config and has an
// environment override (tls.cert is CRYO_TLS_CERT, rate_limits.runs_per_min is
// CRYO_RATE_LIMITS_RUNS_PER_MIN), and that an unknown key in a file is an error.
//
// Secrets never live here. The master key is a file (master_key_path), the TLS
// private key a file, the SMTP password a file (smtp.password_file); this file
// names them. Nothing operator-specific is a default: the display zone defaults
// to America/Chicago because the design says so and is a setting.
//
// JSON has no comments, so the keys are documented on their Go types in
// config.go. The M3 health keys: health_prober.interval_s (60) and
// health_prober.gateway_ca_file (empty: system roots) for the health-prober;
// healthcheck_ping.url (empty: off; https, or http for loopback), .method (GET,
// HEAD or POST) and .interval_s (300; 60 to 86400) for the outbound
// dead-man's-switch ping, sent only while the alarm-evaluator is healthy. No
// default names an operator, a host or a monitoring service.
//
// host_stall.threshold_s (30; 10 to 3600) is how many seconds later than expected the console's own
// 5-second wake must come before it is recorded as a host stall (hoststall_pl_m.go).
//
// The smtp block (ADR 0020) names the relay that carries alert and digest mail.
// security is starttls (default), tls or plain; plain needs smtp.allow_plaintext
// (CRYO_SMTP_ALLOW_PLAINTEXT) and cannot carry a username, because credentials
// are never sent in clear. smtp.password_file is a mounted file with the
// password on one line (a trailing newline is trimmed); on Unix it must not be
// readable by group or others, and the sender refuses it if it is.
//
// Validate enforces the listener rules of architecture §5: the admin listener
// must bind a loopback or private address unless admin_allow_public is set, the
// agent listener needs a certificate and key unless insecure_http_for_lab is on,
// and insecure_http_for_lab itself is refused unless the agent bind address is
// loopback or private.
package config
