package source

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

var (
	errForbiddenAddress = errors.New("private or non-public subscription address rejected")
	errRedirectLimit    = errors.New("subscription redirect limit exceeded")
	errInvalidScheme    = errors.New("only http and https subscriptions are allowed")
)

type ipResolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

func newSubscriptionClient(timeout time.Duration, maxRedirects int, allowPrivate bool, resolver ipResolver) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if maxRedirects <= 0 {
		maxRedirects = 5
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	// Environment proxies would validate the proxy's address instead of the
	// subscription destination, bypassing the per-dial SSRF policy.
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid dial address")
		}
		var ips []net.IP
		if ip := net.ParseIP(host); ip != nil {
			ips = []net.IP{ip}
		} else {
			resolved, err := resolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("subscription DNS lookup failed")
			}
			for _, answer := range resolved {
				ips = append(ips, answer.IP)
			}
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("subscription DNS returned no addresses")
		}
		if !allowPrivate {
			for _, ip := range ips {
				if !publicSubscriptionIP(ip) {
					return nil, errForbiddenAddress
				}
			}
		}

		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		var lastErr error
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("subscription connection failed")
		}
		return nil, lastErr
	}

	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return errRedirectLimit
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errInvalidScheme
			}
			return nil
		},
	}
}

var nonPublicSubscriptionNets = func() []net.IPNet {
	cidrs := []string{
		"0.0.0.0/8",       // "this host on this network"
		"100.64.0.0/10",   // carrier-grade NAT
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // documentation
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // documentation
		"203.0.113.0/24",  // documentation
		"240.0.0.0/4",     // reserved
		"2001:2::/48",     // benchmarking
		"2001:db8::/32",   // documentation
	}
	networks := make([]net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			panic(err)
		}
		networks = append(networks, *network)
	}
	return networks
}()

func publicSubscriptionIP(ip net.IP) bool {
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsLoopback() || ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	for i := range nonPublicSubscriptionNets {
		if nonPublicSubscriptionNets[i].Contains(ip) {
			return false
		}
	}
	return true
}

func readSubscription(ctx context.Context, rawURL string, client *http.Client, maxBytes int64) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("subscription %s: %w", redactedSubscriptionURL(rawURL), errInvalidScheme)
	}
	if maxBytes <= 0 {
		maxBytes = 8 << 20
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("subscription %s: invalid request", redactedSubscriptionURL(rawURL))
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("subscription %s: %s", redactedSubscriptionURL(rawURL), fetchFailureReason(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("subscription %s: status %d", redactedSubscriptionURL(rawURL), resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("subscription %s: response exceeds %d bytes", redactedSubscriptionURL(rawURL), maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("subscription %s: response read failed", redactedSubscriptionURL(rawURL))
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("subscription %s: response exceeds %d bytes", redactedSubscriptionURL(rawURL), maxBytes)
	}
	return data, nil
}

func fetchFailureReason(err error) string {
	switch {
	case errors.Is(err, errForbiddenAddress):
		return errForbiddenAddress.Error()
	case errors.Is(err, errRedirectLimit):
		return errRedirectLimit.Error()
	case errors.Is(err, errInvalidScheme):
		return errInvalidScheme.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "request timed out"
	default:
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return "request timed out"
		}
		return "request failed"
	}
}

// redactedSubscriptionURL deliberately omits userinfo, the original path, and
// query parameters. The path hash still distinguishes endpoints in logs.
func redactedSubscriptionURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "invalid://subscription"
	}
	sum := sha256.Sum256([]byte(u.EscapedPath()))
	return fmt.Sprintf("%s://%s/#%s", u.Scheme, u.Host, hex.EncodeToString(sum[:8]))
}
