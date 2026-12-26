package pool

import (
	"context"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCanonicalProxyIdentity(t *testing.T) {
	first := &Proxy{URL: "HTTP://User%20Name:p%40ss@Example.COM.:080/", Source: "zeta"}
	second := &Proxy{URL: "http://User%20Name:p%40ss@example.com:80", Source: "alpha"}
	if err := CanonicalizeProxy(first); err != nil {
		t.Fatal(err)
	}
	if err := CanonicalizeProxy(second); err != nil {
		t.Fatal(err)
	}
	if first.Fingerprint != second.Fingerprint {
		t.Fatalf("equivalent URLs have different fingerprints: %s != %s", first.Fingerprint, second.Fingerprint)
	}
	if first.URL != "http://User%20Name:p%40ss@example.com:80" {
		t.Fatalf("unexpected canonical URL: %s", first.URL)
	}
	if first.Host != "example.com" || first.Port != 80 || first.Protocol != ProtoHTTP {
		t.Fatalf("unexpected canonical fields: %+v", first)
	}

	second.URL = "http://User%20Name:other@example.com:80"
	if err := CanonicalizeProxy(second); err != nil {
		t.Fatal(err)
	}
	if first.Fingerprint == second.Fingerprint {
		t.Fatal("different credentials must have different fingerprints")
	}
}

func TestCanonicalIPv6AndInvalidAddresses(t *testing.T) {
	p := &Proxy{URL: "SOCKS5://[2001:0db8::1]:1080"}
	if err := CanonicalizeProxy(p); err != nil {
		t.Fatal(err)
	}
	if p.URL != "socks5://[2001:db8::1]:1080" || p.Host != "2001:db8::1" {
		t.Fatalf("unexpected IPv6 normalization: %+v", p)
	}
	for _, raw := range []string{"http://::1:8080", "http://example.com", "ftp://example.com:21", "http://example.com:70000"} {
		if err := CanonicalizeProxy(&Proxy{URL: raw}); err == nil {
			t.Errorf("expected %q to be rejected", raw)
		}
	}
}

func TestNodeIdentityHidesConfig(t *testing.T) {
	first := &Proxy{Kind: KindNode, Protocol: "ss", Host: "example.com", Port: 8388, NodeConfig: `{"format":"uri","config":{"uri":"ss://secret@example.com:8388"}}`}
	second := &Proxy{Kind: KindNode, Protocol: "ss", Host: "example.com", Port: 8388, NodeConfig: `{"format":"uri","config":{"uri":"ss://other@example.com:8388"}}`}
	if err := CanonicalizeProxy(first); err != nil {
		t.Fatal(err)
	}
	if err := CanonicalizeProxy(second); err != nil {
		t.Fatal(err)
	}
	if first.Fingerprint == second.Fingerprint {
		t.Fatal("different node configs must have different fingerprints")
	}
	if first.URL != "node://"+first.Fingerprint {
		t.Fatalf("unexpected node display URL: %s", first.URL)
	}
}

type identitySource struct {
	name  string
	items []*Proxy
	delay time.Duration
}

func (s identitySource) Name() string { return s.name }
func (s identitySource) Fetch(ctx context.Context) ([]*Proxy, error) {
	if s.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.delay):
		}
	}
	return s.items, nil
}

