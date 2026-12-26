package source

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.zoe.im/proxyhub/internal/pool"
)

func TestSubscriptionFetchSuccessAndDefaults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "super-secret" {
			t.Error("subscription token was not sent to the configured endpoint")
		}
		_, _ = w.Write(fixture(t, "uri.txt"))
	}))
	defer server.Close()

	s, err := NewSubscription("test", SubscriptionConfig{
		URL:          server.URL + "/private/sub?token=super-secret",
		AllowPrivate: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if s.MaxBytes != 8<<20 {
		t.Fatalf("default response limit = %d", s.MaxBytes)
	}
	items, err := s.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("got %d items", len(items))
	}
}

func TestSubscriptionRejectsPrivateAndTokenIsRedacted(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("192.0.2.1:8080"))
	}))
	defer server.Close()

	s, err := NewSubscription("secret-source", SubscriptionConfig{URL: server.URL + "/sub?token=do-not-log"})
	if err != nil {
		t.Fatal(err)
	}
	_, fetchErr := s.Fetch(context.Background())
	if fetchErr == nil || !strings.Contains(fetchErr.Error(), "private") {
		t.Fatalf("expected private-address rejection, got %v", fetchErr)
	}
	if strings.Contains(fetchErr.Error(), "do-not-log") || strings.Contains(fetchErr.Error(), "/sub") {
		t.Fatalf("secret URL leaked in error: %v", fetchErr)
	}
	if hits.Load() != 0 {
		t.Fatal("private endpoint was contacted")
	}

	var logs bytes.Buffer
	p := pool.New(pool.WithSources(s), pool.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
	_, _ = p.Refresh(context.Background())
	if strings.Contains(logs.String(), "do-not-log") || strings.Contains(logs.String(), "/sub") {
		t.Fatalf("secret URL leaked in pool logs: %s", logs.String())
	}
}

func TestSubscriptionRejectsNonHTTPWithoutLeakingToken(t *testing.T) {
	_, err := NewSubscription("bad", SubscriptionConfig{URL: "ftp://example.com/sub?token=do-not-log"})
	if err == nil || !strings.Contains(err.Error(), "only http and https") {
		t.Fatalf("expected scheme rejection, got %v", err)
	}
	if strings.Contains(err.Error(), "do-not-log") || strings.Contains(err.Error(), "/sub") {
		t.Fatalf("secret URL leaked: %v", err)
	}
}

func TestSubscriptionResponseLimit(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		t.Run(map[bool]string{false: "content-length", true: "streamed"}[streamed], func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if streamed {
					w.Header().Set("Content-Length", "")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("12345"))
					w.(http.Flusher).Flush()
					_, _ = w.Write([]byte("67890"))
					return
				}
				_, _ = w.Write([]byte("1234567890"))
			}))
			defer server.Close()
			s, err := NewSubscription("limited", SubscriptionConfig{URL: server.URL, AllowPrivate: true, MaxBytes: 8})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "exceeds 8 bytes") {
				t.Fatalf("expected size-limit error, got %v", err)
			}
		})
	}
}

