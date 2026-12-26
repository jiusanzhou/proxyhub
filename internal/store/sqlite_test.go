package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"go.zoe.im/proxyhub/internal/pool"
)

const testLegacySchemaSQL = `
CREATE TABLE proxies (
	proxy_url TEXT PRIMARY KEY,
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
	source TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_proxies_country ON proxies(country);
CREATE INDEX idx_proxies_protocol ON proxies(protocol);
CREATE INDEX idx_proxies_banned ON proxies(is_banned);
`

func TestSQLiteRoundTrip(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := NewSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	p := &pool.Proxy{
		URL:      "http://1.2.3.4:8080",
		Host:     "1.2.3.4",
		Port:     8080,
		Protocol: pool.ProtoHTTP,
		Country:  "CN",
		Source:   "test",
		Sources:  []string{"other"},
	}
	p.SetStats(10, 8, 2, 500_000)

	ctx := context.Background()
	if err := st.Save(ctx, []*pool.Proxy{p}); err != nil {
		t.Fatal(err)
	}

	loaded, err := st.LoadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("want 1 proxy, got %d", len(loaded))
	}
	if loaded[0].URL != p.URL || loaded[0].SuccessCount() != 8 || loaded[0].Fingerprint != p.Fingerprint {
		t.Errorf("loaded mismatch: %+v", loaded[0])
	}
	if !reflect.DeepEqual(loaded[0].SourceNames(), []string{"other", "test"}) {
		t.Errorf("sources = %v", loaded[0].SourceNames())
	}
}

func TestSQLiteNodeRoundTrip(t *testing.T) {
	st, err := NewSQLite(filepath.Join(t.TempDir(), "nodes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	nodes := []*pool.Proxy{
		{Kind: pool.KindNode, Protocol: "ss", Host: "example.com", Port: 8388, Source: "subscription", NodeConfig: `{"format":"uri","config":{"uri":"ss://first@example.com:8388"}}`},
		{Kind: pool.KindNode, Protocol: "ss", Host: "example.com", Port: 8388, Source: "subscription", NodeConfig: `{"format":"uri","config":{"uri":"ss://second@example.com:8388"}}`},
	}
	ctx := context.Background()
	if err := st.Save(ctx, nodes); err != nil {
		t.Fatal(err)
	}
	if nodes[0].Fingerprint == nodes[1].Fingerprint {
		t.Fatal("distinct node configurations have the same fingerprint")
	}

	loaded, err := st.LoadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 2 {
		t.Fatalf("want 2 nodes, got %d", len(loaded))
	}
	byFingerprint := make(map[string]*pool.Proxy, len(loaded))
	for _, p := range loaded {
		byFingerprint[p.Fingerprint] = p
	}
	for _, want := range nodes {
		got := byFingerprint[want.Fingerprint]
		if got == nil {
			t.Fatalf("missing node %s", want.Fingerprint)
		}
		if got.RecordKind() != pool.KindNode || got.NodeConfig != want.NodeConfig || got.URL != "node://"+want.Fingerprint {
			t.Errorf("node mismatch: got %+v, want %+v", got, want)
		}
		if !reflect.DeepEqual(got.SourceNames(), []string{"subscription"}) {
			t.Errorf("node sources = %v", got.SourceNames())
		}
	}
	// Saving loaded nodes must not recompute identity from the synthetic URL.
	if err := st.Save(ctx, loaded); err != nil {
		t.Fatal(err)
	}
	loadedAgain, err := st.LoadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(loadedAgain) != 2 {
		t.Fatalf("node save/load is not idempotent: got %d rows", len(loadedAgain))
	}
}

func TestSQLiteLegacyMigrationMergesAndRecovers(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(testLegacySchemaSQL); err != nil {
		t.Fatal(err)
	}
	banUntil := time.Now().Add(time.Hour).UnixNano()
	insertLegacy := `
		INSERT INTO proxies (
			proxy_url, protocol, country, anonymity,
			total_requests, success_count, fail_count,
			last_latency_ms, avg_latency_ms_x1000,
			is_banned, ban_until_ns, last_used_at_ns, last_check_at_ns, source
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := db.Exec(insertLegacy,
		"HTTP://Example.COM.:080/", "http", "US", "unknown",
		int64(10), int64(2), int64(8), int64(90), int64(900_000),
		int64(0), int64(0), int64(10), int64(100), "zeta",
	); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(insertLegacy,
		"http://example.com:80", "http", "CN", "elite",
		int64(10), int64(9), int64(1), int64(20), int64(100_000),
		int64(1), banUntil, int64(20), int64(200), "alpha",
	); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := NewSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := st.LoadAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("want one merged proxy, got %d", len(loaded))
	}
	got := loaded[0]
	if got.URL != "http://example.com:80" || got.Fingerprint == "" || got.Country != "CN" {
		t.Errorf("unexpected canonical winner: %+v", got)
	}
	if !reflect.DeepEqual(got.SourceNames(), []string{"alpha", "zeta"}) {
		t.Errorf("merged sources = %v", got.SourceNames())
	}
	if got.TotalRequests() != 10 || got.SuccessCount() != 9 || got.FailCount() != 1 || got.BannedUntil() != banUntil || got.LastUsedAt() != 20 {
		t.Errorf("winner health was not preserved: %+v", got)
	}
	var lastLatency, lastCheck, isBanned int64
	var fingerprint, kind, sourcesJSON string
	if err := st.db.QueryRow(`
		SELECT fingerprint, last_latency_ms, last_check_at_ns, is_banned, kind, sources
		FROM proxies`).Scan(&fingerprint, &lastLatency, &lastCheck, &isBanned, &kind, &sourcesJSON); err != nil {
		t.Fatal(err)
	}
	if fingerprint != got.Fingerprint || lastLatency != 20 || lastCheck != 200 || isBanned != 1 || kind != pool.KindProxy {
		t.Errorf("persisted winner mismatch: fp=%s latency=%d check=%d banned=%d kind=%s", fingerprint, lastLatency, lastCheck, isBanned, kind)
	}
	var sources []string
	if err := json.Unmarshal([]byte(sourcesJSON), &sources); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sources, []string{"alpha", "zeta"}) {
		t.Errorf("persisted sources = %v", sources)
	}
	var legacyCount int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM proxies_legacy_v1`).Scan(&legacyCount); err != nil {
		t.Fatal(err)
	}
	if legacyCount != 2 {
		t.Errorf("recovery rows = %d, want 2", legacyCount)
	}
	assertSQLiteIndexes(t, st.db)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// A second startup sees the current schema and leaves both tables intact.
	st, err = NewSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM proxies`).Scan(&legacyCount); err != nil {
		t.Fatal(err)
	}
	if legacyCount != 1 {
		t.Errorf("current rows after idempotent startup = %d", legacyCount)
	}
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM proxies_legacy_v1`).Scan(&legacyCount); err != nil {
		t.Fatal(err)
	}
	if legacyCount != 2 {
		t.Errorf("recovery rows after idempotent startup = %d", legacyCount)
	}
}

func assertSQLiteIndexes(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.Query(`PRAGMA index_list(proxies)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	indexes := make(map[string]bool)
	for rows.Next() {
		var seq, unique, partial int
		var name, origin string
		if err := rows.Scan(&seq, &name, &unique, &origin, &partial); err != nil {
			t.Fatal(err)
		}
		indexes[name] = true
	}
	for _, name := range []string{"idx_proxies_country", "idx_proxies_protocol", "idx_proxies_banned"} {
		if !indexes[name] {
			t.Errorf("missing index %s (got %v)", name, indexes)
		}
	}
}
