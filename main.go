package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// ModelMapper rewrites request model names according to configured mappings.
// If a model is not in the map, it is passed through unchanged unless a
// "default" mapping exists, in which case that mapping is used.
type ModelMapper struct {
	exact        map[string]string
	defaultModel string
}

func parseMappings(args []string) (*ModelMapper, error) {
	m := &ModelMapper{exact: make(map[string]string)}
	for _, arg := range args {
		arg = strings.TrimSpace(arg)
		if arg == "" {
			continue
		}
		// Split on the first ':' only (output model may itself contain ':').
		in, out, ok := strings.Cut(arg, ":")
		if !ok {
			return nil, fmt.Errorf("invalid mapping %q; expected input-model:output-model", arg)
		}
		in = strings.TrimSpace(in)
		out = strings.TrimSpace(out)
		if in == "" || out == "" {
			return nil, fmt.Errorf("invalid mapping %q; empty input or output model", arg)
		}
		if in == "default" {
			if m.defaultModel != "" {
				return nil, fmt.Errorf("duplicate default mapping")
			}
			m.defaultModel = out
			continue
		}
		if _, exists := m.exact[in]; exists {
			return nil, fmt.Errorf("duplicate mapping for %q", in)
		}
		m.exact[in] = out
	}
	return m, nil
}

// Map returns the rewritten model name.
func (m *ModelMapper) Map(model string) string {
	if out, ok := m.exact[model]; ok {
		return out
	}
	if m.defaultModel != "" {
		return m.defaultModel
	}
	return model
}

func (m *ModelMapper) String() string {
	var b strings.Builder
	for in, out := range m.exact {
		fmt.Fprintf(&b, "  %s -> %s\n", in, out)
	}
	if m.defaultModel != "" {
		fmt.Fprintf(&b, "  default -> %s\n", m.defaultModel)
	}
	if b.Len() == 0 {
		return "  (no mappings; all models pass through)\n"
	}
	return b.String()
}

// rewriteModelBody finds the top-level "model" field in a JSON object body
// and replaces it according to the mapper.
func rewriteModelBody(body []byte, mapper *ModelMapper) (newBody []byte, original, rewritten string, changed bool, err error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return body, "", "", false, nil
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return body, "", "", false, nil
	}

	modelRaw, ok := raw["model"]
	if !ok {
		return body, "", "", false, nil
	}

	var model string
	if err := json.Unmarshal(modelRaw, &model); err != nil {
		return body, "", "", false, nil
	}

	mapped := mapper.Map(model)
	if mapped == model {
		return body, model, model, false, nil
	}

	mappedJSON, err := json.Marshal(mapped)
	if err != nil {
		return nil, model, "", false, err
	}
	raw["model"] = mappedJSON

	out, err := json.Marshal(raw)
	if err != nil {
		return nil, model, "", false, err
	}
	return out, model, mapped, true, nil
}

func isRewritablePath(p string) bool {
	p = strings.TrimSuffix(p, "/")
	base := path.Base(p)
	parent := path.Base(path.Dir(p))
	switch {
	case base == "completions" && parent == "chat":
		return true
	case base == "responses":
		return true
	default:
		return false
	}
}

type proxyHandler struct {
	upstream *url.URL
	proxy    *httputil.ReverseProxy
	mapper   *ModelMapper
	logger   *log.Logger
}

func newProxyHandler(upstream *url.URL, mapper *ModelMapper, logger *log.Logger) *proxyHandler {
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	originalDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		originalDirector(req)
		req.Host = upstream.Host
		req.URL.Host = upstream.Host
		req.URL.Scheme = upstream.Scheme
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		logger.Printf("upstream error %s %s: %v", r.Method, r.URL.Path, err)
		http.Error(w, "bad gateway: "+err.Error(), http.StatusBadGateway)
	}
	proxy.FlushInterval = 100 * time.Millisecond

	return &proxyHandler{
		upstream: upstream,
		proxy:    proxy,
		mapper:   mapper,
		logger:   logger,
	}
}