func TestSubscriptionHTTPFailures(t *testing.T) {
	t.Run("redirect limit", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/loop", http.StatusFound)
		}))
		defer server.Close()
		s, err := NewSubscription("redirect", SubscriptionConfig{URL: server.URL + "/start?token=redirect-secret", AllowPrivate: true, MaxRedirects: 1})
		if err != nil {
			t.Fatal(err)
		}
		_, fetchErr := s.Fetch(context.Background())
		if fetchErr == nil || !strings.Contains(fetchErr.Error(), "redirect limit") {
			t.Fatalf("expected redirect error, got %v", fetchErr)
		}
		if strings.Contains(fetchErr.Error(), "redirect-secret") {
			t.Fatalf("redirect token leaked: %v", fetchErr)
		}
	})

	t.Run("status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("secret response body"))
		}))
		defer server.Close()
		s, _ := NewSubscription("status", SubscriptionConfig{URL: server.URL, AllowPrivate: true})
		_, err := s.Fetch(context.Background())
		if err == nil || !strings.Contains(err.Error(), "status 502") || strings.Contains(err.Error(), "secret response") {
			t.Fatalf("unexpected status error: %v", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(50 * time.Millisecond)
			_, _ = w.Write([]byte("192.0.2.1:80"))
		}))
		defer server.Close()
		s, _ := NewSubscription("timeout", SubscriptionConfig{URL: server.URL, AllowPrivate: true, Timeout: "5ms"})
		_, err := s.Fetch(context.Background())
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("expected timeout, got %v", err)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSubscriptionRejectsRedirectToPrivate(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("192.0.2.1:8080"))
	}))
	defer server.Close()

	client := newSubscriptionClient(time.Second, 2, false, nil)
	direct := client.Transport
	client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "public.test" {
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{server.URL}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}
		return direct.RoundTrip(req)
	})
	_, err := readSubscription(context.Background(), "http://public.test/start?token=redirect-private-secret", client, 1024)
	if err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("expected private redirect rejection, got %v", err)
	}
	if strings.Contains(err.Error(), "redirect-private-secret") {
		t.Fatalf("redirect token leaked: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatal("private redirect target was contacted")
	}
}

type fakeResolver struct {
	answers map[string][]net.IP
}

func (r fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	var out []net.IPAddr
	for _, ip := range r.answers[host] {
		out = append(out, net.IPAddr{IP: ip})
	}
	return out, nil
}

func TestSubscriptionDNSPolicy(t *testing.T) {
	resolver := fakeResolver{answers: map[string][]net.IP{
		"mixed.test":    {net.ParseIP("8.8.8.8"), net.ParseIP("127.0.0.1")},
		"cgnat.test":    {net.ParseIP("100.64.0.1")},
		"loopback.test": {net.ParseIP("127.0.0.1")},
	}}
	client := newSubscriptionClient(time.Second, 1, false, resolver)
	transport := client.Transport.(*http.Transport)
	if transport.Proxy != nil {
		t.Fatal("subscription transport must not inherit environment proxy settings")
	}
	for _, host := range []string{"mixed.test", "cgnat.test", "loopback.test"} {
		_, err := transport.DialContext(context.Background(), "tcp", host+":80")
		if !errors.Is(err, errForbiddenAddress) {
			t.Errorf("%s: expected forbidden-address error, got %v", host, err)
		}
	}

	req, _ := http.NewRequest(http.MethodGet, "ftp://example.com/sub", nil)
	if err := client.CheckRedirect(req, []*http.Request{{}}); !errors.Is(err, errInvalidScheme) {
		t.Fatalf("redirect scheme check: %v", err)
	}
}

func TestPublicSubscriptionIPRejectsSpecialUseRanges(t *testing.T) {
	for _, raw := range []string{
		"0.1.2.3", "100.64.0.1", "192.0.2.1", "198.18.0.1",
		"198.51.100.1", "203.0.113.1", "240.0.0.1", "2001:2::1", "2001:db8::1",
	} {
		if publicSubscriptionIP(net.ParseIP(raw)) {
			t.Errorf("%s was treated as a public subscription address", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "2001:4860:4860::8888"} {
		if !publicSubscriptionIP(net.ParseIP(raw)) {
			t.Errorf("%s was incorrectly rejected", raw)
		}
	}
}

func TestLegacyTextErrorRedaction(t *testing.T) {
	s := NewText("legacy", "http://127.0.0.1:1/private?token=legacy-secret", pool.ProtoHTTP)
	_, err := s.Fetch(context.Background())
	if err == nil {
		t.Fatal("expected connection error")
	}
	if strings.Contains(err.Error(), "legacy-secret") || strings.Contains(err.Error(), "/private") {
		t.Fatalf("legacy token leaked: %v", err)
	}
}
