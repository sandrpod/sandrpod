package sqldb

import "database/sql"

// ddl is the schema definition. All statements use IF NOT EXISTS so Migrate
// is idempotent and safe to call on every server startup.
//
// Design notes:
//   - DATETIME columns store RFC3339 strings; this is standard SQLite practice
//     and the syntax is accepted unchanged by PostgreSQL TIMESTAMP WITH TIME ZONE.
//   - sandboxes.labels and jobs.trace_context are JSON TEXT (map[string]string).
//   - sandboxes.egress_policy is the egress allow-list as JSON TEXT; the empty
//     string means "the sandbox was created without one".
//   - jobs.result is nullable JSON TEXT (*JobResult); NULL means no result yet.
//   - poders stores Resources and Usage as inline columns (not JSON) so that
//     the SelectBest scoring query can run entirely in SQL without a table scan.
const ddl = `
CREATE TABLE IF NOT EXISTS sandboxes (
    name           TEXT PRIMARY KEY,
    -- The user-facing name, unique per owner (workspace) rather than globally.
    -- The name column is the internal routing key: for legacy rows it is the old
    -- name; for new ones it is sb-<hex>. The unique index below is created after
    -- the column migration so an old database can be upgraded in place.
    display_name   TEXT    NOT NULL DEFAULT '',
    id             TEXT    NOT NULL DEFAULT '',
    region         TEXT    NOT NULL DEFAULT '',
    provider_type  TEXT    NOT NULL DEFAULT '',
    instance_type  TEXT    NOT NULL DEFAULT '',
    image_id       TEXT    NOT NULL DEFAULT '',
    state          TEXT    NOT NULL DEFAULT 'PENDING',
    ip             TEXT    NOT NULL DEFAULT '',
    poder_id       TEXT    NOT NULL DEFAULT '',
    poder_url      TEXT    NOT NULL DEFAULT '',
    container_id   TEXT    NOT NULL DEFAULT '',
    proxy_url      TEXT    NOT NULL DEFAULT '',
    api_url        TEXT    NOT NULL DEFAULT '',
    arch           TEXT    NOT NULL DEFAULT '',
    os             TEXT    NOT NULL DEFAULT '',
    os_version     TEXT    NOT NULL DEFAULT '',
    labels         TEXT    NOT NULL DEFAULT '{}',
    egress_policy  TEXT    NOT NULL DEFAULT '',
    owner          TEXT    NOT NULL DEFAULT '',
    ttl_seconds    INTEGER NOT NULL DEFAULT 0,
    -- What the create request reserved (0 = the substrate default). Metering
    -- reads these; they cannot be recovered once the request is gone.
    cpu_cores      REAL    NOT NULL DEFAULT 0,
    memory_mb      INTEGER NOT NULL DEFAULT 0,
    storage_mb     INTEGER NOT NULL DEFAULT 0,
    private_ports  INTEGER NOT NULL DEFAULT 0,
    runtime        TEXT    NOT NULL DEFAULT '',
    desktop        INTEGER NOT NULL DEFAULT 0,
    gpu            INTEGER NOT NULL DEFAULT 0,
    created_at     DATETIME NOT NULL,
    last_activity  DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS poders (
    id               TEXT PRIMARY KEY,
    name             TEXT    NOT NULL DEFAULT '',
    url              TEXT    NOT NULL DEFAULT '',
    region           TEXT    NOT NULL DEFAULT '',
    provider_type    TEXT    NOT NULL DEFAULT '',
    vm_id            TEXT    NOT NULL DEFAULT '',
    state            TEXT    NOT NULL DEFAULT 'OFFLINE',
    -- PoderResources (inline for SQL scoring)
    cpu_cores        INTEGER NOT NULL DEFAULT 0,
    memory_bytes     INTEGER NOT NULL DEFAULT 0,
    max_containers   INTEGER NOT NULL DEFAULT 0,
    arch             TEXT    NOT NULL DEFAULT '',
    os               TEXT    NOT NULL DEFAULT '',
    os_version       TEXT    NOT NULL DEFAULT '',
    kernel_version   TEXT    NOT NULL DEFAULT '',
    -- What this worker can enforce ("egress"); empty on a build that predates it
    capabilities     TEXT    NOT NULL DEFAULT '',
    -- The tenant that owns this worker (empty = unscoped, self-hosted fleet)
    workspace        TEXT    NOT NULL DEFAULT '',
    -- PoderUsage (inline for SQL scoring)
    usage_containers INTEGER NOT NULL DEFAULT 0,
    usage_cpu        REAL    NOT NULL DEFAULT 0,
    usage_memory     REAL    NOT NULL DEFAULT 0,
    last_heartbeat   DATETIME NOT NULL,
    created_at       DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS jobs (
    id             TEXT PRIMARY KEY,
    type           TEXT    NOT NULL DEFAULT '',
    status         TEXT    NOT NULL DEFAULT 'PENDING',
    sandbox_name   TEXT    NOT NULL DEFAULT '',
    -- The sandbox row's routing key. SandboxName is the tenant-scoped display
    -- name, which is not unique across owners; resume and cancel go by this.
    routing_id     TEXT    NOT NULL DEFAULT '',
    sandbox_id     TEXT    NOT NULL DEFAULT '',
    region         TEXT    NOT NULL DEFAULT '',
    provider_type  TEXT    NOT NULL DEFAULT '',
    poder_id       TEXT    NOT NULL DEFAULT '',
    poder_url      TEXT    NOT NULL DEFAULT '',
    vm_id          TEXT    NOT NULL DEFAULT '',
    instance_type  TEXT    NOT NULL DEFAULT '',
    image_id       TEXT    NOT NULL DEFAULT '',
    command        TEXT    NOT NULL DEFAULT '',
    language       TEXT    NOT NULL DEFAULT '',
    result         TEXT,
    error_message  TEXT    NOT NULL DEFAULT '',
    request        TEXT    NOT NULL DEFAULT '',   -- create payload, for resuming delivery
    trace_context  TEXT    NOT NULL DEFAULT '{}',
    owner          TEXT    NOT NULL DEFAULT '',
    created_at     DATETIME NOT NULL,
    updated_at     DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS api_tokens (
    hash        TEXT PRIMARY KEY,           -- sha256(raw key), hex; raw key never stored
    name        TEXT     NOT NULL DEFAULT '',
    prefix      TEXT     NOT NULL DEFAULT '', -- first chars of the key, for display/revoke
    role        TEXT     NOT NULL DEFAULT 'user',
    created_at  DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS tunnel_owners (
    tunnel_key TEXT PRIMARY KEY,        -- poder id or direct-agent sandbox name
    node_url   TEXT     NOT NULL,       -- server instance holding the live tunnel
    updated_at DATETIME NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_jobs_status      ON jobs(status, created_at);
CREATE INDEX IF NOT EXISTS idx_jobs_updated     ON jobs(status, updated_at);
CREATE INDEX IF NOT EXISTS idx_sandboxes_poder  ON sandboxes(poder_id);
CREATE INDEX IF NOT EXISTS idx_sandboxes_owner_created ON sandboxes(owner, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_poders_state     ON poders(state, region, provider_type);
CREATE INDEX IF NOT EXISTS idx_api_tokens_prefix ON api_tokens(prefix);
`

