// PostgreSQL store 实现
//
// 用 pgx 驱动连接，schema 与 SQLite 兼容（差异：
// - INTEGER → BIGINT
// - 主键约束 ON CONFLICT 用 PG 的 ON CONFLICT DO UPDATE）
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.zoe.im/x"

	"go.zoe.im/proxyhub/internal/pool"
)

const pgAdvisoryLockID int64 = 7418531024077569127

const pgUpsertSQL = `
	INSERT INTO proxies (
		fingerprint, proxy_url, protocol, country, anonymity,
		total_requests, success_count, fail_count,
		last_latency_ms, avg_latency_ms_x1000,
		is_banned, ban_until_ns, last_used_at_ns, last_check_at_ns,
		source, kind, sources, node_config
	) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18)
	ON CONFLICT (fingerprint) DO UPDATE SET
		proxy_url = EXCLUDED.proxy_url,
		protocol = EXCLUDED.protocol,
		country = EXCLUDED.country,
		anonymity = EXCLUDED.anonymity,
		total_requests = EXCLUDED.total_requests,
		success_count = EXCLUDED.success_count,
		fail_count = EXCLUDED.fail_count,
		last_latency_ms = EXCLUDED.last_latency_ms,
		avg_latency_ms_x1000 = EXCLUDED.avg_latency_ms_x1000,
		is_banned = EXCLUDED.is_banned,
		ban_until_ns = EXCLUDED.ban_until_ns,
		last_used_at_ns = EXCLUDED.last_used_at_ns,
		last_check_at_ns = EXCLUDED.last_check_at_ns,
		source = EXCLUDED.source,
		kind = EXCLUDED.kind,
		sources = EXCLUDED.sources,
		node_config = EXCLUDED.node_config`

// PGStore PostgreSQL 持久化
type PGStore struct {
	pool *pgxpool.Pool
}

// NewPostgres 打开 PG 连接池并初始化 schema
//
// dsn 例: postgres://user:pass@host:5432/dbname?sslmode=disable
func NewPostgres(ctx context.Context, dsn string) (*PGStore, error) {
	pcfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse pg dsn: %w", err)
	}
	// 默认值合理：MaxConns 10, MinConns 0
	pp, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, fmt.Errorf("new pg pool: %w", err)
	}
	if err := pp.Ping(ctx); err != nil {
		pp.Close()
		return nil, fmt.Errorf("pg ping: %w", err)
	}
	if err := initPGSchema(ctx, pp); err != nil {
		pp.Close()
		return nil, fmt.Errorf("init pg schema: %w", err)
	}
	return &PGStore{pool: pp}, nil
}

// Close 关闭连接池
func (s *PGStore) Close() error {
	s.pool.Close()
	return nil
}

// Save 批量 UPSERT
func (s *PGStore) Save(ctx context.Context, proxies []*pool.Proxy) error {
	if len(proxies) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	now := time.Now().UnixNano()
	for _, p := range proxies {
		r, err := recordFromProxy(p, now)
		if err != nil {
			return fmt.Errorf("save proxy: %w", err)
		}
		if _, err := tx.Exec(ctx, pgUpsertSQL, r.values(true)...); err != nil {
			return fmt.Errorf("save %s: %w", r.fingerprint, err)
		}
	}
	return tx.Commit(ctx)
}

