// Package store 代理池持久化（SQLite 实现）
package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动，无需 CGO

	"go.zoe.im/proxyhub/internal/pool"
)

const sqliteUpsertSQL = `
	INSERT INTO proxies (
		fingerprint, proxy_url, protocol, country, anonymity,
		total_requests, success_count, fail_count,
		last_latency_ms, avg_latency_ms_x1000,
		is_banned, ban_until_ns, last_used_at_ns, last_check_at_ns,
		source, kind, sources, node_config
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(fingerprint) DO UPDATE SET
		proxy_url = excluded.proxy_url,
		protocol = excluded.protocol,
		country = excluded.country,
		anonymity = excluded.anonymity,
		total_requests = excluded.total_requests,
		success_count = excluded.success_count,
		fail_count = excluded.fail_count,
		last_latency_ms = excluded.last_latency_ms,
		avg_latency_ms_x1000 = excluded.avg_latency_ms_x1000,
		is_banned = excluded.is_banned,
		ban_until_ns = excluded.ban_until_ns,
		last_used_at_ns = excluded.last_used_at_ns,
		last_check_at_ns = excluded.last_check_at_ns,
		source = excluded.source,
		kind = excluded.kind,
		sources = excluded.sources,
		node_config = excluded.node_config`

// SQLiteStore 基于 SQLite 的持久化（零依赖）
type SQLiteStore struct {
	db *sql.DB
}

// NewSQLite 打开/创建 SQLite 数据库
func NewSQLite(path string) (*SQLiteStore, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite 单写
	if err := initSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return &SQLiteStore{db: db}, nil
}

// Close 关闭
func (s *SQLiteStore) Close() error { return s.db.Close() }

// Save 批量 UPSERT
func (s *SQLiteStore) Save(ctx context.Context, proxies []*pool.Proxy) error {
	if len(proxies) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, sqliteUpsertSQL)
	if err != nil {
		return err
	}
	defer stmt.Close()

	now := time.Now().UnixNano()
	for _, p := range proxies {
		r, err := recordFromProxy(p, now)
		if err != nil {
			return fmt.Errorf("save proxy: %w", err)
		}
		if _, err := stmt.ExecContext(ctx, r.values(false)...); err != nil {
			return fmt.Errorf("save %s: %w", r.fingerprint, err)
		}
	}
	return tx.Commit()
}

