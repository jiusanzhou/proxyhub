package source

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	"go.zoe.im/proxyhub/internal/pool"
)

const (
	formatAuto    = "auto"
	formatClash   = "clash"
	formatSingbox = "singbox"
	formatBase64  = "base64"
	formatURI     = "uri"
	formatText    = "text"
)

type parseOptions struct {
	format          string
	defaultProtocol pool.Protocol
	source          string
	include         *regexp.Regexp
	exclude         *regexp.Regexp
}

func (o parseOptions) normalized() parseOptions {
	if o.format == "" {
		o.format = formatAuto
	}
	if o.defaultProtocol == "" {
		o.defaultProtocol = pool.ProtoHTTP
	}
	return o
}

func (o parseOptions) accept(value string) bool {
	if o.include != nil && !o.include.MatchString(value) {
		return false
	}
	return o.exclude == nil || !o.exclude.MatchString(value)
}

func parseSubscription(data []byte, opts parseOptions) ([]*pool.Proxy, error) {
	opts = opts.normalized()
	if opts.format != formatAuto {
		items, err := parseFormat(data, opts.format, opts)
		if err != nil {
			return nil, err
		}
		if len(items) == 0 {
			return nil, fmt.Errorf("no valid entries for format %s", opts.format)
		}
		return items, nil
	}

	for _, format := range []string{formatClash, formatSingbox, formatBase64, formatURI, formatText} {
		items, err := parseFormat(data, format, opts)
		if err == nil && len(items) > 0 {
			return items, nil
		}
	}
	return nil, fmt.Errorf("no valid subscription entries")
}

func parseFormat(data []byte, format string, opts parseOptions) ([]*pool.Proxy, error) {
	switch format {
	case formatClash:
		return parseClash(data, opts)
	case formatSingbox:
		return parseSingbox(data, opts)
	case formatBase64:
		return parseBase64(data, opts)
	case formatURI:
		return parseLines(data, opts, false), nil
	case formatText:
		return parseLines(data, opts, true), nil
	default:
		return nil, fmt.Errorf("unsupported subscription format %q", format)
	}
}

func parseClash(data []byte, opts parseOptions) ([]*pool.Proxy, error) {
	jsonData, err := yaml.YAMLToJSON(data)
	if err != nil {
		return nil, fmt.Errorf("invalid clash YAML")
	}
	var doc struct {
		Proxies []map[string]any `json:"proxies"`
	}
	if err := json.Unmarshal(jsonData, &doc); err != nil || len(doc.Proxies) == 0 {
		return nil, fmt.Errorf("clash proxies list is empty or invalid")
	}
	return parseConfigEntries(doc.Proxies, formatClash, opts), nil
}

func parseSingbox(data []byte, opts parseOptions) ([]*pool.Proxy, error) {
	var doc struct {
		Outbounds []map[string]any `json:"outbounds"`
	}
	if err := json.Unmarshal(data, &doc); err != nil || len(doc.Outbounds) == 0 {
		return nil, fmt.Errorf("sing-box outbounds list is empty or invalid")
	}
	return parseConfigEntries(doc.Outbounds, formatSingbox, opts), nil
}

func parseConfigEntries(entries []map[string]any, format string, opts parseOptions) []*pool.Proxy {
	out := make([]*pool.Proxy, 0, len(entries))
	for _, entry := range entries {
		if p := parseConfigEntry(entry, format, opts); p != nil {
			out = append(out, p)
		}
	}
	return out
}

