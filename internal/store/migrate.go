package store

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"go.zoe.im/proxyhub/internal/pool"
)

const legacyRecoveryTable = "proxies_legacy_v1"

// proxyRecord is the storage-level representation shared by all backends.
// Keeping the legacy-only values here lets a merge retain the winning row's
// complete health state, including fields not exposed by pool.Proxy setters.
type proxyRecord struct {
	fingerprint     string
	proxyURL        string
	protocol        string
	country         string
	anonymity       string
	totalRequests   int64
	successCount    int64
	failCount       int64
	lastLatencyMs   int64
	avgLatencyX1000 int64
	isBanned        int64
	bannedUntilNs   int64
	lastUsedAtNs    int64
	lastCheckAtNs   int64
	source          string
	kind            string
	sources         string
	nodeConfig      string

	legacyURL string
}

func recordFromProxy(p *pool.Proxy, lastCheckAtNs int64) (proxyRecord, error) {
	if p == nil {
		return proxyRecord{}, fmt.Errorf("nil proxy")
	}
	// Canonical identity is immutable once assigned. In particular, do not
	// canonicalize live pool entries again while other goroutines read them.
	if p.Fingerprint == "" {
		if err := pool.CanonicalizeProxy(p); err != nil {
			return proxyRecord{}, err
		}
	}
	country, anonymity, protocol, sourceNames := p.Metadata()
	sources, err := json.Marshal(sourceNames)
	if err != nil {
		return proxyRecord{}, fmt.Errorf("marshal sources: %w", err)
	}
	isBanned := int64(0)
	if p.IsBanned() {
		isBanned = 1
	}
	return proxyRecord{
		fingerprint:     p.Fingerprint,
		proxyURL:        p.URL,
		protocol:        string(protocol),
		country:         country,
		anonymity:       string(anonymity),
		totalRequests:   p.TotalRequests(),
		successCount:    p.SuccessCount(),
		failCount:       p.FailCount(),
		lastLatencyMs:   p.LastLatencyMs(),
		avgLatencyX1000: int64(p.AvgLatencyMs() * 1000),
		isBanned:        isBanned,
		bannedUntilNs:   p.BannedUntil(),
		lastUsedAtNs:    p.LastUsedAt(),
		lastCheckAtNs:   lastCheckAtNs,
		source:          p.PrimarySource(),
		kind:            p.RecordKind(),
		sources:         string(sources),
		nodeConfig:      p.NodeConfig,
	}, nil
}

func (r proxyRecord) proxy() (*pool.Proxy, error) {
	kind := r.kind
	if kind == "" {
		kind = pool.KindProxy
	}
	p := &pool.Proxy{
		URL:         r.proxyURL,
		Protocol:    pool.Protocol(r.protocol),
		Country:     r.country,
		Anonymity:   pool.Anonymity(r.anonymity),
		Source:      r.source,
		Fingerprint: r.fingerprint,
		Kind:        kind,
		NodeConfig:  r.nodeConfig,
	}
	if strings.TrimSpace(r.sources) != "" {
		var sources []string
		if err := json.Unmarshal([]byte(r.sources), &sources); err != nil {
			return nil, fmt.Errorf("decode sources: %w", err)
		}
		p.MergeSources(sources...)
	}
	// Source remains a compatibility fallback for rows written before sources
	// was introduced, and is merged even when the JSON contains an empty list.
	p.MergeSources(r.source)
	p.SetStats(r.totalRequests, r.successCount, r.failCount, r.avgLatencyX1000)
	p.SetBannedUntil(r.bannedUntilNs)
	p.SetLastUsedAt(r.lastUsedAtNs)
	return p, nil
}

func (r proxyRecord) values(postgres bool) []any {
	isBanned := any(r.isBanned)
	if postgres {
		isBanned = r.isBanned != 0
	}
	return []any{
		r.fingerprint, r.proxyURL, r.protocol, r.country, r.anonymity,
		r.totalRequests, r.successCount, r.failCount,
		r.lastLatencyMs, r.avgLatencyX1000,
		isBanned, r.bannedUntilNs, r.lastUsedAtNs, r.lastCheckAtNs,
		r.source, r.kind, r.sources, r.nodeConfig,
	}
}

// normalizeLegacyRecords canonicalizes URL-based rows, merges duplicate
// fingerprints, and retains the healthiest row. Ties are resolved by request
// count and then the original lexical URL so equivalent legacy spellings still
// have a deterministic winner.
func normalizeLegacyRecords(records []proxyRecord) ([]proxyRecord, error) {
	type group struct {
		record  proxyRecord
		proxy   *pool.Proxy
		sources *pool.Proxy
	}
	groups := make(map[string]*group, len(records))
	for _, stored := range records {
		legacyURL := stored.proxyURL
		p, err := stored.proxy()
		if err != nil {
			return nil, fmt.Errorf("read legacy record: %w", err)
		}
		if err := pool.CanonicalizeProxy(p); err != nil {
			return nil, fmt.Errorf("canonicalize legacy record: %w", err)
		}
		r, err := recordFromProxy(p, stored.lastCheckAtNs)
		if err != nil {
			return nil, fmt.Errorf("normalize legacy record: %w", err)
		}
		// recordFromProxy reads the proxy's health state. Restore the remaining
		// persisted fields verbatim from the candidate row.
		r.lastLatencyMs = stored.lastLatencyMs
		r.isBanned = stored.isBanned
		r.legacyURL = legacyURL

		g, ok := groups[r.fingerprint]
		if !ok {
			groups[r.fingerprint] = &group{record: r, proxy: p, sources: &pool.Proxy{}}
			groups[r.fingerprint].sources.MergeSources(p.SourceNames()...)
			continue
		}
		g.sources.MergeSources(p.SourceNames()...)
		if betterLegacyRecord(r, p, g.record, g.proxy) {
			g.record = r
			g.proxy = p
		}
	}

	out := make([]proxyRecord, 0, len(groups))
	for _, g := range groups {
		r := g.record
		r.source = g.sources.PrimarySource()
		sources, err := json.Marshal(g.sources.SourceNames())
		if err != nil {
			return nil, fmt.Errorf("marshal merged sources for %s: %w", r.fingerprint, err)
		}
		r.sources = string(sources)
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].fingerprint < out[j].fingerprint })
	return out, nil
}

func betterLegacyRecord(candidate proxyRecord, candidateProxy *pool.Proxy, current proxyRecord, currentProxy *pool.Proxy) bool {
	candidateScore, currentScore := candidateProxy.Score(), currentProxy.Score()
	if candidateScore != currentScore {
		return candidateScore > currentScore
	}
	if candidate.totalRequests != current.totalRequests {
		return candidate.totalRequests > current.totalRequests
	}
	return candidate.legacyURL < current.legacyURL
}