// LoadAll 加载所有代理
func (s *PGStore) LoadAll(ctx context.Context) ([]*pool.Proxy, error) {
	rows, err := s.pool.Query(ctx, `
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
		var isBanned bool
		if err := rows.Scan(
			&r.fingerprint, &r.proxyURL, &r.protocol, &r.country, &r.anonymity,
			&r.totalRequests, &r.successCount, &r.failCount,
			&r.lastLatencyMs, &r.avgLatencyX1000,
			&isBanned, &r.bannedUntilNs, &r.lastUsedAtNs, &r.lastCheckAtNs,
			&r.source, &r.kind, &r.sources, &r.nodeConfig,
		); err != nil {
			return nil, err
		}
		if isBanned {
			r.isBanned = 1
		}
		p, err := r.proxy()
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", r.fingerprint, err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// initPGSchema serializes starters and atomically rebuilds a legacy table when
// needed. Renaming the old primary key also frees the default proxies_pkey name.
func initPGSchema(ctx context.Context, pp *pgxpool.Pool) error {
	tx, err := pp.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, pgAdvisoryLockID); err != nil {
		return err
	}

	current, exists, err := pgSchemaCurrent(ctx, tx, "proxies")
	if err != nil {
		return err
	}
	if !exists {
		if _, err := tx.Exec(ctx, createPGTableSQL); err != nil {
			return err
		}
	} else if !current {
		if err := migratePG(ctx, tx); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `
		CREATE INDEX IF NOT EXISTS idx_proxies_country ON proxies(country);
		CREATE INDEX IF NOT EXISTS idx_proxies_protocol ON proxies(protocol);
		CREATE INDEX IF NOT EXISTS idx_proxies_banned ON proxies(is_banned);
	`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const createPGTableSQL = `
CREATE TABLE proxies (
	fingerprint          TEXT PRIMARY KEY,
	proxy_url            TEXT NOT NULL,
	protocol             TEXT NOT NULL,
	country              TEXT NOT NULL DEFAULT 'XX',
	anonymity            TEXT NOT NULL DEFAULT 'unknown',
	total_requests       BIGINT NOT NULL DEFAULT 0,
	success_count        BIGINT NOT NULL DEFAULT 0,
	fail_count           BIGINT NOT NULL DEFAULT 0,
	last_latency_ms      BIGINT NOT NULL DEFAULT 0,
	avg_latency_ms_x1000 BIGINT NOT NULL DEFAULT 0,
	is_banned            BOOLEAN NOT NULL DEFAULT FALSE,
	ban_until_ns         BIGINT NOT NULL DEFAULT 0,
	last_used_at_ns      BIGINT NOT NULL DEFAULT 0,
	last_check_at_ns     BIGINT NOT NULL DEFAULT 0,
	source               TEXT NOT NULL DEFAULT '',
	kind                 TEXT NOT NULL DEFAULT 'proxy',
	sources              TEXT NOT NULL DEFAULT '[]',
	node_config          TEXT NOT NULL DEFAULT ''
)`

func pgSchemaCurrent(ctx context.Context, tx pgx.Tx, table string) (current, exists bool, err error) {
	if err := tx.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
		return false, false, err
	}
	if !exists {
		return false, false, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT column_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = $1`, table)
	if err != nil {
		return false, false, err
	}
	columns := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return false, false, err
		}
		columns[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, false, err
	}
	for _, name := range []string{"fingerprint", "proxy_url", "protocol", "country", "anonymity", "total_requests", "success_count", "fail_count", "last_latency_ms", "avg_latency_ms_x1000", "is_banned", "ban_until_ns", "last_used_at_ns", "last_check_at_ns", "source", "kind", "sources", "node_config"} {
		if !columns[name] {
			return false, true, nil
		}
	}
	var fingerprintPK bool
	err = tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM information_schema.table_constraints tc
			JOIN information_schema.key_column_usage kcu
				ON tc.constraint_schema = kcu.constraint_schema
				AND tc.constraint_name = kcu.constraint_name
				AND tc.table_name = kcu.table_name
			WHERE tc.table_schema = current_schema()
				AND tc.table_name = $1
				AND tc.constraint_type = 'PRIMARY KEY'
				AND kcu.column_name = 'fingerprint'
		)`, table).Scan(&fingerprintPK)
	return fingerprintPK, true, err
}

func migratePG(ctx context.Context, tx pgx.Tx) error {
	var recoveryExists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, legacyRecoveryTable).Scan(&recoveryExists); err != nil {
		return err
	}
	if recoveryExists {
		return fmt.Errorf("postgres migration: recovery table %s already exists", legacyRecoveryTable)
	}
	var primaryKeyName string
	if err := tx.QueryRow(ctx, `
		SELECT conname FROM pg_constraint
		WHERE conrelid = 'proxies'::regclass AND contype = 'p'`).Scan(&primaryKeyName); err != nil {
		return fmt.Errorf("postgres legacy primary key: %w", err)
	}
	renameConstraint := fmt.Sprintf("ALTER TABLE proxies RENAME CONSTRAINT %s TO proxies_legacy_v1_pkey", pgx.Identifier{primaryKeyName}.Sanitize())
	if _, err := tx.Exec(ctx, `
		DROP INDEX IF EXISTS idx_proxies_country;
		DROP INDEX IF EXISTS idx_proxies_protocol;
		DROP INDEX IF EXISTS idx_proxies_banned;
	`+renameConstraint+`;
		ALTER TABLE proxies RENAME TO proxies_legacy_v1;
	`); err != nil {
		return fmt.Errorf("postgres legacy rename: %w", err)
	}
	if _, err := tx.Exec(ctx, createPGTableSQL); err != nil {
		return fmt.Errorf("postgres create fingerprint table: %w", err)
	}

	rows, err := tx.Query(ctx, `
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
		var isBanned bool
		if err := rows.Scan(
			&r.proxyURL, &r.protocol, &r.country, &r.anonymity,
			&r.totalRequests, &r.successCount, &r.failCount,
			&r.lastLatencyMs, &r.avgLatencyX1000,
			&isBanned, &r.bannedUntilNs, &r.lastUsedAtNs, &r.lastCheckAtNs, &r.source,
		); err != nil {
			rows.Close()
			return err
		}
		if isBanned {
			r.isBanned = 1
		}
		legacy = append(legacy, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	merged, err := normalizeLegacyRecords(legacy)
	if err != nil {
		return err
	}
	for _, r := range merged {
		if _, err := tx.Exec(ctx, pgUpsertSQL, r.values(true)...); err != nil {
			return fmt.Errorf("migrate %s: %w", r.fingerprint, err)
		}
	}
	return nil
}

// PG store factory 注册
func pgCreator(cfg x.TypedLazyConfig, opts ...Option) (Store, error) {
	var c struct {
		DSN string `json:"dsn"`
	}
	if err := cfg.Unmarshal(&c); err != nil {
		return nil, fmt.Errorf("postgres config unmarshal: %w", err)
	}
	if c.DSN == "" {
		return nil, fmt.Errorf("postgres store: dsn required")
	}
	return NewPostgres(context.Background(), c.DSN)
}

func init() {
	_ = Register("postgres", pgCreator, "pg", "postgresql")
}
