// D1 store 实现（通过 Cloudflare D1 REST API）
//
// D1 是 Cloudflare 的 SQLite 兼容数据库，schema 与 sqlite.go 完全相同。
// 由于 D1 REST API 是无状态 HTTP，没有连接池概念；
// 每次操作通过 HTTP POST 发送 SQL。
//
// API 端点：
//
//	POST https://api.cloudflare.com/client/v4/accounts/{account_id}/d1/database/{database_id}/query
//	Authorization: Bearer {api_token}
//	Body: {"sql": "...", "params": [...]}
package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"go.zoe.im/proxyhub/internal/pool"
)

const (
	d1BaseURL       = "https://api.cloudflare.com/client/v4"
	d1MaxRetries    = 3
	d1RetryBaseWait = 500 * time.Millisecond
)

// D1Store 通过 Cloudflare D1 REST API 实现持久化
type D1Store struct {
	accountID  string
	databaseID string
	apiToken   string
	endpoint   string
	client     *http.Client
}

// D1Config D1 store 配置
type D1Config struct {
	AccountID  string `json:"account_id"`
	DatabaseID string `json:"database_id"`
	APIToken   string `json:"api_token"`
}

// NewD1 创建 D1Store 并初始化 schema
func NewD1(ctx context.Context, cfg D1Config) (*D1Store, error) {
	if cfg.AccountID == "" {
		return nil, fmt.Errorf("d1: account_id required")
	}
	if cfg.DatabaseID == "" {
		return nil, fmt.Errorf("d1: database_id required")
	}
	if cfg.APIToken == "" {
		return nil, fmt.Errorf("d1: api_token required")
	}

	s := &D1Store{
		accountID:  cfg.AccountID,
		databaseID: cfg.DatabaseID,
		apiToken:   cfg.APIToken,
		endpoint: fmt.Sprintf(
			"%s/accounts/%s/d1/database/%s/query",
			d1BaseURL, cfg.AccountID, cfg.DatabaseID,
		),
		client: &http.Client{Timeout: 30 * time.Second},
	}

	if err := s.initSchema(ctx); err != nil {
		return nil, fmt.Errorf("d1: init schema: %w", err)
	}
	return s, nil
}

// Close 无连接池，无需释放
func (s *D1Store) Close() error { return nil }

// d1Request 单条 SQL 的请求体
type d1Request struct {
	SQL    string `json:"sql"`
	Params []any  `json:"params"`
}

// d1Response D1 REST API 响应
type d1Response struct {
	Success bool           `json:"success"`
	Errors  []d1APIError   `json:"errors"`
	Result  []d1ResultItem `json:"result"`
}

type d1APIError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type d1ResultItem struct {
	Results []map[string]any `json:"results"`
	Meta    struct {
		RowsRead    int `json:"rows_read"`
		RowsWritten int `json:"rows_written"`
	} `json:"meta"`
}

// execSQL 发送单条 SQL（带重试）
func (s *D1Store) execSQL(ctx context.Context, sql string, params []any) (*d1Response, error) {
	body, err := json.Marshal(d1Request{SQL: sql, Params: params})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	var lastErr error
	for attempt := range d1MaxRetries {
		if attempt > 0 {
			wait := d1RetryBaseWait * time.Duration(1<<uint(attempt-1))
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(wait):
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+s.apiToken)
		req.Header.Set("Content-Type", "application/json")

		resp, err := s.client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("http: %w", err)
			continue
		}

		respBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("read body: %w", err)
			continue
		}

		// 429/5xx 重试
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("http %d: %s", resp.StatusCode, respBody)
			continue
		}

		var d1Resp d1Response
		if err := json.Unmarshal(respBody, &d1Resp); err != nil {
			return nil, fmt.Errorf("unmarshal response: %w", err)
		}
		if !d1Resp.Success {
			if len(d1Resp.Errors) > 0 {
				return nil, fmt.Errorf("d1 error %d: %s", d1Resp.Errors[0].Code, d1Resp.Errors[0].Message)
			}
			return nil, fmt.Errorf("d1: unknown error")
		}
		return &d1Resp, nil
	}
	return nil, fmt.Errorf("d1: max retries exceeded: %w", lastErr)
}

// execBatch 批量执行多条 SQL（每条独立请求，但顺序执行）
// D1 REST API 目前不支持真正的 batch，只能逐条发送。
func (s *D1Store) execBatch(ctx context.Context, stmts []d1Request) error {
	for i, stmt := range stmts {
		if _, err := s.execSQL(ctx, stmt.SQL, stmt.Params); err != nil {
			return fmt.Errorf("stmt[%d]: %w", i, err)
		}
	}
	return nil
}

