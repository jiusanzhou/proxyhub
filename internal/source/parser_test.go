package source

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"go.zoe.im/proxyhub/internal/pool"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSubscriptionFormatsAndAutoDetection(t *testing.T) {
	tests := []struct {
		name     string
		fixture  string
		format   string
		count    int
		proxies  int
		contains []string
	}{
		{name: "clash", fixture: "clash.yaml", format: formatClash, count: 4, proxies: 2, contains: []string{"http://user%20name:p%40ss@example.com:8080", "socks5://[2001:db8::1]:1080"}},
		{name: "singbox", fixture: "singbox.json", format: formatSingbox, count: 3, proxies: 2, contains: []string{"https://user:pass@secure.example.com:443", "socks4://198.51.100.10:1080"}},
		{name: "base64", fixture: "base64.txt", format: formatBase64, count: 3, proxies: 2, contains: []string{"http://user:~~~@example.com:80", "socks5://[2001:db8::1]:1080"}},
		{name: "uri", fixture: "uri.txt", format: formatURI, count: 3, proxies: 2, contains: []string{"http://user%20name:p%40ss@example.com:8080", "socks5://[2001:db8::2]:1080"}},
		{name: "text", fixture: "text.txt", format: formatText, count: 2, proxies: 2, contains: []string{"http://192.0.2.10:8080", "http://[2001:db8::3]:1080"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, format := range []string{test.format, formatAuto} {
				opts := parseOptions{format: format, defaultProtocol: pool.ProtoHTTP, source: "fixture"}
				items, err := parseSubscription(fixture(t, test.fixture), opts)
				if err != nil {
					t.Fatalf("format %s: %v", format, err)
				}
				if len(items) != test.count {
					t.Fatalf("format %s: got %d items, want %d", format, len(items), test.count)
				}
				var urls []string
				proxyCount := 0
				for _, p := range items {
					urls = append(urls, p.URL)
					if p.RecordKind() == pool.KindProxy {
						proxyCount++
					} else if !strings.HasPrefix(p.URL, "node://") || !strings.Contains(p.NodeConfig, `"format"`) {
						t.Fatalf("invalid node record: %+v", p)
					}
				}
				if proxyCount != test.proxies {
					t.Fatalf("format %s: got %d serving proxies, want %d", format, proxyCount, test.proxies)
				}
				joined := strings.Join(urls, "\n")
				for _, expected := range test.contains {
					if !strings.Contains(joined, expected) {
						t.Errorf("format %s: missing %q in %s", format, expected, joined)
					}
				}
			}
		})
	}
}

func TestSubscriptionFilters(t *testing.T) {
	items, err := parseSubscription(fixture(t, "clash.yaml"), parseOptions{
		format:  formatClash,
		source:  "fixture",
		include: regexp.MustCompile(`(?i)node`),
		exclude: regexp.MustCompile(`(?i)vmess`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].RecordKind() != pool.KindNode || !strings.Contains(items[0].NodeConfig, "SS node") {
		t.Fatalf("unexpected filtered entries: %+v", items)
	}
}

func TestLegacyTextAcceptsFullURI(t *testing.T) {
	items, err := parseSubscription([]byte("http://user:pass@example.com:3128\n"), parseOptions{format: formatText, source: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].URL != "http://user:pass@example.com:3128" {
		t.Fatalf("unexpected legacy URI result: %+v", items)
	}
}

func TestForcedFormatRejectsEmptyResults(t *testing.T) {
	if _, err := parseSubscription([]byte("not a subscription"), parseOptions{format: formatClash}); err == nil {
		t.Fatal("expected invalid Clash input to fail")
	}
	if _, err := parseSubscription([]byte("# comments only"), parseOptions{format: formatURI}); err == nil {
		t.Fatal("expected empty URI input to fail")
	}
}
