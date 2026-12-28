package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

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

// Store wraps SQLite persistence for the dsh-cloud control plane.
type Store struct {
	db *sql.DB
}

// Open initializes the SQLite database at dbPath with WAL mode and schema migrations.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("store: create parent dir: %w", err)
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)", dbPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}
	// Single writer connection keeps WAL writes serialized and deterministic.
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	// Restrict SQLite DB and WAL/SHM sidecar permissions because llm_providers stores upstream API keys.
	_ = os.Chmod(dbPath, 0o600)
	_ = os.Chmod(dbPath+"-wal", 0o600)
	_ = os.Chmod(dbPath+"-shm", 0o600)
	return &Store{db: db}, nil
}

// Close releases the SQLite database handle.
func (s *Store) Close() error {
	return s.db.Close()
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
	pi_roam_sharing_enabled INTEGER NOT NULL DEFAULT 1,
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

CREATE INDEX IF NOT EXISTS idx_user_sessions_expires
	ON user_sessions(expires_at);
`
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("store: migrate schema: %w", err)
	}
	if err := migrateUsersDefaultWorkspace(db); err != nil {
		return err
	}
	if err := migrateUsersPiRoamSharing(db); err != nil {
		return err
	}
	if err := migrateInstancesCompositeKey(db); err != nil {
		return err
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
	if _, err := db.Exec(`ALTER TABLE users ADD COLUMN pi_roam_sharing_enabled INTEGER NOT NULL DEFAULT 1`); err != nil {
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
