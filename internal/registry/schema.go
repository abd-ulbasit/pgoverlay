package registry

// Schema is versioned via PRAGMA user_version: migrations[i] upgrades a
// database at version i to version i+1. Phase 1 shipped with user_version 0
// and the v1 tables already created, so schemaV1 stays IF NOT EXISTS — it is
// a no-op on an existing P1 database and a full create on a fresh one.
var migrations = []string{schemaV1, migrateV2, migrateV3, migrateV4, migrateV5, migrateV6, migrateV7, migrateV8, migrateV9, migrateV10, migrateV11, migrateV12, migrateV13, migrateV14, migrateV15, migrateV16}

const schemaV1 = `
CREATE TABLE IF NOT EXISTS sources (
  id TEXT PRIMARY KEY,
  name TEXT UNIQUE NOT NULL,
  pg_version TEXT NOT NULL,
  volume TEXT NOT NULL,
  conn_host TEXT NOT NULL DEFAULT '',
  conn_port INTEGER NOT NULL DEFAULT 0,
  conn_user TEXT NOT NULL DEFAULT '',
  conn_db   TEXT NOT NULL DEFAULT '',
  network   TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
CREATE TABLE IF NOT EXISTS branches (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  source_id TEXT NOT NULL REFERENCES sources(id),
  state TEXT NOT NULL,
  container_id TEXT NOT NULL DEFAULT '',
  rw_volume TEXT NOT NULL,
  port INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
-- name unique among live branches only (destroyed rows kept for history)
CREATE UNIQUE INDEX IF NOT EXISTS branches_live_name
  ON branches(name) WHERE state != 'destroyed';
CREATE TABLE IF NOT EXISTS transitions (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  entity TEXT NOT NULL,        -- 'source' | 'branch'
  entity_id TEXT NOT NULL,
  from_state TEXT NOT NULL,
  to_state TEXT NOT NULL,
  reason TEXT NOT NULL DEFAULT '',
  at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
`

// v2 (Phase 2): branch TTLs + pinned source volumes, source generations, and
// the sources table is recreated to drop the table-level UNIQUE on name in
// favor of a partial unique index so failed seeds don't block retries.
const migrateV2 = `
ALTER TABLE branches ADD COLUMN expires_at TEXT NOT NULL DEFAULT '';
ALTER TABLE branches ADD COLUMN source_volume TEXT NOT NULL DEFAULT '';
UPDATE branches SET source_volume =
  COALESCE((SELECT volume FROM sources WHERE sources.id = branches.source_id), '')
  WHERE source_volume = '';
CREATE TABLE sources_new (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  pg_version TEXT NOT NULL,
  volume TEXT NOT NULL,
  conn_host TEXT NOT NULL DEFAULT '',
  conn_port INTEGER NOT NULL DEFAULT 0,
  conn_user TEXT NOT NULL DEFAULT '',
  conn_db   TEXT NOT NULL DEFAULT '',
  network   TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,
  generation INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
INSERT INTO sources_new (id,name,pg_version,volume,conn_host,conn_port,conn_user,conn_db,network,state,created_at,updated_at)
  SELECT id,name,pg_version,volume,conn_host,conn_port,conn_user,conn_db,network,state,created_at,updated_at FROM sources;
DROP TABLE sources;
ALTER TABLE sources_new RENAME TO sources;
-- name unique among non-failed sources only (failed seeds don't block retry)
CREATE UNIQUE INDEX sources_live_name ON sources(name) WHERE state != 'failed';
`

// v3 (Phase 3): branches record the host their instance listens on. Docker
// publishes on 127.0.0.1 (the historical behavior, hence the backfill
// default); the K8s driver stores the pod IP.
const migrateV3 = `
ALTER TABLE branches ADD COLUMN host TEXT NOT NULL DEFAULT '127.0.0.1';
`

// v4 (Phase 4): per-source ordered masking SQL, applied by the engine inside
// every branch create/reset before the branch is marked ready.
const migrateV4 = `
CREATE TABLE mask_scripts (
  source_id TEXT NOT NULL,
  ord INTEGER NOT NULL,
  name TEXT NOT NULL,
  sql TEXT NOT NULL,
  PRIMARY KEY (source_id, ord)
);
`

