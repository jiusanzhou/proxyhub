package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.zoe.im/proxyhub/internal/pool"
)

type serverSource struct {
	items []*pool.Proxy
}

func (s serverSource) Name() string { return "api-test" }
func (s serverSource) Fetch(context.Context) ([]*pool.Proxy, error) {
	return s.items, nil
}

func TestPickExcludesNodesAndDoesNotExposeNodeConfig(t *testing.T) {
	p := pool.New(pool.WithSources(serverSource{items: []*pool.Proxy{
		{URL: "http://example.com:8080"},
		{Kind: pool.KindNode, Protocol: "ss", NodeConfig: `{"format":"uri","config":{"uri":"ss://secret@example.com:8388"}}`},
	}}))
	if _, err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	srv := New(p)

	response := httptest.NewRecorder()
	srv.HTTPHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/pick", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("pick status = %d, body = %s", response.Code, response.Body.String())
	}
	var picked map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &picked); err != nil {
		t.Fatal(err)
	}
	if picked["kind"] != pool.KindProxy || picked["fingerprint"] == "" {
		t.Fatalf("unexpected pick response: %v", picked)
	}
	if _, exposed := picked["node_config"]; exposed {
		t.Fatal("node config exposed by pick")
	}

	response = httptest.NewRecorder()
	srv.HTTPHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/proxies?available=true", nil))
	var available struct {
		Count   int              `json:"count"`
		Proxies []map[string]any `json:"proxies"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &available); err != nil {
		t.Fatal(err)
	}
	if available.Count != 1 || available.Proxies[0]["kind"] != pool.KindProxy {
		t.Fatalf("available list contains a node: %s", response.Body.String())
	}

	response = httptest.NewRecorder()
	srv.HTTPHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/proxies", nil))
	var listed struct {
		Count   int              `json:"count"`
		Proxies []map[string]any `json:"proxies"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if listed.Count != 2 {
		t.Fatalf("expected node in observability list: %s", response.Body.String())
	}
	for _, item := range listed.Proxies {
		if _, exposed := item["node_config"]; exposed {
			t.Fatal("raw node config exposed by list")
		}
	}
}

func TestNodeOnlyPickReturnsUnavailable(t *testing.T) {
	p := pool.New(pool.WithSources(serverSource{items: []*pool.Proxy{{
		Kind: pool.KindNode, Protocol: "vmess", NodeConfig: `{"format":"uri","config":{"uri":"vmess://abc"}}`,
	}}}))
	if _, err := p.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	New(p).HTTPHandler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/pick", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("node-only pick status = %d, body = %s", response.Code, response.Body.String())
	}
}
