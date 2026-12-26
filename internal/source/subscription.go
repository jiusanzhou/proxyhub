package source

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"go.zoe.im/proxyhub/internal/pool"
)

// SubscriptionConfig configures a multi-format subscription source.
type SubscriptionConfig struct {
	URL             string `json:"url"`
	Format          string `json:"format"`
	DefaultProtocol string `json:"default_protocol"`
	Include         string `json:"include"`
	Exclude         string `json:"exclude"`
	Timeout         string `json:"timeout"`
	MaxBytes        int64  `json:"max_bytes"`
	MaxRedirects    int    `json:"max_redirects"`
	AllowPrivate    bool   `json:"allow_private"`
}

// Subscription fetches and parses Clash, sing-box, base64, URI, and text feeds.
type Subscription struct {
	SourceName     string
	URL            string
	Format         string
	DefaultProto   pool.Protocol
	DefaultCountry string
	MaxBytes       int64
	AllowPrivate   bool
	HTTPClient     *http.Client
	include        *regexp.Regexp
	exclude        *regexp.Regexp
}

// NewSubscription validates configuration and creates a safe subscription source.
func NewSubscription(name string, config SubscriptionConfig) (*Subscription, error) {
	u, err := url.Parse(config.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("subscription %s: %w", redactedSubscriptionURL(config.URL), errInvalidScheme)
	}
	if name == "" {
		name = "custom-subscription"
	}
	if config.Format == "" {
		config.Format = formatAuto
	}
	switch config.Format {
	case formatAuto, formatClash, formatSingbox, formatBase64, formatURI, formatText:
	default:
		return nil, fmt.Errorf("unsupported subscription format %q", config.Format)
	}
	protocol := pool.Protocol(config.DefaultProtocol)
	if protocol == "" {
		protocol = pool.ProtoHTTP
	}
	switch protocol {
	case pool.ProtoHTTP, pool.ProtoHTTPS, pool.ProtoSOCKS4, pool.ProtoSOCKS5:
	default:
		return nil, fmt.Errorf("unsupported default proxy protocol %q", protocol)
	}
	timeout := 30 * time.Second
	if config.Timeout != "" {
		timeout, err = time.ParseDuration(config.Timeout)
		if err != nil || timeout <= 0 {
			return nil, fmt.Errorf("invalid subscription timeout")
		}
	}
	if config.MaxBytes < 0 || config.MaxRedirects < 0 {
		return nil, fmt.Errorf("subscription limits cannot be negative")
	}
	if config.MaxBytes == 0 {
		config.MaxBytes = 8 << 20
	}
	if config.MaxRedirects == 0 {
		config.MaxRedirects = 5
	}
	include, err := compileFilter(config.Include)
	if err != nil {
		return nil, fmt.Errorf("invalid subscription include filter")
	}
	exclude, err := compileFilter(config.Exclude)
	if err != nil {
		return nil, fmt.Errorf("invalid subscription exclude filter")
	}
	return &Subscription{
		SourceName:     name,
		URL:            config.URL,
		Format:         config.Format,
		DefaultProto:   protocol,
		DefaultCountry: "XX",
		MaxBytes:       config.MaxBytes,
		AllowPrivate:   config.AllowPrivate,
		HTTPClient:     newSubscriptionClient(timeout, config.MaxRedirects, config.AllowPrivate, nil),
		include:        include,
		exclude:        exclude,
	}, nil
}

func compileFilter(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, nil
	}
	return regexp.Compile(pattern)
}

// Name returns the configured source name.
func (s *Subscription) Name() string { return s.SourceName }

// Fetch retrieves and parses the subscription without exposing its secret URL.
func (s *Subscription) Fetch(ctx context.Context) ([]*pool.Proxy, error) {
	data, err := readSubscription(ctx, s.URL, s.HTTPClient, s.MaxBytes)
	if err != nil {
		return nil, err
	}
	items, err := parseSubscription(data, parseOptions{
		format:          s.Format,
		defaultProtocol: s.DefaultProto,
		source:          s.SourceName,
		include:         s.include,
		exclude:         s.exclude,
	})
	if err != nil {
		return nil, fmt.Errorf("subscription %s: %w", redactedSubscriptionURL(s.URL), err)
	}
	for _, p := range items {
		if p.Country == "" {
			p.Country = s.DefaultCountry
		}
	}
	return items, nil
}
