package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const currentSchemaVersion = 6

// sqliteTimeFormat uses fixed-width UTC RFC3339 nanoseconds so SQLite TEXT comparisons
// match chronological order even on exact whole seconds (where time.RFC3339Nano omits ".000").
const sqliteTimeFormat = "2006-01-02T15:04:05.000000000Z"

func formatTime(t time.Time) string {
	return t.UTC().Format(sqliteTimeFormat)
}

func parseTime(raw string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, raw)
	return t
}

func parseNullTime(raw sql.NullString) *time.Time {
	if !raw.Valid || raw.String == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw.String)
	if err != nil {
		return nil
	}
	return &t
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type scanner interface {
	Scan(dest ...any) error
}

// Store wraps SQLite persistence for the harness-cloud control plane.
// db is a serialized single-connection writer handle; readDB is a concurrent query-only WAL reader pool.
type Store struct {
	db           *sql.DB
	readDB       *sql.DB
	encKeyMu     sync.RWMutex
	encKey       [32]byte
	legacyEncKey *[32]byte
}

func buildSQLiteDSN(dbPath string, readOnly bool) string {
	cleanPath := filepath.ToSlash(filepath.Clean(dbPath))
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	if readOnly {
		q.Add("_pragma", "query_only(ON)")
	}
	u := url.URL{
		Scheme:   "file",
		Path:     cleanPath,
		RawQuery: q.Encode(),
	}
	return u.String()
}

// Open initializes the SQLite database at dbPath with WAL mode, concurrent reader pool, and schema migrations.
func Open(dbPath string) (*Store, error) {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("store: create parent dir: %w", err)
	}
	_ = os.Chmod(dir, 0o700)
	// Pre-create DB file with 0600 permissions before sql.Open so there is no creation-umask window
	// while llm_providers stores upstream API keys.
	if f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		_ = f.Close()
	}

	masterKey, legacyKey, err := loadOrCreateMasterKey(dbPath, dir)
	if err != nil {
		return nil, err
	}

	writeDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath, false))
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite writer: %w", err)
	}
	// Single writer connection keeps WAL writes serialized and deterministic.
	writeDB.SetMaxOpenConns(1)
	if err := migrate(writeDB); err != nil {
		_ = writeDB.Close()
		return nil, err
	}

	readDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath, true))
	if err != nil {
		_ = writeDB.Close()
		return nil, fmt.Errorf("store: open sqlite reader: %w", err)
	}
	readConns := runtime.NumCPU()
	if readConns < 4 {
		readConns = 4
	}
	readDB.SetMaxOpenConns(readConns)
	readDB.SetMaxIdleConns(readConns)

	// Restrict SQLite DB and WAL/SHM sidecar permissions.
	_ = os.Chmod(dbPath, 0o600)
	_ = os.Chmod(dbPath+"-wal", 0o600)
	_ = os.Chmod(dbPath+"-shm", 0o600)
	return &Store{db: writeDB, readDB: readDB, encKey: masterKey, legacyEncKey: legacyKey}, nil
}