// Save 批量 UPSERT（分块发送，避免请求过大）
func (s *D1Store) Save(ctx context.Context, proxies []*pool.Proxy) error {
	if len(proxies) == 0 {
		return nil
	}

	const chunkSize = 20 // D1 API 单次请求建议不超过 20 条
	now := time.Now().UnixNano()
	for i := 0; i < len(proxies); i += chunkSize {
		end := min(i+chunkSize, len(proxies))
		for _, p := range proxies[i:end] {
			r, err := recordFromProxy(p, now)
			if err != nil {
				return fmt.Errorf("save proxy: %w", err)
			}
			if _, err := s.execSQL(ctx, sqliteUpsertSQL, r.values(false)); err != nil {
				return fmt.Errorf("save %s: %w", r.fingerprint, err)
			}
		}
	}
	return nil
}

// LoadAll 加载所有代理
func (s *D1Store) LoadAll(ctx context.Context) ([]*pool.Proxy, error) {
	resp, err := s.execSQL(ctx, `
		SELECT fingerprint, proxy_url, protocol, country, anonymity,
			total_requests, success_count, fail_count,
			last_latency_ms, avg_latency_ms_x1000,
			is_banned, ban_until_ns, last_used_at_ns, last_check_at_ns,
			source, kind, sources, node_config
		FROM proxies`, nil)
	if err != nil {
		return nil, err
	}
	if len(resp.Result) == 0 {
		return nil, nil
	}

	var out []*pool.Proxy
	for _, row := range resp.Result[0].Results {
		r := d1ProxyRecord(row)
		p, err := r.proxy()
		if err != nil {
			return nil, fmt.Errorf("load %s: %w", r.fingerprint, err)
		}
		out = append(out, p)
	}
	return out, nil
}

func d1ProxyRecord(row map[string]any) proxyRecord {
	r := proxyRecord{}
	r.fingerprint, _ = row["fingerprint"].(string)
	r.proxyURL, _ = row["proxy_url"].(string)
	r.protocol, _ = row["protocol"].(string)
	r.country, _ = row["country"].(string)
	r.anonymity, _ = row["anonymity"].(string)
	r.source, _ = row["source"].(string)
	r.kind, _ = row["kind"].(string)
	r.sources, _ = row["sources"].(string)
	r.nodeConfig, _ = row["node_config"].(string)
	r.totalRequests = toInt64(row["total_requests"])
	r.successCount = toInt64(row["success_count"])
	r.failCount = toInt64(row["fail_count"])
	r.lastLatencyMs = toInt64(row["last_latency_ms"])
	r.avgLatencyX1000 = toInt64(row["avg_latency_ms_x1000"])
	r.isBanned = toInt64(row["is_banned"])
	r.bannedUntilNs = toInt64(row["ban_until_ns"])
	r.lastUsedAtNs = toInt64(row["last_used_at_ns"])
	r.lastCheckAtNs = toInt64(row["last_check_at_ns"])
	return r
}

// toInt64 JSON number → int64（D1 返回 float64）
func toInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	case json.Number:
		i, _ := n.Int64()
		return i
	}
	return 0
}

