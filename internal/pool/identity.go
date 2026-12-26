package pool

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

const (
	// KindProxy is a proxy that can be selected for forwarding.
	KindProxy = "proxy"
	// KindNode is an export-only subscription node.
	KindNode = "node"
)

// RecordKind returns the persisted kind, defaulting legacy records to proxy.
func (p *Proxy) RecordKind() string {
	if p.Kind == KindNode {
		return KindNode
	}
	return KindProxy
}

// SourceNames returns a sorted, unique snapshot of all source attribution.
func (p *Proxy) SourceNames() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return normalizeSources(append(append([]string{}, p.Sources...), p.Source))
}

// PrimarySource returns the compatibility source field.
func (p *Proxy) PrimarySource() string {
	sources := p.SourceNames()
	if len(sources) == 0 {
		return ""
	}
	return sources[0]
}

// MergeSources adds source attribution without duplicating names.
func (p *Proxy) MergeSources(sources ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	all := append(append([]string{}, p.Sources...), p.Source)
	all = append(all, sources...)
	p.Sources = normalizeSources(all)
	p.Source = firstSource(p.Sources)
}

// Metadata returns a consistent snapshot of mutable descriptive fields.
func (p *Proxy) Metadata() (country string, anonymity Anonymity, protocol Protocol, sources []string) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.Country, p.Anonymity, p.Protocol, normalizeSources(append(append([]string{}, p.Sources...), p.Source))
}

// UpdateMetadata refreshes descriptive fields while retaining health state and
// all source attribution. Identity fields are immutable for the lifetime of a
// pool entry.
func (p *Proxy) UpdateMetadata(np *Proxy) {
	country, anonymity, protocol, sources := np.Metadata()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Country = country
	p.Anonymity = anonymity
	p.Protocol = protocol
	all := append(append([]string{}, p.Sources...), p.Source)
	all = append(all, sources...)
	p.Sources = normalizeSources(all)
	p.Source = firstSource(p.Sources)
}

func normalizeSources(sources []string) []string {
	seen := make(map[string]struct{}, len(sources))
	out := make([]string, 0, len(sources))
	for _, source := range sources {
		source = strings.TrimSpace(source)
		if source == "" {
			continue
		}
		if _, ok := seen[source]; ok {
			continue
		}
		seen[source] = struct{}{}
		out = append(out, source)
	}
	sort.Strings(out)
	return out
}

func firstSource(sources []string) string {
	if len(sources) == 0 {
		return ""
	}
	return sources[0]
}

// CanonicalizeProxy normalizes a serving proxy and computes its stable
// fingerprint. The URL remains suitable for connection and API reporting.
func CanonicalizeProxy(p *Proxy) error {
	if p.RecordKind() == KindNode {
		return CanonicalizeNode(p)
	}
	raw := strings.TrimSpace(p.URL)
	if raw == "" && p.Host != "" && p.Port > 0 {
		raw = (&url.URL{
			Scheme: string(p.Protocol),
			Host:   net.JoinHostPort(p.Host, strconv.Itoa(p.Port)),
		}).String()
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid proxy URL")
	}
	if strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") {
		return fmt.Errorf("IPv6 proxy hosts must use brackets")
	}
	scheme := strings.ToLower(u.Scheme)
	switch Protocol(scheme) {
	case ProtoHTTP, ProtoHTTPS, ProtoSOCKS4, ProtoSOCKS5:
	default:
		return fmt.Errorf("unsupported proxy protocol %q", scheme)
	}
	host := canonicalHost(u.Hostname())
	port, err := strconv.Atoi(u.Port())
	if host == "" || err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("proxy URL requires a valid host and port")
	}

	authHash := ""
	var user *url.Userinfo
	if u.User != nil {
		username := u.User.Username()
		password, hasPassword := u.User.Password()
		if hasPassword {
			user = url.UserPassword(username, password)
		} else {
			user = url.User(username)
		}
		authHash = hashString(username + "\x00" + password)
	}

	p.URL = (&url.URL{Scheme: scheme, User: user, Host: net.JoinHostPort(host, strconv.Itoa(port))}).String()
	p.Host = host
	p.Port = port
	p.Protocol = Protocol(scheme)
	p.Kind = KindProxy
	p.NodeConfig = ""
	if p.Anonymity == "" {
		p.Anonymity = AnonUnknown
	}
	if p.Country == "" {
		p.Country = "XX"
	}
	p.Fingerprint = fingerprint(KindProxy, scheme, host, port, authHash, "")
	p.Sources = normalizeSources(append(append([]string{}, p.Sources...), p.Source))
	p.Source = firstSource(p.Sources)
	return nil
}

// CanonicalizeNode validates an export-only node and computes its identity.
func CanonicalizeNode(p *Proxy) error {
	if !json.Valid([]byte(p.NodeConfig)) {
		return fmt.Errorf("invalid node config")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(p.NodeConfig)); err != nil {
		return fmt.Errorf("invalid node config")
	}
	p.NodeConfig = compact.String()

	p.Protocol = Protocol(strings.ToLower(string(p.Protocol)))
	if p.Protocol == "" {
		return fmt.Errorf("node protocol required")
	}
	p.Host = canonicalHost(p.Host)
	if p.Port < 0 || p.Port > 65535 {
		return fmt.Errorf("invalid node port")
	}
	p.Kind = KindNode
	p.Fingerprint = fingerprint(KindNode, string(p.Protocol), p.Host, p.Port, "", hashString(p.NodeConfig))
	// Node configuration can contain credentials. The display URL deliberately
	// contains only its stable fingerprint; the original config is store-only.
	p.URL = "node://" + p.Fingerprint
	if p.Country == "" {
		p.Country = "XX"
	}
	if p.Anonymity == "" {
		p.Anonymity = AnonUnknown
	}
	p.Sources = normalizeSources(append(append([]string{}, p.Sources...), p.Source))
	p.Source = firstSource(p.Sources)
	return nil
}

// FingerprintForURL resolves legacy URL-based API lookups to the canonical key.
func FingerprintForURL(raw string) (string, error) {
	p := &Proxy{URL: raw}
	if err := CanonicalizeProxy(p); err != nil {
		return "", err
	}
	return p.Fingerprint, nil
}

func fingerprint(kind, protocol, host string, port int, authHash, nodeConfigHash string) string {
	h := sha256.New()
	for _, part := range []string{kind, protocol, host, strconv.Itoa(port), authHash, nodeConfigHash} {
		h.Write([]byte(strconv.Itoa(len(part))))
		h.Write([]byte{':'})
		h.Write([]byte(part))
		h.Write([]byte{'|'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hashString(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func canonicalHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return strings.TrimSuffix(host, ".")
}