// v5 (Phase 5): branch-from-branch. A freeze turns a parent branch's rw
// volume into an immutable layer; layers form per-source chains (a DAG rooted
// at the source volume). branches.base_layer_id points at the top of the
// chain a branch was cloned from (NULL = directly off the source volume, as
// before); parent_branch_name is display-only lineage.
const migrateV5 = `
CREATE TABLE layers (
  id TEXT PRIMARY KEY,
  source_id TEXT NOT NULL,
  volume TEXT NOT NULL,
  parent_layer_id TEXT NULL REFERENCES layers(id)
);
ALTER TABLE branches ADD COLUMN base_layer_id TEXT NULL;
ALTER TABLE branches ADD COLUMN parent_branch_name TEXT NOT NULL DEFAULT '';
`

// v6 (Phase 6): dump-based seeding for managed Postgres (Supabase, Neon, RDS)
// that allows no physical replication connections. seed_via records how a
// source is (re-)seeded: 'basebackup' (pg_basebackup, the historical default)
// or 'dump' (pg_dump piped into a fresh initdb'd cluster). dump_schemas is the
// comma-joined schema scope of a dump-seeded source (empty = whole database).
const migrateV6 = `
ALTER TABLE sources ADD COLUMN seed_via TEXT NOT NULL DEFAULT 'basebackup';
ALTER TABLE sources ADD COLUMN dump_schemas TEXT NOT NULL DEFAULT '';
`

// v7 (Phase 6): per-branch credential rotation. When the engine runs with
// --rotate-branch-credentials it ALTERs the role's password inside every
// fresh/reset branch and stores the new password here. Empty = inherit mode
// (the branch keeps the source's credentials, the historical behavior).
const migrateV7 = `
ALTER TABLE branches ADD COLUMN password TEXT NOT NULL DEFAULT '';
`

// v8 (Phase 7): a per-registry key/value meta table. Its first key,
// 'instance_id', is a stable id minted on first Open (see ensureInstanceID).
// Managed Docker/K8s resources are tagged pgoverlay.instance=<id> so reconcile
// only ever reclaims resources belonging to ITS registry — concurrent
// pgoverlay instances (and the IT suite's parallel packages) sharing one Docker
// daemon no longer GC each other's live containers/volumes. The next migration
// is v9.
const migrateV8 = `
CREATE TABLE meta (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
`

// v9 (Phase 7): API tokens for role-based authz. Only a SHA-256 hex digest of
// each token is stored — the plaintext is shown once at creation and never
// persisted. role is one of admin/operator/viewer. The built-in PGOVERLAY_TOKEN
// env value is treated as admin and is NOT stored here.
const migrateV9 = `
CREATE TABLE api_tokens (
  id TEXT PRIMARY KEY,
  name TEXT UNIQUE NOT NULL,
  token_hash TEXT NOT NULL,
  role TEXT NOT NULL,
  created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
`

// v10 (Phase 9): index api_tokens by hash so LookupAPIToken is a point lookup
// instead of a full table scan. token_hash is itself a SHA-256 of the secret,
// so a unique index leaks nothing about the plaintext and the lookup stays
// timing-safe (match/no-match reveals nothing about the secret).
const migrateV10 = `
CREATE UNIQUE INDEX IF NOT EXISTS api_tokens_hash ON api_tokens(token_hash);
`

// v11 (Phase 9): audit the actor behind every branch mutation. transitions
// records the state change but not WHO caused it — after an incident (a reset
// that lost data, a source deleted) there was no record of which API token did
// it. actor stores "name (role)" for token-initiated transitions, the sentinel
// for the built-in PGOVERLAY_TOKEN (admin, no stored name), or 'system:reconcile'
// for daemon-initiated ones (reconcile, GC, TTL expiry). Pre-existing rows
// backfill to the empty string (unknown actor, predating the audit log).
const migrateV11 = `
ALTER TABLE transitions ADD COLUMN actor TEXT NOT NULL DEFAULT '';
`

