package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"go.zoe.im/proxyhub/internal/pool"
)

type localD1Server struct {
	db *sql.DB

	mu       sync.Mutex
	failSQL  string
	failOnce bool
}

func (s *localD1Server) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	defer req.Body.Close()
	var statement d1Request
	if err := json.NewDecoder(req.Body).Decode(&statement); err != nil {
		writeLocalD1Error(w, err)
		return
	}
	s.mu.Lock()
	shouldFail := s.failSQL != "" && strings.TrimSpace(statement.SQL) == s.failSQL
	if shouldFail && s.failOnce {
		s.failSQL = ""
	}
	s.mu.Unlock()
	if shouldFail {
		writeLocalD1Error(w, fmt.Errorf("injected failure"))
		return
	}

	query := strings.TrimSpace(statement.SQL)
	upper := strings.ToUpper(query)
	if strings.HasPrefix(upper, "SELECT") || strings.HasPrefix(upper, "PRAGMA") {
		rows, err := s.db.QueryContext(req.Context(), query, statement.Params...)
		if err != nil {
			writeLocalD1Error(w, err)
			return
		}
		results, err := localD1Rows(rows)
		rows.Close()
		if err != nil {
			writeLocalD1Error(w, err)
			return
		}
		writeLocalD1Success(w, results)
		return
	}
	if _, err := s.db.ExecContext(req.Context(), query, statement.Params...); err != nil {
		writeLocalD1Error(w, err)
		return
	}
	writeLocalD1Success(w, nil)
}

func localD1Rows(rows *sql.Rows) ([]map[string]any, error) {
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var results []map[string]any
	for rows.Next() {
		values := make([]any, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		row := make(map[string]any, len(columns))
		for i, name := range columns {
			if value, ok := values[i].([]byte); ok {
				row[name] = string(value)
			} else {
				row[name] = values[i]
			}
		}
		results = append(results, row)
	}
	return results, rows.Err()
}

func writeLocalD1Success(w http.ResponseWriter, results []map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(d1Response{Success: true, Result: []d1ResultItem{{Results: results}}})
}

func writeLocalD1Error(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(d1Response{Success: false, Errors: []d1APIError{{Code: 1, Message: err.Error()}}})
}

func newLocalD1(t *testing.T, db *sql.DB) (*D1Store, *localD1Server) {
	t.Helper()
	backend := &localD1Server{db: db}
	server := httptest.NewServer(backend)
	t.Cleanup(server.Close)
	return &D1Store{endpoint: server.URL, client: server.Client()}, backend
}

func openLocalLegacyDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "d1.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func TestD1FreshSchemaAndNodeRoundTrip(t *testing.T) {
	db := openLocalLegacyDB(t)
	st, _ := newLocalD1(t, db)
	ctx := context.Background()
	if err := st.initSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.initSchema(ctx); err != nil {
		t.Fatalf("idempotent fresh init: %v", err)
	}
	nodes := []*pool.Proxy{
		{Kind: pool.KindNode, Protocol: "ss", Host: "example.com", Port: 8388, Source: "one", NodeConfig: `{"format":"uri","config":{"uri":"ss://first@example.com:8388"}}`},
		{Kind: pool.KindNode, Protocol: "ss", Host: "example.com", Port: 8388, Source: "two", NodeConfig: `{"format":"uri","config":{"uri":"ss://second@example.com:8388"}}`},
	}
	if err := st.Save(ctx, nodes); err != nil {
		t.Fatal(err)
	}
	loaded, err := st.LoadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 2 {
		t.Fatalf("loaded nodes = %d", len(loaded))
	}
	seen := make(map[string]string)
	for _, p := range loaded {
		seen[p.Fingerprint] = p.NodeConfig
	}
	for _, node := range nodes {
		if seen[node.Fingerprint] != node.NodeConfig {
			t.Errorf("node %s config = %q, want %q", node.Fingerprint, seen[node.Fingerprint], node.NodeConfig)
		}
	}
}

func TestD1MigrationResumesAfterActivationFailure(t *testing.T) {
	db := openLocalLegacyDB(t)
	if _, err := db.Exec(testLegacySchemaSQL); err != nil {
		t.Fatal(err)
	}
	insert := `
		INSERT INTO proxies (
			proxy_url, protocol, country, anonymity,
			total_requests, success_count, fail_count,
			last_latency_ms, avg_latency_ms_x1000,
			is_banned, ban_until_ns, last_used_at_ns, last_check_at_ns, source
		) VALUES (?, 'http', 'XX', 'unknown', ?, ?, ?, ?, ?, 0, 0, 0, 0, ?)`
	if _, err := db.Exec(insert, "HTTP://example.com:80", 10, 2, 8, 90, 900_000, "beta"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(insert, "http://EXAMPLE.com:80", 10, 9, 1, 20, 100_000, "alpha"); err != nil {
		t.Fatal(err)
	}
	st, backend := newLocalD1(t, db)
	backend.failSQL = "ALTER TABLE proxies_v2 RENAME TO proxies"
	backend.failOnce = true
	ctx := context.Background()
	if err := st.initSchema(ctx); err == nil {
		t.Fatal("expected activation failure")
	}
	assertLocalTableCount(t, db, "proxies_v2", 1)
	assertLocalTableCount(t, db, legacyRecoveryTable, 2)
	assertLocalMissingTable(t, db, "proxies")

	if err := st.initSchema(ctx); err != nil {
		t.Fatalf("resume migration: %v", err)
	}
	assertLocalTableCount(t, db, "proxies", 1)
	assertLocalTableCount(t, db, legacyRecoveryTable, 2)
	assertLocalMissingTable(t, db, "proxies_v2")
	var proxyURL, sources string
	if err := db.QueryRow(`SELECT proxy_url, sources FROM proxies`).Scan(&proxyURL, &sources); err != nil {
		t.Fatal(err)
	}
	if proxyURL != "http://example.com:80" || sources != `["alpha","beta"]` {
		t.Errorf("merged row = %q, %s", proxyURL, sources)
	}
	if err := st.initSchema(ctx); err != nil {
		t.Fatalf("idempotent completed migration: %v", err)
	}
}

func TestD1MigrationDoesNotOverwriteRecoveryTable(t *testing.T) {
	db := openLocalLegacyDB(t)
	if _, err := db.Exec(testLegacySchemaSQL); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE proxies_legacy_v1 (marker TEXT); INSERT INTO proxies_legacy_v1 VALUES ('keep')`); err != nil {
		t.Fatal(err)
	}
	st, _ := newLocalD1(t, db)
	if err := st.initSchema(context.Background()); err == nil {
		t.Fatal("expected existing recovery table to stop migration")
	}
	var marker string
	if err := db.QueryRow(`SELECT marker FROM proxies_legacy_v1`).Scan(&marker); err != nil {
		t.Fatal(err)
	}
	if marker != "keep" {
		t.Errorf("recovery marker = %q", marker)
	}
	assertLocalMissingTable(t, db, "proxies_v2")
}

func assertLocalTableCount(t *testing.T, db *sql.DB, table string, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("%s rows = %d, want %d", table, got, want)
	}
}

func assertLocalMissingTable(t *testing.T, db *sql.DB, table string) {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Errorf("table %s still exists", table)
	}
}