// columnMigrations lists ADD COLUMN statements applied to existing databases
// whose tables predate a column added to the CREATE TABLE DDL above. They run
// after the idempotent DDL; "duplicate column name" errors are ignored so the
// migration is safe to re-run on already-migrated databases.
var columnMigrations = []string{
	`ALTER TABLE poders ADD COLUMN vm_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE sandboxes ADD COLUMN owner TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE jobs ADD COLUMN owner TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE sandboxes ADD COLUMN ttl_seconds INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sandboxes ADD COLUMN egress_policy TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE sandboxes ADD COLUMN cpu_cores REAL NOT NULL DEFAULT 0`,
	`ALTER TABLE sandboxes ADD COLUMN desktop INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sandboxes ADD COLUMN memory_mb INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sandboxes ADD COLUMN storage_mb INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sandboxes ADD COLUMN private_ports INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE sandboxes ADD COLUMN runtime TEXT NOT NULL DEFAULT ''`,
	// GPU count, so the per-owner GPU quota and metering can see it. It was
	// stored only in memory, which made every GPU sandbox look like a CPU one
	// on a SQL-backed deployment.
	`ALTER TABLE sandboxes ADD COLUMN gpu INTEGER NOT NULL DEFAULT 0`,
	`ALTER TABLE poders ADD COLUMN capabilities TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE poders ADD COLUMN workspace TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE sandboxes ADD COLUMN display_name TEXT NOT NULL DEFAULT ''`,
	// Existing rows keep their old name as both the routing key and the display
	// name, so every old URL/host keeps resolving.
	`UPDATE sandboxes SET display_name = name WHERE display_name = ''`,
	// The tenant-scoped uniqueness rule. IF NOT EXISTS keeps this idempotent;
	// adding it after the backfill means it is created on the first startup that
	// has the column.
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_sandboxes_owner_display ON sandboxes(owner, display_name)`,
	`ALTER TABLE jobs ADD COLUMN request TEXT NOT NULL DEFAULT ''`,
	// The routing key lived only in the in-memory Job struct. On a SQL backend
	// it was dropped on write, so the outbox resumed by display name, cancel
	// never matched a pending job, and the status report updated the wrong row.
	`ALTER TABLE jobs ADD COLUMN routing_id TEXT NOT NULL DEFAULT ''`,
}

// migrate applies the dialect's schema then its idempotent column migrations.
// It is safe to call on every startup (CREATE … IF NOT EXISTS; duplicate-column
// ADDs are ignored per the dialect).
func migrate(sdb *sql.DB, d Dialect) error {
	if _, err := sdb.Exec(d.Schema()); err != nil {
		return err
	}
	for _, stmt := range d.Migrations() {
		if _, err := sdb.Exec(stmt); err != nil && !d.IsDupColumn(err) {
			return err
		}
	}
	return nil
}