// Close checkpoints WAL and releases both reader and writer SQLite database handles.
func (s *Store) Close() error {
	var errs []error
	if s.readDB != nil {
		if err := s.readDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.db != nil {
		_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		if err := s.db.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Store) reader() *sql.DB {
	if s.readDB != nil {
		return s.readDB
	}
	return s.db
}

func migrate(db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS tenants (
	tenant_id TEXT PRIMARY KEY,
	node_id TEXT NOT NULL,
	driver TEXT NOT NULL,
	volume_path TEXT NOT NULL,
	disk_quota_bytes INTEGER NOT NULL,
	llm_token_quota INTEGER NOT NULL DEFAULT 0,
	llm_tokens_used INTEGER NOT NULL DEFAULT 0,
	preview_slug TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS instances (
	tenant_id TEXT NOT NULL REFERENCES tenants(tenant_id) ON DELETE CASCADE,
	agent_type TEXT NOT NULL DEFAULT 'dsh',
	state TEXT NOT NULL,
	runtime_id TEXT NOT NULL DEFAULT '',
	endpoint TEXT NOT NULL DEFAULT '',
	last_traffic_at TEXT NOT NULL,
	next_scheduled_at TEXT,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (tenant_id, agent_type)
);

CREATE INDEX IF NOT EXISTS idx_instances_schedule
	ON instances(state, next_scheduled_at)
	WHERE next_scheduled_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS llm_providers (
	provider_id TEXT PRIMARY KEY,
	display_name TEXT NOT NULL,
	protocol TEXT NOT NULL,
	base_url TEXT NOT NULL,
	api_key TEXT NOT NULL DEFAULT '',
	models_json TEXT NOT NULL DEFAULT '[]',
	enabled INTEGER NOT NULL DEFAULT 1,
	is_default INTEGER NOT NULL DEFAULT 0,
	default_model_id TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS users (
	username TEXT PRIMARY KEY,
	display_name TEXT NOT NULL DEFAULT '',
	email TEXT NOT NULL DEFAULT '',
	password_hash TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'active',
	must_change_password INTEGER NOT NULL DEFAULT 0,
	default_workspace TEXT NOT NULL DEFAULT 'dsh',
	pi_roam_sharing_enabled INTEGER NOT NULL DEFAULT 0,
	last_login_at TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS user_sessions (
	session_id TEXT PRIMARY KEY,
	token_hash TEXT NOT NULL UNIQUE,
	username TEXT NOT NULL REFERENCES users(username) ON DELETE CASCADE,
	user_agent TEXT NOT NULL DEFAULT '',
	ip_addr TEXT NOT NULL DEFAULT '',
	remember_me INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	last_seen_at TEXT NOT NULL,
	expires_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_user_sessions_username
	ON user_sessions(username);

CREATE INDEX IF NOT EXISTS idx_user_sessions_user_exp
	ON user_sessions(username, expires_at);

CREATE INDEX IF NOT EXISTS idx_user_sessions_expires
	ON user_sessions(expires_at);

CREATE TABLE IF NOT EXISTS admin_sessions (
	session_id TEXT PRIMARY KEY,
	token_hash TEXT NOT NULL UNIQUE,
	username TEXT NOT NULL,
	user_agent TEXT NOT NULL DEFAULT '',
	ip_addr TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	last_seen_at TEXT NOT NULL,
	expires_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_admin_sessions_expires
	ON admin_sessions(expires_at);

CREATE TABLE IF NOT EXISTS preview_shares (
	share_id TEXT PRIMARY KEY,
	token_hash TEXT NOT NULL UNIQUE,
	tenant_id TEXT NOT NULL REFERENCES tenants(tenant_id) ON DELETE CASCADE,
	agent_type TEXT NOT NULL DEFAULT 'dsh',
	port INTEGER NOT NULL,
	label TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	revoked_at TEXT,
	last_used_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_preview_shares_tenant
	ON preview_shares(tenant_id, agent_type, revoked_at, expires_at);
` + schemaV6DDL
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("store: migrate schema: %w", err)
	}
	var userVersion int
	_ = db.QueryRow(`PRAGMA user_version`).Scan(&userVersion)
	if userVersion < 1 {
		if err := migrateUsersDefaultWorkspace(db); err != nil {
			return err
		}
	}
	if userVersion < 2 {
		if err := migrateUsersPiRoamSharing(db); err != nil {
			return err
		}
	}
	if userVersion < 3 {
		if err := migrateInstancesCompositeKey(db); err != nil {
			return err
		}
	}
	if userVersion < 5 {
		if err := migrateTenantsPreviewSlug(db); err != nil {
			return err
		}
	}
	if userVersion < 6 {
		if err := migrateSchemaV6(db); err != nil {
			return err
		}
	}
	if userVersion < currentSchemaVersion {
		if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion)); err != nil {
			return fmt.Errorf("store: set user_version: %w", err)
		}
	}
	return nil
}

const schemaV6DDL = `
CREATE TABLE IF NOT EXISTS sandboxes (
	sandbox_id TEXT PRIMARY KEY,
	backend TEXT NOT NULL,
	runtime_id TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	tainted_tenant_id TEXT NOT NULL DEFAULT '',
	session_id TEXT NOT NULL DEFAULT '',
	node_id TEXT NOT NULL DEFAULT '',
	endpoint TEXT NOT NULL DEFAULT '',
	envd_access_token TEXT NOT NULL DEFAULT '',
	image_digest TEXT NOT NULL DEFAULT '',
	skill_manifest_hash TEXT NOT NULL DEFAULT '',
	workspace_path TEXT NOT NULL DEFAULT '',
	active_leases INTEGER NOT NULL DEFAULT 0,
	cold_rebuilt INTEGER NOT NULL DEFAULT 0,
	recreated_notice_pending INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	claimed_at TEXT,
	last_active_at TEXT NOT NULL,
	paused_at TEXT,
	destroyed_at TEXT,
	updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_sandboxes_state
	ON sandboxes(state, updated_at);

CREATE INDEX IF NOT EXISTS idx_sandboxes_tenant_state
	ON sandboxes(tainted_tenant_id, state, updated_at)
	WHERE tainted_tenant_id != '';

CREATE TRIGGER IF NOT EXISTS trg_sandboxes_taint_insert
BEFORE INSERT ON sandboxes
FOR EACH ROW
WHEN (NEW.state = 'warm_pool' AND NEW.tainted_tenant_id != '')
  OR (NEW.state IN ('active', 'paused') AND NEW.tainted_tenant_id = '')
BEGIN
	SELECT RAISE(ABORT, 'sandbox taint state invariant violated on insert');
END;

CREATE TRIGGER IF NOT EXISTS trg_sandboxes_taint_immutable
BEFORE UPDATE ON sandboxes
FOR EACH ROW
WHEN (OLD.tainted_tenant_id != '' AND NEW.tainted_tenant_id != OLD.tainted_tenant_id)
  OR (NEW.state = 'warm_pool' AND (OLD.tainted_tenant_id != '' OR NEW.tainted_tenant_id != ''))
  OR (NEW.state IN ('active', 'paused') AND NEW.tainted_tenant_id = '')
BEGIN
	SELECT RAISE(ABORT, 'sandbox tainted_tenant_id is immutable once set');
END;

CREATE TABLE IF NOT EXISTS artifacts (
	artifact_id TEXT PRIMARY KEY,
	tenant_id TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	sandbox_id TEXT NOT NULL DEFAULT '',
	lease_id TEXT NOT NULL DEFAULT '',
	filename TEXT NOT NULL,
	sandbox_path TEXT NOT NULL DEFAULT '',
	storage_rel_path TEXT NOT NULL,
	mime_type TEXT NOT NULL,
	size_bytes INTEGER NOT NULL,
	sha256 TEXT NOT NULL,
	created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_artifacts_tenant_created
	ON artifacts(tenant_id, created_at DESC, artifact_id ASC);

CREATE INDEX IF NOT EXISTS idx_artifacts_tenant_session
	ON artifacts(tenant_id, session_id, created_at DESC);

CREATE TABLE IF NOT EXISTS tenant_secrets (
	tenant_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	name TEXT NOT NULL,
	protocol TEXT NOT NULL DEFAULT '',
	base_url TEXT NOT NULL DEFAULT '',
	secret_ciphertext TEXT NOT NULL,
	metadata_json TEXT NOT NULL DEFAULT '{}',
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (tenant_id, kind, name)
);

CREATE INDEX IF NOT EXISTS idx_tenant_secrets_tenant_kind
	ON tenant_secrets(tenant_id, kind, name);
`

func migrateSchemaV6(db *sql.DB) error {
	if _, err := db.Exec(schemaV6DDL); err != nil {
		return fmt.Errorf("store: migrate schema v6: %w", err)
	}
	return nil
}

func tableHasColumn(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func migrateUsersDefaultWorkspace(db *sql.DB) error {
	hasCol, err := tableHasColumn(db, "users", "default_workspace")
	if err != nil {
		return fmt.Errorf("store: inspect users columns: %w", err)
	}
	if hasCol {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE users ADD COLUMN default_workspace TEXT NOT NULL DEFAULT 'dsh'`); err != nil {
		return fmt.Errorf("store: add users.default_workspace: %w", err)
	}
	return nil
}

func migrateUsersPiRoamSharing(db *sql.DB) error {
	hasCol, err := tableHasColumn(db, "users", "pi_roam_sharing_enabled")
	if err != nil {
		return fmt.Errorf("store: inspect users columns: %w", err)
	}
	if hasCol {
		return nil
	}
	if _, err := db.Exec(`ALTER TABLE users ADD COLUMN pi_roam_sharing_enabled INTEGER NOT NULL DEFAULT 0`); err != nil {
		return fmt.Errorf("store: add users.pi_roam_sharing_enabled: %w", err)
	}
	return nil
}

func migrateInstancesCompositeKey(db *sql.DB) error {
	hasAgentType, err := tableHasColumn(db, "instances", "agent_type")
	if err != nil {
		return fmt.Errorf("store: inspect instances columns: %w", err)
	}
	if hasAgentType {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin instances migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const migrationSQL = `
CREATE TABLE instances_v2 (
	tenant_id TEXT NOT NULL REFERENCES tenants(tenant_id) ON DELETE CASCADE,
	agent_type TEXT NOT NULL DEFAULT 'dsh',
	state TEXT NOT NULL,
	runtime_id TEXT NOT NULL DEFAULT '',
	endpoint TEXT NOT NULL DEFAULT '',
	last_traffic_at TEXT NOT NULL,
	next_scheduled_at TEXT,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (tenant_id, agent_type)
);

INSERT INTO instances_v2 (tenant_id, agent_type, state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at)
SELECT tenant_id, 'dsh', state, runtime_id, endpoint, last_traffic_at, next_scheduled_at, updated_at
FROM instances;

DROP TABLE instances;
ALTER TABLE instances_v2 RENAME TO instances;

CREATE INDEX IF NOT EXISTS idx_instances_schedule
	ON instances(state, next_scheduled_at)
	WHERE next_scheduled_at IS NOT NULL;
`
	if _, err := tx.Exec(migrationSQL); err != nil {
		return fmt.Errorf("store: migrate instances to composite key: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit instances migration: %w", err)
	}
	return nil
}

func migrateTenantsPreviewSlug(db *sql.DB) error {
	hasCol, err := tableHasColumn(db, "tenants", "preview_slug")
	if err != nil {
		return fmt.Errorf("store: inspect tenants columns: %w", err)
	}
	if !hasCol {
		if _, err := db.Exec(`ALTER TABLE tenants ADD COLUMN preview_slug TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("store: add tenants.preview_slug: %w", err)
		}
	}

	rows, err := db.Query(`SELECT tenant_id FROM tenants WHERE preview_slug = '' ORDER BY tenant_id ASC`)
	if err != nil {
		return fmt.Errorf("store: list tenants missing preview_slug: %w", err)
	}
	var missing []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			_ = rows.Close()
			return fmt.Errorf("store: scan tenant missing preview_slug: %w", err)
		}
		missing = append(missing, tid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	if len(missing) > 0 {
		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("store: begin preview_slug backfill: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		for _, tid := range missing {
			var assigned bool
			for salt := 0; salt < 16; salt++ {
				slug := GeneratePreviewSlug(tid, salt)
				var exists int
				err := tx.QueryRow(`SELECT 1 FROM tenants WHERE preview_slug = ?`, slug).Scan(&exists)
				if errors.Is(err, sql.ErrNoRows) {
					if _, uErr := tx.Exec(`UPDATE tenants SET preview_slug = ? WHERE tenant_id = ?`, slug, tid); uErr != nil {
						return fmt.Errorf("store: backfill preview_slug for %s: %w", tid, uErr)
					}
					assigned = true
					break
				}
				if err != nil {
					return fmt.Errorf("store: check preview_slug collision: %w", err)
				}
			}
			if !assigned {
				return fmt.Errorf("store: failed to assign unique preview_slug for %s", tid)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit preview_slug backfill: %w", err)
		}
	}

	if _, err := db.Exec(`
CREATE UNIQUE INDEX IF NOT EXISTS idx_tenants_preview_slug
	ON tenants(preview_slug)
	WHERE preview_slug != ''
`); err != nil {
		return fmt.Errorf("store: create idx_tenants_preview_slug: %w", err)
	}
	return nil
}