// LoadAll 加载所有代理
func (s *SQLiteStore) LoadAll(ctx context.Context) ([]*pool.Proxy, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT fingerprint, proxy_url, protocol, country, anonymity,
			total_requests, success_count, fail_count,
			last_latency_ms, avg_latency_ms_x1000,
			is_banned, ban_until_ns, last_used_at_ns, last_check_at_ns,
			source, kind, sources, node_config
		FROM proxies
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*pool.Proxy
	for rows.Next() {
		var r proxyRecord
		if err := rows.Scan(
			&r.fingerprint, &r.proxyURL, &r.protocol, &r.country, &r.anonymity,
			&r.totalRequests, &r.successCount, &r.failCount,
			&r.lastLatencyMs, &r.avgLatencyX1000,
			&r.isBanned, &r.bannedUntilNs, &r.lastUsedAtNs, &r.lastCheckAtNs,
			&r.source, &r.kind, &r.sources, &r.nodeConfig,
		); err != nil {
			return nil, err
		}
		p, err := r.proxy()
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", r.fingerprint, err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// initSchema creates a fresh schema or atomically rebuilds the legacy URL-keyed
// table. The old rows remain available in proxies_legacy_v1 after migration.
func initSchema(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	current, exists, err := sqliteSchemaCurrent(tx, "proxies")
	if err != nil {
		return err
	}
	if !exists {
		if _, err := tx.Exec(createSQLiteTableSQL("proxies")); err != nil {
			return err
		}
	} else if !current {
		if err := migrateSQLite(tx); err != nil {
			return err
		}
	}
	if err := createSQLiteIndexes(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func createSQLiteTableSQL(table string) string {
	return fmt.Sprintf(`CREATE TABLE %s (
		fingerprint TEXT PRIMARY KEY,
		proxy_url TEXT NOT NULL,
		protocol TEXT NOT NULL,
		country TEXT NOT NULL DEFAULT 'XX',
		anonymity TEXT NOT NULL DEFAULT 'unknown',
		total_requests INTEGER NOT NULL DEFAULT 0,
		success_count INTEGER NOT NULL DEFAULT 0,
		fail_count INTEGER NOT NULL DEFAULT 0,
		last_latency_ms INTEGER NOT NULL DEFAULT 0,
		avg_latency_ms_x1000 INTEGER NOT NULL DEFAULT 0,
		is_banned INTEGER NOT NULL DEFAULT 0,
		ban_until_ns INTEGER NOT NULL DEFAULT 0,
		last_used_at_ns INTEGER NOT NULL DEFAULT 0,
		last_check_at_ns INTEGER NOT NULL DEFAULT 0,
		source TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL DEFAULT 'proxy',
		sources TEXT NOT NULL DEFAULT '[]',
		node_config TEXT NOT NULL DEFAULT ''
	)`, table)
}

func createSQLiteIndexes(tx *sql.Tx) error {
	_, err := tx.Exec(`
		CREATE INDEX IF NOT EXISTS idx_proxies_country ON proxies(country);
		CREATE INDEX IF NOT EXISTS idx_proxies_protocol ON proxies(protocol);
		CREATE INDEX IF NOT EXISTS idx_proxies_banned ON proxies(is_banned);
	`)
	return err
}

func sqliteSchemaCurrent(tx *sql.Tx, table string) (current, exists bool, err error) {
	rows, err := tx.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, false, err
	}
	defer func() { _ = rows.Close() }()

	columns := make(map[string]bool)
	fingerprintPK := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			return false, false, err
		}
		columns[name] = true
		if name == "fingerprint" && pk > 0 {
			fingerprintPK = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, false, err
	}
	exists = len(columns) > 0
	if !exists {
		return false, false, nil
	}
	for _, name := range []string{"fingerprint", "proxy_url", "protocol", "country", "anonymity", "total_requests", "success_count", "fail_count", "last_latency_ms", "avg_latency_ms_x1000", "is_banned", "ban_until_ns", "last_used_at_ns", "last_check_at_ns", "source", "kind", "sources", "node_config"} {
		if !columns[name] {
			return false, true, nil
		}
	}
	return fingerprintPK, true, nil
}

func migrateSQLite(tx *sql.Tx) error {
	_, recoveryExists, err := sqliteSchemaCurrent(tx, legacyRecoveryTable)
	if err != nil {
		return err
	}
	if recoveryExists {
		return fmt.Errorf("sqlite migration: recovery table %s already exists", legacyRecoveryTable)
	}
	// SQLite retains index names when their table is renamed. Drop them first so
	// the new proxies table can recreate the original names.
	if _, err := tx.Exec(`
		DROP INDEX IF EXISTS idx_proxies_country;
		DROP INDEX IF EXISTS idx_proxies_protocol;
		DROP INDEX IF EXISTS idx_proxies_banned;
		ALTER TABLE proxies RENAME TO proxies_legacy_v1;
	`); err != nil {
		return fmt.Errorf("sqlite legacy rename: %w", err)
	}
	if _, err := tx.Exec(createSQLiteTableSQL("proxies")); err != nil {
		return fmt.Errorf("sqlite create fingerprint table: %w", err)
	}

	rows, err := tx.Query(`
		SELECT proxy_url, protocol, country, anonymity,
			total_requests, success_count, fail_count,
			last_latency_ms, avg_latency_ms_x1000,
			is_banned, ban_until_ns, last_used_at_ns, last_check_at_ns, source
		FROM proxies_legacy_v1
	`)
	if err != nil {
		return err
	}
	var legacy []proxyRecord
	for rows.Next() {
		var r proxyRecord
		if err := rows.Scan(
			&r.proxyURL, &r.protocol, &r.country, &r.anonymity,
			&r.totalRequests, &r.successCount, &r.failCount,
			&r.lastLatencyMs, &r.avgLatencyX1000,
			&r.isBanned, &r.bannedUntilNs, &r.lastUsedAtNs, &r.lastCheckAtNs, &r.source,
		); err != nil {
			_ = rows.Close()
			return err
		}
		legacy = append(legacy, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	merged, err := normalizeLegacyRecords(legacy)
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(sqliteUpsertSQL)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for _, r := range merged {
		if _, err := stmt.Exec(r.values(false)...); err != nil {
			return fmt.Errorf("migrate %s: %w", r.fingerprint, err)
		}
	}
	return nil
}