// v12: indexes for the queries that scanned every row, tombstones included.
// Destroyed branch rows and their transitions are kept for history, so
// without these, GET /v1/branches/{name}/history (transitions by entity id,
// branches by name), the reconcile loop's expiry, stuck and destroying scans,
// the layer refcount walk and branch create's volume-name check all slowed
// down linearly with the number of branches ever created, holding the single
// registry connection while other requests queued behind it.
const migrateV12 = `
CREATE INDEX IF NOT EXISTS transitions_entity ON transitions(entity, entity_id);
CREATE INDEX IF NOT EXISTS branches_name ON branches(name);
CREATE INDEX IF NOT EXISTS branches_state_updated ON branches(state, updated_at);
CREATE INDEX IF NOT EXISTS branches_expiry ON branches(expires_at) WHERE expires_at != '';
CREATE INDEX IF NOT EXISTS branches_rw_volume ON branches(rw_volume);
CREATE INDEX IF NOT EXISTS branches_source_volume ON branches(source_volume);
CREATE INDEX IF NOT EXISTS branches_base_layer ON branches(base_layer_id) WHERE base_layer_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS layers_volume ON layers(volume);
`

// v13: a per-source image override. Branches (and the seed helpers) default
// to the docker-library postgres:<pg_version> image; a source that needs
// extensions (PostGIS, pgvector, TimescaleDB), extra locales or a matching
// libc records its own image here (empty = the default).
const migrateV13 = `
ALTER TABLE sources ADD COLUMN image TEXT NOT NULL DEFAULT '';
`

// v14: volumes a saga creates before any row names them. A freeze creates the
// parent's fresh rw volume minutes before CommitFreeze records it, and a
// source refresh seeds its next-generation volume before the generation bump;
// reconcile's volume GC saw both as orphans. The saga now claims the volume
// on its owner row first (branches.pending_volume on the freeze parent,
// sources.pending_volume on the refreshed source), LiveVolumeSet counts the
// claim, and the commit or the undo clears it.
const migrateV14 = `
ALTER TABLE branches ADD COLUMN pending_volume TEXT NOT NULL DEFAULT '';
ALTER TABLE sources ADD COLUMN pending_volume TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS branches_pending_volume ON branches(pending_volume);
`

// v15: the audit trail outlives the rows it describes, and
// destroyed branches stop carrying credentials.
//
//   - transitions.entity_name: DeleteSource removes a source's destroyed branch
//     rows (the branches.source_id foreign key forbids keeping them), which
//     used to orphan their transitions: BranchHistory joined by id and found
//     nothing. DeleteSource now stamps each entity's name on its transitions
//     rows first, and BranchHistory also matches on it. Empty means the
//     entity row still exists (resolve the name through it).
//   - A destroyed branch's password is dead weight at best and a live secret
//     at worst (the tombstone is kept for history forever). Existing
//     tombstones are cleared here, and a trigger clears the column whenever a
//     branch enters 'destroyed', whichever code path moves it there.
//   - transitions_entity_name indexes the stamped names (partial: only the
//     rows of removed entities carry one), so BranchHistory's name match
//     stays an index lookup like v12's transitions_entity.
const migrateV15 = `
ALTER TABLE transitions ADD COLUMN entity_name TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS transitions_entity_name ON transitions(entity, entity_name) WHERE entity_name != '';
UPDATE branches SET password = '' WHERE state = 'destroyed' AND password != '';
CREATE TRIGGER branches_destroyed_forget_password
  AFTER UPDATE OF state ON branches
  WHEN NEW.state = 'destroyed' AND NEW.password != ''
BEGIN
  UPDATE branches SET password = '' WHERE id = NEW.id;
END;
`

// v16: restore-based seeding (seed_via = 'restore'). restore_command is the
// user's command that restores a physical backup, run again on every refresh;
// its environment is never stored. restored_to is the commit time of the last
// transaction the current generation replayed, so a stale restore is visible.
const migrateV16 = `
ALTER TABLE sources ADD COLUMN restore_command TEXT NOT NULL DEFAULT '';
ALTER TABLE sources ADD COLUMN restored_to TEXT NOT NULL DEFAULT '';
`