func TestRefreshFingerprintDedupAndSourceMerge(t *testing.T) {
	node := &Proxy{Kind: KindNode, Protocol: "trojan", NodeConfig: `{"format":"uri","config":{"uri":"trojan://secret@example.com:443"}}`}
	p := New(WithSources(
		identitySource{name: "beta", items: []*Proxy{{URL: "HTTP://EXAMPLE.COM:80/", Country: "US"}, node}, delay: 5 * time.Millisecond},
		identitySource{name: "alpha", items: []*Proxy{{URL: "http://example.com:80", Country: "CN"}}},
	))
	added, err := p.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if added != 2 || p.Size() != 2 {
		t.Fatalf("expected one proxy and one node, added=%d size=%d", added, p.Size())
	}
	got := p.Get("HTTP://example.com.:080/")
	if got == nil {
		t.Fatal("legacy URL lookup did not resolve canonical record")
	}
	if !reflect.DeepEqual(got.SourceNames(), []string{"alpha", "beta"}) {
		t.Fatalf("sources = %v", got.SourceNames())
	}
	if got.Country != "CN" || got.PrimarySource() != "alpha" {
		t.Fatalf("concurrent merge was not deterministic: country=%s source=%s", got.Country, got.PrimarySource())
	}
	for range 20 {
		if picked := p.Pick(PickOpts{}); picked == nil || picked.RecordKind() != KindProxy {
			t.Fatalf("node entered pick path: %+v", picked)
		}
	}
}

type refreshingSource struct {
	calls atomic.Int64
}

func (s *refreshingSource) Name() string { return "refreshing" }
func (s *refreshingSource) Fetch(context.Context) ([]*Proxy, error) {
	country := "CN"
	if s.calls.Add(1)%2 == 0 {
		country = "US"
	}
	return []*Proxy{{URL: "http://example.com:80", Country: country, Anonymity: AnonAnonymous}}, nil
}

func TestConcurrentRefreshAndMetadataReads(t *testing.T) {
	p := New(WithSources(&refreshingSource{}))
	if _, err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				if _, err := p.Refresh(context.Background()); err != nil {
					t.Error(err)
				}
				if got := p.Pick(PickOpts{Country: "CN", PreferAsian: true}); got != nil {
					_ = got.IsAsian()
					_ = got.String()
				}
				_ = p.Stats()
				for _, got := range p.All() {
					_, _, _, _ = got.Metadata()
				}
			}
		}()
	}
	wg.Wait()
}

type identityStore struct {
	items []*Proxy
}

func (s *identityStore) Save(context.Context, []*Proxy) error { return nil }
func (s *identityStore) LoadAll(context.Context) ([]*Proxy, error) {
	return s.items, nil
}

func TestRefreshRestoresHealthByFingerprint(t *testing.T) {
	historical := &Proxy{URL: "http://example.com:80", Source: "old"}
	historical.SetStats(10, 8, 2, 250_000)
	historical.SetLastUsedAt(1234)
	store := &identityStore{items: []*Proxy{historical}}
	p := New(
		WithSources(identitySource{name: "new", items: []*Proxy{{URL: "HTTP://EXAMPLE.COM.:080/"}}}),
		WithStore(store),
	)
	if _, err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := p.Get("http://example.com:80")
	if got == nil || got.SuccessCount() != 8 || got.TotalRequests() != 10 || got.LastUsedAt() != 1234 {
		t.Fatalf("historical health was not restored: %+v", got)
	}
	if !reflect.DeepEqual(got.SourceNames(), []string{"new", "old"}) {
		t.Fatalf("historical sources were not merged: %v", got.SourceNames())
	}
}

func TestNodeOnlyPoolIsUnavailableAndNotProbed(t *testing.T) {
	p := New(WithSources(identitySource{name: "nodes", items: []*Proxy{{
		Kind: KindNode, Protocol: "vmess", NodeConfig: `{"format":"uri","config":{"uri":"vmess://abc"}}`,
	}}}))
	if _, err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := p.Pick(PickOpts{}); got != nil {
		t.Fatalf("picked export-only node: %+v", got)
	}
	stats := p.Stats()
	if stats.Total != 1 || stats.Available != 0 {
		t.Fatalf("unexpected node stats: %+v", stats)
	}
	checker := NewChecker(p, CheckerConfig{Enabled: true}, nil)
	checker.runOnce(context.Background())
	if checker.Stats().TotalProbes != 0 {
		t.Fatalf("node was probed: %+v", checker.Stats())
	}
}