// initSchema performs a resumable, staged rebuild because the D1 REST API does
// not provide a multi-statement transaction. proxies_v2 is fully populated
// before the original table is renamed to its retained recovery table.
func (s *D1Store) initSchema(ctx context.Context) error {
	tables, err := s.d1TableNames(ctx)
	if err != nil {
		return err
	}
	hasProxies := tables["proxies"]
	hasV2 := tables["proxies_v2"]
	hasLegacy := tables[legacyRecoveryTable]

	if !hasProxies {
		if hasV2 && hasLegacy {
			return s.finishD1Migration(ctx)
		}
		if hasV2 {
			return fmt.Errorf("d1 migration: proxies_v2 exists without proxies or %s", legacyRecoveryTable)
		}
		if _, err := s.execSQL(ctx, createSQLiteTableSQL("proxies"), nil); err != nil {
			return err
		}
		return s.createD1Indexes(ctx)
	}

	current, err := s.d1ProxiesSchemaCurrent(ctx)
	if err != nil {
		return err
	}
	if current {
		if hasV2 {
			return fmt.Errorf("d1 migration: current proxies and proxies_v2 both exist")
		}
		return s.createD1Indexes(ctx)
	}
	if hasLegacy {
		return fmt.Errorf("d1 migration: recovery table %s already exists", legacyRecoveryTable)
	}
	if !hasV2 {
		if _, err := s.execSQL(ctx, createSQLiteTableSQL("proxies_v2"), nil); err != nil {
			return fmt.Errorf("d1 create staging table: %w", err)
		}
	}

	legacy, err := s.d1LegacyRecords(ctx)
	if err != nil {
		return err
	}
	merged, err := normalizeLegacyRecords(legacy)
	if err != nil {
		return err
	}
	v2UpsertSQL := strings.Replace(sqliteUpsertSQL, "INSERT INTO proxies", "INSERT INTO proxies_v2", 1)
	for _, r := range merged {
		if _, err := s.execSQL(ctx, v2UpsertSQL, r.values(false)); err != nil {
			return fmt.Errorf("migrate %s: %w", r.fingerprint, err)
		}
	}
	// Old indexes retain their global names after a table rename. They are safe
	// to remove once every merged row has reached the staging table.
	if err := s.execBatch(ctx, []d1Request{
		{SQL: `DROP INDEX IF EXISTS idx_proxies_country`},
		{SQL: `DROP INDEX IF EXISTS idx_proxies_protocol`},
		{SQL: `DROP INDEX IF EXISTS idx_proxies_banned`},
		{SQL: `ALTER TABLE proxies RENAME TO proxies_legacy_v1`},
	}); err != nil {
		return err
	}
	return s.finishD1Migration(ctx)
}

func (s *D1Store) finishD1Migration(ctx context.Context) error {
	if _, err := s.execSQL(ctx, `ALTER TABLE proxies_v2 RENAME TO proxies`, nil); err != nil {
		return fmt.Errorf("d1 activate staging table: %w", err)
	}
	return s.createD1Indexes(ctx)
}

func (s *D1Store) createD1Indexes(ctx context.Context) error {
	return s.execBatch(ctx, []d1Request{
		{SQL: `CREATE INDEX IF NOT EXISTS idx_proxies_country ON proxies(country)`},
		{SQL: `CREATE INDEX IF NOT EXISTS idx_proxies_protocol ON proxies(protocol)`},
		{SQL: `CREATE INDEX IF NOT EXISTS idx_proxies_banned ON proxies(is_banned)`},
	})
}

func (s *D1Store) d1TableNames(ctx context.Context) (map[string]bool, error) {
	resp, err := s.execSQL(ctx, `
		SELECT name FROM sqlite_master
		WHERE type = 'table' AND name IN ('proxies', 'proxies_v2', 'proxies_legacy_v1')`, nil)
	if err != nil {
		return nil, err
	}
	tables := make(map[string]bool)
	if len(resp.Result) == 0 {
		return tables, nil
	}
	for _, row := range resp.Result[0].Results {
		name, _ := row["name"].(string)
		tables[name] = true
	}
	return tables, nil
}

func (s *D1Store) d1ProxiesSchemaCurrent(ctx context.Context) (bool, error) {
	resp, err := s.execSQL(ctx, `PRAGMA table_info(proxies)`, nil)
	if err != nil {
		return false, err
	}
	if len(resp.Result) == 0 {
		return false, nil
	}
	columns := make(map[string]bool)
	fingerprintPK := false
	for _, row := range resp.Result[0].Results {
		name, _ := row["name"].(string)
		columns[name] = true
		if name == "fingerprint" && toInt64(row["pk"]) > 0 {
			fingerprintPK = true
		}
	}
	for _, name := range []string{"fingerprint", "proxy_url", "protocol", "country", "anonymity", "total_requests", "success_count", "fail_count", "last_latency_ms", "avg_latency_ms_x1000", "is_banned", "ban_until_ns", "last_used_at_ns", "last_check_at_ns", "source", "kind", "sources", "node_config"} {
		if !columns[name] {
			return false, nil
		}
	}
	return fingerprintPK, nil
}

func (s *D1Store) d1LegacyRecords(ctx context.Context) ([]proxyRecord, error) {
	resp, err := s.execSQL(ctx, `
		SELECT proxy_url, protocol, country, anonymity,
			total_requests, success_count, fail_count,
			last_latency_ms, avg_latency_ms_x1000,
			is_banned, ban_until_ns, last_used_at_ns, last_check_at_ns, source
		FROM proxies`, nil)
	if err != nil {
		return nil, err
	}
	if len(resp.Result) == 0 {
		return nil, nil
	}
	records := make([]proxyRecord, 0, len(resp.Result[0].Results))
	for _, row := range resp.Result[0].Results {
		records = append(records, d1ProxyRecord(row))
	}
	return records, nil
}
