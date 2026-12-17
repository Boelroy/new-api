package main

// V2 schema: RBAC tables + rs_key_pool.
//
// Postgres-only. Report-service targets a single Postgres deployment; the
// root-repo three-DB rule does not apply here (V1 code already uses `$N`
// placeholders, pq.Array, and `AT TIME ZONE` throughout).
//
// initV2Schema is called from main() after the V1 schema block, before any
// route registration.

import (
	"log"
)

// v2SchemaStatements is the ordered list of idempotent DDLs for the V2
// scope (RBAC + Key Pool). Every statement uses IF NOT EXISTS or ALTER ...
// ADD COLUMN IF NOT EXISTS so re-running on an existing deployment is safe.
var v2SchemaStatements = []string{
	// -- RBAC --------------------------------------------------------------
	`CREATE TABLE IF NOT EXISTS rs_role (
		id           BIGSERIAL PRIMARY KEY,
		name         TEXT NOT NULL UNIQUE,
		display_name TEXT NOT NULL,
		level        INT  NOT NULL,
		is_builtin   BOOL NOT NULL DEFAULT false,
		created_at   BIGINT NOT NULL,
		updated_at   BIGINT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS rs_role_permission (
		role_id BIGINT NOT NULL,
		action  TEXT   NOT NULL,
		scope   TEXT   NOT NULL,
		PRIMARY KEY (role_id, action, scope)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_rs_role_permission_role ON rs_role_permission(role_id)`,
	`CREATE TABLE IF NOT EXISTS rs_user_role (
		user_id BIGINT NOT NULL,
		role_id BIGINT NOT NULL,
		PRIMARY KEY (user_id, role_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_rs_user_role_user ON rs_user_role(user_id)`,
	`CREATE INDEX IF NOT EXISTS idx_rs_user_role_role ON rs_user_role(role_id)`,

	// -- Key Pool ----------------------------------------------------------
	`CREATE TABLE IF NOT EXISTS rs_key_pool (
		id                  BIGSERIAL PRIMARY KEY,
		studio              TEXT   NOT NULL,
		uploaded_by         BIGINT NOT NULL,
		key_type            TEXT   NOT NULL,
		key_hash            TEXT   NOT NULL,
		key_encrypted       TEXT   NOT NULL,
		key_last8           TEXT   NOT NULL DEFAULT '',
		quota_usd           NUMERIC(12,4),
		models              TEXT   NOT NULL DEFAULT '',
		name_prefix         TEXT   NOT NULL DEFAULT '',
		group_name          TEXT   NOT NULL DEFAULT '',
		status              TEXT   NOT NULL,
		assigned_profile_id BIGINT,
		remote_channel_id   BIGINT,
		failed_reason       TEXT   NOT NULL DEFAULT '',
		created_at          BIGINT NOT NULL,
		updated_at          BIGINT NOT NULL
	)`,
	// Partial unique index enforces "one hash → one active row" across
	// studios and profiles. Postgres-specific syntax (`WHERE`).
	`CREATE UNIQUE INDEX IF NOT EXISTS ux_key_pool_active_hash
		ON rs_key_pool (key_hash)
		WHERE status IN ('awaiting_assignment', 'pending', 'active')`,
	`CREATE INDEX IF NOT EXISTS idx_key_pool_status_created ON rs_key_pool(status, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_key_pool_studio ON rs_key_pool(studio)`,
	`CREATE INDEX IF NOT EXISTS idx_key_pool_uploaded_by ON rs_key_pool(uploaded_by)`,
	`CREATE INDEX IF NOT EXISTS idx_key_pool_assigned_profile ON rs_key_pool(assigned_profile_id)`,

	// -- Supplier Account portal -------------------------------------------
	// One row per key uploaded to the third-party API Account Portal. Owner
	// (uploaded_by) scopes visibility: suppliers see only their own rows,
	// admin+ see all. remote_account_id is the portal-side account id used
	// for metrics queries.
	`CREATE TABLE IF NOT EXISTS rs_supplier_account (
		id                BIGSERIAL PRIMARY KEY,
		uploaded_by       BIGINT NOT NULL,
		studio            TEXT   NOT NULL DEFAULT '',
		provider          TEXT   NOT NULL,
		models            TEXT   NOT NULL DEFAULT '',
		remote_account_id BIGINT NOT NULL,
		alias             TEXT   NOT NULL DEFAULT '',
		account_type      INT    NOT NULL DEFAULT 0,
		remark            TEXT   NOT NULL DEFAULT '',
		key_last8         TEXT   NOT NULL DEFAULT '',
		key_hash          TEXT   NOT NULL DEFAULT '',
		created_at        BIGINT NOT NULL,
		updated_at        BIGINT NOT NULL
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS ux_supplier_account_remote_id ON rs_supplier_account(remote_account_id)`,
	`CREATE INDEX IF NOT EXISTS idx_supplier_account_uploaded_by ON rs_supplier_account(uploaded_by)`,
	// Per-account USD quota (cost cap; 0 = no limit) and the last time a quota
	// alert fired for it (unix seconds; drives a re-alert cooldown). Added via
	// idempotent ALTER so existing deployments migrate on startup.
	`ALTER TABLE rs_supplier_account ADD COLUMN IF NOT EXISTS quota_usd DOUBLE PRECISION NOT NULL DEFAULT 0`,
	`ALTER TABLE rs_supplier_account ADD COLUMN IF NOT EXISTS quota_alerted_at BIGINT NOT NULL DEFAULT 0`,
	// Platform account ids (portal a1_id / a2_id, 0 = not assigned yet): the
	// portal's usage-log query filters by these, not by remote_account_id.
	`ALTER TABLE rs_supplier_account ADD COLUMN IF NOT EXISTS a1_id BIGINT NOT NULL DEFAULT 0`,
	`ALTER TABLE rs_supplier_account ADD COLUMN IF NOT EXISTS a2_id BIGINT NOT NULL DEFAULT 0`,
	// CF OpenRouter uploads (supplier_openrouter_byok.go): the OpenRouter key
	// hash and BYOK credential id created for the account ('' for others).
	`ALTER TABLE rs_supplier_account ADD COLUMN IF NOT EXISTS or_key_hash TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE rs_supplier_account ADD COLUMN IF NOT EXISTS or_byok_id TEXT NOT NULL DEFAULT ''`,
	// Local mirror of the portal's request log (supplier_record_log.go), one
	// row per portal log id per platform; pruned after the retention window.
	`CREATE TABLE IF NOT EXISTS rs_supplier_record_log (
		platform          TEXT   NOT NULL,
		id                BIGINT NOT NULL,
		req_time          BIGINT NOT NULL,
		account_id        BIGINT NOT NULL,
		account_name      TEXT   NOT NULL DEFAULT '',
		provider          TEXT   NOT NULL DEFAULT '',
		model             TEXT   NOT NULL DEFAULT '',
		stream            BOOLEAN NOT NULL DEFAULT FALSE,
		prompt_tokens     BIGINT NOT NULL DEFAULT 0,
		completion_tokens BIGINT NOT NULL DEFAULT 0,
		cost              DOUBLE PRECISION NOT NULL DEFAULT 0,
		duration_ms       BIGINT NOT NULL DEFAULT 0,
		status_code       INT    NOT NULL DEFAULT 0,
		err_code          TEXT   NOT NULL DEFAULT '',
		err_msg           TEXT   NOT NULL DEFAULT '',
		caller            TEXT   NOT NULL DEFAULT '',
		other             TEXT   NOT NULL DEFAULT '',
		PRIMARY KEY (platform, id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_supplier_record_log_account_time ON rs_supplier_record_log(platform, account_id, req_time)`,
	`CREATE INDEX IF NOT EXISTS idx_supplier_record_log_time ON rs_supplier_record_log(platform, req_time)`,
	// Per (account, model, hour) totals of the log, kept beyond the detail
	// retention for long-range usage queries.
	`CREATE TABLE IF NOT EXISTS rs_supplier_record_log_hourly (
		platform          TEXT   NOT NULL,
		account_id        BIGINT NOT NULL,
		model             TEXT   NOT NULL,
		hour              BIGINT NOT NULL,
		requests          BIGINT NOT NULL DEFAULT 0,
		failed            BIGINT NOT NULL DEFAULT 0,
		prompt_tokens     BIGINT NOT NULL DEFAULT 0,
		completion_tokens BIGINT NOT NULL DEFAULT 0,
		cost              DOUBLE PRECISION NOT NULL DEFAULT 0,
		PRIMARY KEY (platform, account_id, model, hour)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_supplier_record_log_hourly_hour ON rs_supplier_record_log_hourly(platform, hour)`,

	// -- CC Max (Claude OAuth) ----------------------------------------------
	// Pending OAuth logins (ccmax.go). One row per authorize URL handed out;
	// holds the PKCE verifier + the supplier's socks5 (encrypted) until the
	// account is uploaded. credential_enc parks the exchanged credential so a
	// portal-side rejection can be retried without re-authorizing. Kept in the
	// DB (not memory) because report-service runs multi-node.
	`CREATE TABLE IF NOT EXISTS rs_ccmax_oauth_session (
		state          TEXT   PRIMARY KEY,
		user_id        BIGINT NOT NULL,
		code_verifier  TEXT   NOT NULL,
		proxy_enc      TEXT   NOT NULL,
		proxy_tz       TEXT   NOT NULL DEFAULT '',
		credential_enc TEXT   NOT NULL DEFAULT '',
		created_at     BIGINT NOT NULL
	)`,
	// Ownership of CC Max accounts uploaded to the portal's claude lane. The
	// portal holds the account itself; this only scopes visibility (suppliers
	// see their own, admin+ all), like rs_supplier_account.
	`CREATE TABLE IF NOT EXISTS rs_ccmax_account (
		id                BIGSERIAL PRIMARY KEY,
		uploaded_by       BIGINT NOT NULL,
		studio            TEXT   NOT NULL DEFAULT '',
		remote_account_id BIGINT NOT NULL,
		alias             TEXT   NOT NULL DEFAULT '',
		account           TEXT   NOT NULL DEFAULT '',
		plan              TEXT   NOT NULL DEFAULT '',
		created_at        BIGINT NOT NULL
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS ux_ccmax_account_remote_id ON rs_ccmax_account(remote_account_id)`,
	// Supplier-editable note, kept locally (the portal's own edit re-submits
	// the whole account incl. credential, too heavy for a note).
	`ALTER TABLE rs_ccmax_account ADD COLUMN IF NOT EXISTS remark TEXT NOT NULL DEFAULT ''`,
	// Last credential uploaded for the account (AES-GCM encrypted JSON incl.
	// proxy_url) and its proxy host:port for display. A record/backup only:
	// never used to call Anthropic, since refreshing would rotate the token the
	// portal is serving with.
	`ALTER TABLE rs_ccmax_account ADD COLUMN IF NOT EXISTS credential_enc TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE rs_ccmax_account ADD COLUMN IF NOT EXISTS proxy_display TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE rs_ccmax_account ADD COLUMN IF NOT EXISTS credential_at BIGINT NOT NULL DEFAULT 0`,
	`CREATE INDEX IF NOT EXISTS idx_ccmax_account_uploaded_by ON rs_ccmax_account(uploaded_by)`,
	// ccmax_manager → supplier_ccmax users whose CC Max accounts the manager
	// may see (read-only). Assigned by admins on the CC Max page.
	`CREATE TABLE IF NOT EXISTS rs_ccmax_manager_member (
		manager_id BIGINT NOT NULL,
		member_id  BIGINT NOT NULL,
		created_at BIGINT NOT NULL,
		PRIMARY KEY (manager_id, member_id)
	)`,
	// supplier_ccmax users barred from uploading new CC Max accounts (row
	// present = blocked). Toggled by their ccmax_manager or a super admin;
	// re-authorizing an existing account stays allowed.
	`CREATE TABLE IF NOT EXISTS rs_ccmax_upload_block (
		user_id    BIGINT PRIMARY KEY,
		blocked_by BIGINT NOT NULL,
		created_at BIGINT NOT NULL
	)`,
	// Each CC Max account's portal bill per UTC+8 day (sum over models,
	// micro-yuan at original price), pulled from the portal WEB bill/query
	// every morning for the previous day (ccmax_report.go).
	`CREATE TABLE IF NOT EXISTS rs_ccmax_daily_bill (
		remote_account_id BIGINT NOT NULL,
		ds                DATE   NOT NULL,
		cost_micro        BIGINT NOT NULL,
		updated_at        BIGINT NOT NULL,
		PRIMARY KEY (remote_account_id, ds)
	)`,
	// The same bill per model (model '' when the portal row carried none);
	// written alongside rs_ccmax_daily_bill from the same pull. Days pulled
	// before it existed have no rows here, and the monthly statement falls
	// back to the day's total (tencent_statement.go).
	`CREATE TABLE IF NOT EXISTS rs_ccmax_daily_bill_model (
		remote_account_id BIGINT NOT NULL,
		ds                DATE   NOT NULL,
		model             TEXT   NOT NULL,
		cost_micro        BIGINT NOT NULL,
		updated_at        BIGINT NOT NULL,
		PRIMARY KEY (remote_account_id, ds, model)
	)`,
	// Which days of a CC Max settlement party are settled. A party is a
	// ccmax_manager (settles for all its members) or a supplier_ccmax user with
	// no manager (ccmax_settlement.go). amount_micro is the bill when marked.
	`CREATE TABLE IF NOT EXISTS rs_ccmax_settlement (
		party_id     BIGINT NOT NULL,
		ds           DATE   NOT NULL,
		amount_micro BIGINT NOT NULL,
		settled_at   BIGINT NOT NULL,
		settled_by   BIGINT NOT NULL,
		PRIMARY KEY (party_id, ds)
	)`,
	// Daily snapshot of each CC Max account's cumulative portal cost
	// (cpa_usage.cost, micro-yuan; the portal has no date-ranged cost for
	// claude accounts). Month-to-date cost = latest − last snapshot before the
	// 1st (ccmax_report.go). ds is the UTC+8 date.
	`CREATE TABLE IF NOT EXISTS rs_ccmax_cost_snapshot (
		remote_account_id BIGINT NOT NULL,
		ds                DATE   NOT NULL,
		cost_micro        BIGINT NOT NULL,
		updated_at        BIGINT NOT NULL,
		PRIMARY KEY (remote_account_id, ds)
	)`,

	// 账号上号「账号 2」: which report-service user (rs_auth_user.id) each
	// account of the second portal login belongs to, set by an admin
	// (supplier_account_secondary.go). At most one owner per account; the
	// accounts themselves are read live from the portal, not stored.
	`CREATE TABLE IF NOT EXISTS rs_supplier2_owner (
		remote_account_id BIGINT PRIMARY KEY,
		user_id           BIGINT NOT NULL,
		updated_at        BIGINT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_supplier2_owner_user ON rs_supplier2_owner(user_id)`,

	// -- 供给台 (GYNH) -------------------------------------------------------
	// One row per key a report-service user uploaded through the shared GYNH
	// portal login (gynh.go). The portal only knows its own supplier account,
	// so uploaded_by is what scopes the list per user. remote_id is the
	// portal-returned account id on success; portal_local_id is the portal's
	// own record id, returned when a submit failed or is pending review.
	`CREATE TABLE IF NOT EXISTS rs_gynh_account (
		id              BIGSERIAL PRIMARY KEY,
		uploaded_by     BIGINT NOT NULL,
		provider        TEXT   NOT NULL,
		models          TEXT   NOT NULL DEFAULT '',
		remote_id       BIGINT NOT NULL DEFAULT 0,
		portal_local_id BIGINT NOT NULL DEFAULT 0,
		key_hint        TEXT   NOT NULL DEFAULT '',
		created_at      BIGINT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_gynh_account_uploaded_by ON rs_gynh_account(uploaded_by)`,

	// -- mm-asl 供应商工作台 --------------------------------------------------
	// One row per submission a report-service user made through the shared
	// mm-asl portal login (mmasl.go). The portal only knows its own supplier
	// account, so uploaded_by is what scopes submissions and usage per user.
	// portal_submission_id is the client-generated submission id; it is
	// claimed before the submit so a retry stays with its uploader.
	// platform_id / status / message mirror the portal's latest answer.
	`CREATE TABLE IF NOT EXISTS rs_mmasl_submission (
		id                   BIGSERIAL PRIMARY KEY,
		uploaded_by          BIGINT NOT NULL,
		portal_submission_id TEXT   NOT NULL,
		provider             TEXT   NOT NULL DEFAULT '',
		models               TEXT   NOT NULL DEFAULT '',
		key_hint             TEXT   NOT NULL DEFAULT '',
		status               TEXT   NOT NULL DEFAULT '',
		platform_id          TEXT   NOT NULL DEFAULT '',
		message              TEXT   NOT NULL DEFAULT '',
		created_at           BIGINT NOT NULL
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS uq_mmasl_submission_portal_id ON rs_mmasl_submission(portal_submission_id)`,
	`CREATE INDEX IF NOT EXISTS idx_mmasl_submission_uploaded_by ON rs_mmasl_submission(uploaded_by)`,

	// -- Model auto-cleanup ------------------------------------------------
	// Append-only audit of the log-driven model auto-cleanup loop
	// (model_cleanup.go): one row every time it strips a model from a
	// channel (or would have, in dry-run). This is the record that survives
	// log rotation when the loop removes a model from a production channel.
	`CREATE TABLE IF NOT EXISTS rs_model_cleanup_event (
		id           BIGSERIAL PRIMARY KEY,
		channel_id   BIGINT NOT NULL DEFAULT 0,
		channel_name TEXT   NOT NULL DEFAULT '',
		model        TEXT   NOT NULL DEFAULT '',
		grp          TEXT   NOT NULL DEFAULT '',
		err_count    INT    NOT NULL DEFAULT 0,
		window_sec   INT    NOT NULL DEFAULT 0,
		kind         TEXT   NOT NULL,
		detail       TEXT   NOT NULL DEFAULT '',
		dry_run      BOOLEAN NOT NULL DEFAULT FALSE,
		created_at   BIGINT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_model_cleanup_event_time
	   ON rs_model_cleanup_event(created_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_model_cleanup_event_channel
	   ON rs_model_cleanup_event(channel_id, id DESC)`,

	// -- Channel priority auto-tuning ---------------------------------------
	// Ledger of channels the priority loop has demoted, remembering the
	// baseline priority to restore them to. A row exists only while a channel
	// sits below its baseline; it is deleted once fully restored.
	`CREATE TABLE IF NOT EXISTS rs_channel_priority_state (
		channel_id    BIGINT PRIMARY KEY,
		base_priority INT    NOT NULL,
		updated_at    BIGINT NOT NULL
	)`,
	// Append-only audit of every demote/promote/restore the loop performs.
	`CREATE TABLE IF NOT EXISTS rs_channel_priority_event (
		id            BIGSERIAL PRIMARY KEY,
		channel_id    BIGINT NOT NULL DEFAULT 0,
		channel_name  TEXT   NOT NULL DEFAULT '',
		grp           TEXT   NOT NULL DEFAULT '',
		action        TEXT   NOT NULL,
		from_priority INT    NOT NULL DEFAULT 0,
		to_priority   INT    NOT NULL DEFAULT 0,
		base_priority INT    NOT NULL DEFAULT 0,
		throttle_count INT   NOT NULL DEFAULT 0,
		detail        TEXT   NOT NULL DEFAULT '',
		dry_run       BOOLEAN NOT NULL DEFAULT FALSE,
		created_at    BIGINT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_channel_priority_event_time
	   ON rs_channel_priority_event(created_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_channel_priority_event_channel
	   ON rs_channel_priority_event(channel_id, id DESC)`,

	// -- Remote model cooldown (remote_model_cooldown.go) --------------------
	// One row per (profile, remote channel, model) the loop has acted on.
	// state: cooling (stripped, restore at restore_at) | restored | gone
	// (channel deleted) | skipped (floor / last model, parked until
	// restore_at). trips + restored_at drive cooldown escalation.
	`CREATE TABLE IF NOT EXISTS rs_remote_model_cooldown (
		profile_id   BIGINT NOT NULL,
		channel_id   BIGINT NOT NULL,
		model        TEXT   NOT NULL,
		channel_name TEXT   NOT NULL DEFAULT '',
		grp          TEXT   NOT NULL DEFAULT '',
		state        TEXT   NOT NULL,
		trips        INT    NOT NULL DEFAULT 0,
		cooldown_sec INT    NOT NULL DEFAULT 0,
		removed_at   BIGINT NOT NULL DEFAULT 0,
		restore_at   BIGINT NOT NULL DEFAULT 0,
		restored_at  BIGINT NOT NULL DEFAULT 0,
		limit_unit   TEXT   NOT NULL DEFAULT '',
		limit_value  BIGINT NOT NULL DEFAULT 0,
		hits         INT    NOT NULL DEFAULT 0,
		detail       TEXT   NOT NULL DEFAULT '',
		dry_run      BOOLEAN NOT NULL DEFAULT FALSE,
		PRIMARY KEY (profile_id, channel_id, model)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_remote_model_cooldown_due
	   ON rs_remote_model_cooldown(state, restore_at)`,
	// Append-only audit of every strip / restore / skip the loop performs.
	`CREATE TABLE IF NOT EXISTS rs_remote_model_cooldown_event (
		id           BIGSERIAL PRIMARY KEY,
		profile_id   BIGINT NOT NULL DEFAULT 0,
		channel_id   BIGINT NOT NULL DEFAULT 0,
		channel_name TEXT   NOT NULL DEFAULT '',
		model        TEXT   NOT NULL DEFAULT '',
		action       TEXT   NOT NULL,
		cooldown_sec INT    NOT NULL DEFAULT 0,
		trips        INT    NOT NULL DEFAULT 0,
		hits         INT    NOT NULL DEFAULT 0,
		detail       TEXT   NOT NULL DEFAULT '',
		dry_run      BOOLEAN NOT NULL DEFAULT FALSE,
		created_at   BIGINT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_remote_model_cooldown_event_time
	   ON rs_remote_model_cooldown_event(created_at DESC)`,

	// -- Local → remote channel sync ----------------------------------------
	// Maps a LOCAL new-api channel (a studio-uploaded key) to the remote
	// channel it was pushed up to, so re-syncing is idempotent and the studio
	// usage view can join local key ↔ remote used_quota. The mirror image of
	// remote_local_sync. studio is copied from the local channel's tag at sync
	// time; key_hash correlates the same physical key across both instances.
	// PK (local_channel_id, profile_id) lets one local key fan out to several
	// remote targets.
	`CREATE TABLE IF NOT EXISTS local_remote_sync (
		local_channel_id  BIGINT  NOT NULL,
		profile_id        BIGINT  NOT NULL,
		remote_channel_id BIGINT  NOT NULL DEFAULT 0,
		studio            TEXT    NOT NULL DEFAULT '',
		key_hash          TEXT    NOT NULL DEFAULT '',
		status            TEXT    NOT NULL DEFAULT 'active',
		created_by        BIGINT  NOT NULL DEFAULT 0,
		created_at        BIGINT  NOT NULL,
		updated_at        BIGINT  NOT NULL,
		PRIMARY KEY (local_channel_id, profile_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_local_remote_sync_studio
	   ON local_remote_sync(studio)`,
	`CREATE INDEX IF NOT EXISTS idx_local_remote_sync_remote
	   ON local_remote_sync(profile_id, remote_channel_id)`,
}

// initV2Schema applies all V2 DDLs. Panics on failure — startup should not
// proceed with a half-built schema.
func initV2Schema() {
	for _, ddl := range v2SchemaStatements {
		if _, err := db.Exec(ddl); err != nil {
			log.Fatalf("v2 schema init failed on %.80q: %v", ddl, err)
		}
	}
	log.Println("V2 schema ready (rs_role / rs_role_permission / rs_user_role / rs_key_pool)")
}