func parseConfigEntry(entry map[string]any, format string, opts parseOptions) *pool.Proxy {
	typ := strings.ToLower(configString(entry, "type"))
	if typ == "" || controlOutbound(typ) {
		return nil
	}
	name := configString(entry, "name")
	if name == "" {
		name = configString(entry, "tag")
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return nil
	}
	match := name
	if match == "" {
		match = string(raw)
	}
	if !opts.accept(match) {
		return nil
	}

	protocol := typ
	if format == formatSingbox && typ == "socks" {
		protocol = string(pool.ProtoSOCKS5)
		if configString(entry, "version") == "4" {
			protocol = string(pool.ProtoSOCKS4)
		}
	}
	if protocol == "socks5h" {
		protocol = string(pool.ProtoSOCKS5)
	}
	if typ == "http" && configTLS(entry) {
		protocol = string(pool.ProtoHTTPS)
	}

	host := configString(entry, "server")
	port := configInt(entry, "port")
	if port == 0 {
		port = configInt(entry, "server_port")
	}
	switch pool.Protocol(protocol) {
	case pool.ProtoHTTP, pool.ProtoHTTPS, pool.ProtoSOCKS4, pool.ProtoSOCKS5:
		u := &url.URL{Scheme: protocol, Host: joinHostPort(host, port)}
		username := configString(entry, "username")
		password := configString(entry, "password")
		if username != "" || password != "" {
			u.User = url.UserPassword(username, password)
		}
		p := &pool.Proxy{URL: u.String(), Country: "XX", Source: opts.source}
		if err := pool.CanonicalizeProxy(p); err != nil {
			return nil
		}
		return p
	default:
		envelope, err := json.Marshal(map[string]any{"format": format, "config": entry})
		if err != nil {
			return nil
		}
		p := &pool.Proxy{
			Kind:       pool.KindNode,
			Protocol:   pool.Protocol(protocol),
			Host:       host,
			Port:       port,
			NodeConfig: string(envelope),
			Country:    "XX",
			Source:     opts.source,
		}
		if err := pool.CanonicalizeNode(p); err != nil {
			return nil
		}
		return p
	}
}

func parseBase64(data []byte, opts parseOptions) ([]*pool.Proxy, error) {
	compact := strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\r', '\n':
			return -1
		default:
			return r
		}
	}, string(data))
	if compact == "" {
		return nil, fmt.Errorf("empty base64 subscription")
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, encoding := range encodings {
		decoded, err := encoding.DecodeString(compact)
		if err != nil {
			continue
		}
		if items := parseLines(decoded, opts, false); len(items) > 0 {
			return items, nil
		}
	}
	return nil, fmt.Errorf("invalid base64 subscription")
}

func parseLines(data []byte, opts parseOptions, allowHostPort bool) []*pool.Proxy {
	var out []*pool.Proxy
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || !opts.accept(line) {
			continue
		}
		if !strings.Contains(line, "://") {
			if !allowHostPort {
				continue
			}
			line = string(opts.defaultProtocol) + "://" + line
		}
		if p := parseURI(line, opts.source); p != nil {
			out = append(out, p)
		}
	}
	return out
}

func parseURI(line, sourceName string) *pool.Proxy {
	idx := strings.Index(line, "://")
	if idx <= 0 {
		return nil
	}
	protocol := strings.ToLower(line[:idx])
	normalized := protocol + line[idx:]
	switch pool.Protocol(protocol) {
	case pool.ProtoHTTP, pool.ProtoHTTPS, pool.ProtoSOCKS4, pool.ProtoSOCKS5:
		p := &pool.Proxy{URL: normalized, Country: "XX", Source: sourceName}
		if err := pool.CanonicalizeProxy(p); err != nil {
			return nil
		}
		return p
	default:
		envelope, _ := json.Marshal(map[string]any{
			"format": formatURI,
			"config": map[string]any{"uri": normalized},
		})
		host, port := nodeEndpoint(normalized)
		p := &pool.Proxy{
			Kind:       pool.KindNode,
			Protocol:   pool.Protocol(protocol),
			Host:       host,
			Port:       port,
			NodeConfig: string(envelope),
			Country:    "XX",
			Source:     sourceName,
		}
		if err := pool.CanonicalizeNode(p); err != nil {
			return nil
		}
		return p
	}
}

func nodeEndpoint(raw string) (string, int) {
	u, err := url.Parse(raw)
	if err != nil || u.Port() == "" {
		return "", 0
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", 0
	}
	return u.Hostname(), port
}

func configString(config map[string]any, key string) string {
	value, ok := config[key]
	if !ok {
		return ""
	}
	switch v := value.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case json.Number:
		return v.String()
	default:
		return ""
	}
}

func configInt(config map[string]any, key string) int {
	value, err := strconv.Atoi(configString(config, key))
	if err != nil {
		return 0
	}
	return value
}

func configTLS(config map[string]any) bool {
	if enabled, ok := config["tls"].(bool); ok {
		return enabled
	}
	if tlsConfig, ok := config["tls"].(map[string]any); ok {
		enabled, _ := tlsConfig["enabled"].(bool)
		return enabled
	}
	return false
}

func controlOutbound(protocol string) bool {
	switch protocol {
	case "direct", "block", "dns", "selector", "urltest", "url-test", "fallback", "loadbalance", "load-balance", "relay":
		return true
	default:
		return false
	}
}

func joinHostPort(host string, port int) string {
	return net.JoinHostPort(host, strconv.Itoa(port))
}
