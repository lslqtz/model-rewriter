package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestParseMappings(t *testing.T) {
	m, err := parseMappings([]string{
		"codex-auto-review:grok-4.5",
		"gpt-5.6-sol:grok-4.5",
		"default:fallback-model",
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.exact["codex-auto-review"] != "grok-4.5" {
		t.Fatalf("got %q", m.exact["codex-auto-review"])
	}
	if m.exact["gpt-5.6-sol"] != "grok-4.5" {
		t.Fatalf("got %q", m.exact["gpt-5.6-sol"])
	}
	if m.defaultModel != "fallback-model" {
		t.Fatalf("default=%q", m.defaultModel)
	}
}

func TestParseMappingsInvalid(t *testing.T) {
	if _, err := parseMappings([]string{"nocolon"}); err == nil {
		t.Fatal("expected error for nocolon")
	}
	if _, err := parseMappings([]string{"default:x", "default:y"}); err == nil {
		t.Fatal("expected duplicate default error")
	}
	if _, err := parseMappings([]string{"a:b", "a:c"}); err == nil {
		t.Fatal("expected duplicate mapping error")
	}
	if _, err := parseMappings([]string{":out"}); err == nil {
		t.Fatal("expected empty input error")
	}
	if _, err := parseMappings([]string{"in:"}); err == nil {
		t.Fatal("expected empty output error")
	}
}

func TestMapExactAndPassthrough(t *testing.T) {
	m, err := parseMappings([]string{"gpt-4o:mapped-4o"})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Map("gpt-4o"); got != "mapped-4o" {
		t.Fatalf("got %q", got)
	}
	if got := m.Map("unknown"); got != "unknown" {
		t.Fatalf("passthrough failed: %q", got)
	}
}

func TestMapDefault(t *testing.T) {
	m, err := parseMappings([]string{"gpt-4o:mapped-4o", "default:fallback"})
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Map("gpt-4o"); got != "mapped-4o" {
		t.Fatalf("exact should win: %q", got)
	}
	if got := m.Map("unknown"); got != "fallback" {
		t.Fatalf("default should apply: %q", got)
	}
	if got := m.Map(""); got != "fallback" {
		t.Fatalf("empty should use default: %q", got)
	}
}

func TestRewriteModelBody(t *testing.T) {
	m, _ := parseMappings([]string{"in:out", "default:def"})
	body := []byte(`{"model":"in","messages":[{"role":"user","content":"hi"}]}`)
	out, original, rewritten, changed, err := rewriteModelBody(body, m)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || original != "in" || rewritten != "out" {
		t.Fatalf("changed=%v original=%q rewritten=%q", changed, original, rewritten)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["model"] != "out" {
		t.Fatalf("model=%v", parsed["model"])
	}
	if _, ok := parsed["messages"]; !ok {
		t.Fatal("messages lost")
	}
}

func TestRewriteModelBodyDefault(t *testing.T) {
	m, _ := parseMappings([]string{"default:def"})
	body := []byte(`{"model":"anything","input":"x"}`)
	out, _, rewritten, changed, err := rewriteModelBody(body, m)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || rewritten != "def" {
		t.Fatalf("changed=%v rewritten=%q", changed, rewritten)
	}
	var parsed map[string]any
	_ = json.Unmarshal(out, &parsed)
	if parsed["model"] != "def" {
		t.Fatalf("model=%v", parsed["model"])
	}
}

func TestRewriteModelBodyPassthrough(t *testing.T) {
	m, _ := parseMappings([]string{"a:b"})
	body := []byte(`{"model":"keep-me","n":1}`)
	out, original, rewritten, changed, err := rewriteModelBody(body, m)
	if err != nil {
		t.Fatal(err)
	}
	if changed || original != "keep-me" || rewritten != "keep-me" {
		t.Fatalf("expected unchanged, changed=%v %q->%q", changed, original, rewritten)
	}
	if string(out) != string(body) {
		t.Fatalf("body should be identical when unchanged")
	}
}

func TestIsRewritablePath(t *testing.T) {
	yes := []string{
		"/v1/chat/completions",
		"/v1/chat/completions/",
		"/chat/completions",
		"/v1/responses",
		"/responses",
		"/openai/v1/chat/completions",
	}
	for _, p := range yes {
		if !isRewritablePath(p) {
			t.Fatalf("expected rewritable: %s", p)
		}
	}
	no := []string{"/v1/models", "/health", "/v1/embeddings", "/v1/chat"}
	for _, p := range no {
		if isRewritablePath(p) {
			t.Fatalf("expected not rewritable: %s", p)
		}
	}
}

type captureTransport struct {
	path string
	body string
}

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.path = req.URL.Path
	b, _ := io.ReadAll(req.Body)
	c.body = string(b)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		Request:    req,
	}, nil
}

func newTestProxy(mappings []string, transport http.RoundTripper) *proxyHandler {
	mapper, err := parseMappings(mappings)
	if err != nil {
		panic(err)
	}
	u := mustParse("http://upstream.example")
	h := newProxyHandler(u, mapper, silentLogger())
	h.proxy.Transport = transport
	return h
}

func TestProxyRewritesChatCompletions(t *testing.T) {
	cap := &captureTransport{}
	h := newTestProxy([]string{"codex-auto-review:grok-4.5"}, cap)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"codex-auto-review","messages":[{"role":"user","content":"hi"}]}`,
	))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	if rr.Code != 200 {
		t.Fatalf("status %d body %s", rr.Code, rr.Body.String())
	}
	if cap.path != "/v1/chat/completions" {
		t.Fatalf("path=%s", cap.path)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(cap.body), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["model"] != "grok-4.5" {
		t.Fatalf("upstream model=%v body=%s", parsed["model"], cap.body)
	}
}

func TestProxyRewritesResponses(t *testing.T) {
	cap := &captureTransport{}
	h := newTestProxy([]string{"gpt-5.6-sol:grok-4.5", "default:other"}, cap)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(
		`{"model":"gpt-5.6-sol","input":"hello"}`,
	))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	var parsed map[string]any
	_ = json.Unmarshal([]byte(cap.body), &parsed)
	if parsed["model"] != "grok-4.5" {
		t.Fatalf("model=%v", parsed["model"])
	}
}

func TestProxyDefaultMapping(t *testing.T) {
	cap := &captureTransport{}
	h := newTestProxy([]string{"default:grok-4.5"}, cap)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"some-unknown","messages":[]}`,
	))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)

	var parsed map[string]any
	_ = json.Unmarshal([]byte(cap.body), &parsed)
	if parsed["model"] != "grok-4.5" {
		t.Fatalf("model=%v", parsed["model"])
	}
}

func mustParse(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil {
		panic(err)
	}
	return u
}

func silentLogger() *log.Logger {
	return log.New(io.Discard, "", 0)
}
