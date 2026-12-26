package store

import (
	"reflect"
	"sync"
	"testing"

	"go.zoe.im/proxyhub/internal/pool"
)

func TestRecordFromProxyConcurrentMetadataUpdate(t *testing.T) {
	p := &pool.Proxy{URL: "http://example.com:80", Country: "CN", Source: "one"}
	if _, err := recordFromProxy(p, 0); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				if _, err := recordFromProxy(p, 0); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	for i := range 100 {
		country := "CN"
		if i%2 == 0 {
			country = "US"
		}
		p.UpdateMetadata(&pool.Proxy{Country: country, Protocol: pool.ProtoHTTP, Source: "two"})
	}
	wg.Wait()
	_, _, _, sources := p.Metadata()
	if !reflect.DeepEqual(sources, []string{"one", "two"}) {
		t.Fatalf("sources = %v", sources)
	}
}

func TestNormalizeLegacyRecordsDeterministicTie(t *testing.T) {
	records := []proxyRecord{
		{proxyURL: "http://example.com:80", protocol: "http", country: "CN", anonymity: "unknown", totalRequests: 4, successCount: 2, failCount: 2, avgLatencyX1000: 100_000, source: "lower"},
		{proxyURL: "HTTP://EXAMPLE.COM:80", protocol: "http", country: "US", anonymity: "unknown", totalRequests: 4, successCount: 2, failCount: 2, avgLatencyX1000: 100_000, source: "upper"},
	}
	first, err := normalizeLegacyRecords(records)
	if err != nil {
		t.Fatal(err)
	}
	second, err := normalizeLegacyRecords([]proxyRecord{records[1], records[0]})
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("merged lengths = %d, %d", len(first), len(second))
	}
	if first[0].country != "US" || second[0].country != "US" {
		t.Errorf("lexical URL did not break the tie deterministically: %q, %q", first[0].country, second[0].country)
	}
	if first[0].fingerprint != second[0].fingerprint || first[0].sources != second[0].sources {
		t.Errorf("input order changed merge: %+v vs %+v", first[0], second[0])
	}
	p, err := first[0].proxy()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.SourceNames(), []string{"lower", "upper"}) {
		t.Errorf("sources = %v", p.SourceNames())
	}
}