func (h *proxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	if r.Method == http.MethodPost && isRewritablePath(r.URL.Path) {
		body, err := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if err != nil {
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}

		newBody, original, rewritten, changed, err := rewriteModelBody(body, h.mapper)
		if err != nil {
			http.Error(w, "failed to rewrite model: "+err.Error(), http.StatusBadRequest)
			return
		}

		if changed {
			h.logger.Printf("%s %s model %q -> %q", r.Method, r.URL.Path, original, rewritten)
		} else if original != "" {
			h.logger.Printf("%s %s model %q (unchanged)", r.Method, r.URL.Path, original)
		} else {
			h.logger.Printf("%s %s (no model field)", r.Method, r.URL.Path)
		}

		r.Body = io.NopCloser(bytes.NewReader(newBody))
		r.ContentLength = int64(len(newBody))
		r.Header.Set("Content-Length", fmt.Sprintf("%d", len(newBody)))
		r.Header.Del("Transfer-Encoding")
	} else {
		h.logger.Printf("%s %s (pass-through)", r.Method, r.URL.Path)
	}

	rw := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	h.proxy.ServeHTTP(rw, r)
	if rw.status < 400 {
		h.logger.Printf("<- %s %s %d %s", r.Method, r.URL.Path, rw.status, time.Since(start).Round(time.Millisecond))
	} else {
		h.logger.Printf("<- %s %s %d %s %s", r.Method, r.URL.Path, rw.status, time.Since(start).Round(time.Millisecond), rw.body.String())
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {

	// 保存 response body
	s.body.Write(b)
	// 继续返回给客户端
	return s.ResponseWriter.Write(b)

}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func main() {
	port := flag.Int("port", envInt("PORT", 8080), "listen port")
	upstream := flag.String("upstream", envOr("UPSTREAM", "https://api.openai.com"), "upstream OpenAI-compatible base URL")
	showHelp := flag.Bool("h", false, "show help")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, `model-rewriter — map model names for OpenAI Chat Completions and Responses APIs

Usage:
  model-rewriter --port=1234 --upstream=https://api.openai.com \
    "codex-auto-review:grok-4.5" "gpt-5.6-sol:grok-4.5" "input-model:output-model" ...

Examples:
  model-rewriter --port=8080 "codex-auto-review:grok-4.5" "gpt-5.6-sol:grok-4.5"
  model-rewriter --port=1234 --upstream=http://127.0.0.1:4000 "default:grok-4.5"

Mapping rules:
  - Exact match: request model "A" with mapping "A:B" is rewritten to "B"
  - Unmapped models are passed through unchanged
  - Optional "default:B" applies to any model not listed in exact mappings

Flags:
`)
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, `
Environment:
  PORT       same as --port (default 8080)
  UPSTREAM   same as --upstream (default https://api.openai.com)

Rewritten paths (POST only):
  .../chat/completions
  .../responses

All other requests are reverse-proxied without body modification.
Authorization and other headers are forwarded to the upstream.
`)
	}
	flag.Parse()

	if *showHelp {
		flag.Usage()
		os.Exit(0)
	}
	if *port <= 0 || *port > 65535 {
		log.Fatalf("invalid --port %d", *port)
	}

	mapper, err := parseMappings(flag.Args())
	if err != nil {
		log.Fatalf("mappings: %v", err)
	}

	u, err := url.Parse(*upstream)
	if err != nil || u.Scheme == "" || u.Host == "" {
		log.Fatalf("invalid --upstream %q", *upstream)
	}

	addr := ":" + strconv.Itoa(*port)
	logger := log.New(os.Stdout, "", log.LstdFlags|log.Lmsgprefix)
	handler := newProxyHandler(u, mapper, logger)

	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: streaming responses may be long-lived
		IdleTimeout: 120 * time.Second,
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen %s: %v", addr, err)
	}

	logger.Printf("model-rewriter listening on %s", ln.Addr())
	logger.Printf("upstream: %s", u.String())
	logger.Printf("mappings:\n%s", mapper.String())

	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("serve: %v", err)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def
	}
	return n
}
