// Package capture implements the recording reverse proxy. It forwards LLM API
// traffic (including SSE streams) while teeing both directions into the store
// with token usage, cost, latency and TTFT attached.
package capture

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zkrebbekx/wireprompt/internal/config"
	"github.com/zkrebbekx/wireprompt/internal/pricing"
	"github.com/zkrebbekx/wireprompt/internal/provider"
	"github.com/zkrebbekx/wireprompt/internal/store"
)

// maxStoredBody caps how much of each body is persisted. Larger bodies are
// still proxied in full; only the stored copy is truncated.
const maxStoredBody = 16 << 20 // 16 MiB

// rewriteLimit caps how large a request body may be to qualify for in-memory
// rewriting (usage injection). Larger bodies are streamed untouched.
const rewriteLimit = 8 << 20

// The errors Replay returns.
var (
	ErrNoStoredBody      = errors.New("no stored body (no-bodies mode?)")
	ErrNoRoute           = errors.New("no route for provider")
	ErrReplayUnsupported = errors.New("replay unsupported for provider")
	ErrNoKey             = errors.New("no API key")
	ErrNotCaptured       = errors.New("record not captured")
)

// Options holds the optional hooks of a Proxy.
type Options struct {
	// Notify fires after each captured request with the stored record,
	// bodies omitted. The live feed uses it.
	Notify func(store.Record)
	// OnStoreError receives a failure to store a captured request. The
	// request itself still reaches the client.
	OnStoreError func(error)
	// LookupKey returns the API key in the named environment variable, for
	// Replay. Keys are never stored. With no LookupKey, Replay has no keys.
	LookupKey func(env string) string
}

// Route maps a path prefix (e.g. "anthropic") to an upstream base URL and the
// wire format used to parse its traffic.
type Route struct {
	Name     string
	Upstream *url.URL
	Format   provider.Format
}

// Proxy records traffic for a set of provider routes.
type Proxy struct {
	routes    map[string]Route
	store     *store.Store
	pricing   *pricing.Table
	cfg       *config.Config
	opts      Options
	transport http.RoundTripper
}

// New builds a proxy.
func New(st *store.Store, table *pricing.Table, cfg *config.Config, routes []Route, opts Options) *Proxy {
	m := make(map[string]Route, len(routes))
	for _, r := range routes {
		m[r.Name] = r
	}
	return &Proxy{routes: m, store: st, pricing: table, cfg: cfg, opts: opts, transport: newTransport()}
}

// newTransport returns a transport for agent tools, which fire many parallel
// requests at the same host: the default transport's 2 idle conns per host
// churns connections.
func newTransport() *http.Transport {
	var t *http.Transport
	if d, ok := http.DefaultTransport.(*http.Transport); ok {
		t = d.Clone()
	} else {
		t = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	t.MaxIdleConnsPerHost = 32
	t.IdleConnTimeout = 120 * time.Second
	return t
}

// DefaultRoutes returns the built-in Anthropic, OpenAI and Gemini routes plus
// any extra openai-compatible upstreams (name → base URL).
func DefaultRoutes(extra map[string]string) ([]Route, error) {
	anthropic, _ := url.Parse("https://api.anthropic.com")
	openai, _ := url.Parse("https://api.openai.com")
	gemini, _ := url.Parse("https://generativelanguage.googleapis.com")
	routes := []Route{
		{Name: "anthropic", Upstream: anthropic, Format: provider.FormatAnthropic},
		{Name: "openai", Upstream: openai, Format: provider.FormatOpenAI},
		{Name: "gemini", Upstream: gemini, Format: provider.FormatGemini},
	}
	for name, base := range extra {
		u, err := url.Parse(base)
		if err != nil {
			return nil, fmt.Errorf("upstream %s: %w", name, err)
		}
		routes = append(routes, Route{Name: name, Upstream: u, Format: provider.FormatOpenAI})
	}
	return routes, nil
}

// ServeHTTP handles /{provider}/... and /s/{session}/{provider}/... paths.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	pp, ok := splitPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	route, ok := p.routes[pp.route]
	if !ok {
		http.NotFound(w, r)
		return
	}
	p.forward(w, r, pp.session, route, pp.rest)
}

// proxyPath is a parsed proxy path.
type proxyPath struct {
	session, route, rest string
}

// splitPath parses "/s/{session}/{provider}/rest" and "/{provider}/rest".
func splitPath(path string) (proxyPath, bool) {
	trimmed := strings.TrimPrefix(path, "/")
	parts := strings.SplitN(trimmed, "/", 4)
	if len(parts) >= 3 && parts[0] == "s" {
		rest := "/"
		if len(parts) == 4 {
			rest += parts[3]
		}
		return proxyPath{session: parts[1], route: parts[2], rest: rest}, true
	}
	if len(parts) >= 2 {
		return proxyPath{session: "default", route: parts[0], rest: "/" + strings.Join(parts[1:], "/")}, true
	}
	return proxyPath{}, false
}

// hopHeaders returns the connection-scoped headers, which must not be
// forwarded (RFC 7230 §6.1).
func hopHeaders() []string {
	return []string{
		"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
		"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
	}
}

func stripHopHeaders(h http.Header) {
	for _, f := range h.Values("Connection") {
		for name := range strings.SplitSeq(f, ",") {
			h.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range hopHeaders() {
		h.Del(name)
	}
}

// cappedBuffer keeps the first max bytes written and discards the rest,
// never returning an error (so it is safe as a TeeReader sink).
type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.keep(p)
	return len(p), nil
}

// keep stores the part of p that fits under the cap.
func (c *cappedBuffer) keep(p []byte) {
	if room := c.max - c.buf.Len(); room > 0 {
		if len(p) > room {
			c.buf.Write(p[:room])
		} else {
			c.buf.Write(p)
		}
	}
}

// outbound is a request body ready to forward, with the capped copy to store.
type outbound struct {
	body   io.Reader
	length int64
	stored *cappedBuffer
}

// relayed is the result of relaying an upstream response to the client.
type relayed struct {
	stored *cappedBuffer
	ttft   time.Duration
	err    error
}

// relay streams body to the client while it keeps a capped copy. TTFT is
// measured at the first byte forwarded.
func relay(w http.ResponseWriter, body io.Reader, started time.Time) relayed {
	out := relayed{stored: &cappedBuffer{max: maxStoredBody}}
	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			if out.ttft == 0 {
				out.ttft = time.Since(started)
			}
			out.stored.keep(buf[:n])
			if _, werr := w.Write(buf[:n]); werr != nil {
				out.err = werr
				return out
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if rerr == io.EOF {
			return out
		}
		if rerr != nil {
			out.err = rerr
			return out
		}
	}
}

// recordSink lets internal callers (Replay) receive the exact record their
// request produced, without racing other traffic.
type recordSink struct{ rec *store.Record }

type ctxKeySink struct{}

// headerAllowlist returns the behavior-affecting request headers worth
// persisting for faithful replays and copy-as-curl. Credentials are never on
// this list.
func headerAllowlist() []string {
	return []string{"anthropic-version", "anthropic-beta", "openai-beta", "content-type"}
}

func keepHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for _, name := range headerAllowlist() {
		if v := h.Get(name); v != "" {
			out[name] = v
		}
	}
	return out
}

// replayAuth is how Replay authenticates to one provider format: the env var
// that holds the key, and the header that carries it.
type replayAuth struct{ env, header, prefix string }

// replayAuthFor returns the replayAuth of format.
func replayAuthFor(format provider.Format) (replayAuth, bool) {
	switch format {
	case provider.FormatAnthropic:
		return replayAuth{"ANTHROPIC_API_KEY", "x-api-key", ""}, true
	case provider.FormatOpenAI:
		return replayAuth{"OPENAI_API_KEY", "Authorization", "Bearer "}, true
	case provider.FormatGemini:
		return replayAuth{"GEMINI_API_KEY", "x-goog-api-key", ""}, true
	}
	return replayAuth{}, false
}

// Replay re-sends a stored request to its upstream using API keys from the
// environment (keys are never stored). A non-nil overrideBody replaces the
// stored request body — the edit-and-resend workbench. The replay is captured
// like any other request, under session "replay". Returns the new record.
func (p *Proxy) Replay(ctx context.Context, id int64, overrideBody []byte) (*store.Record, error) {
	orig, err := p.store.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load request %d: %w", id, err)
	}
	body := orig.RequestBody
	if len(overrideBody) > 0 {
		body = overrideBody
	}
	if len(body) == 0 {
		return nil, fmt.Errorf("request %d has %w", id, ErrNoStoredBody)
	}
	route, ok := p.routes[orig.Provider]
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrNoRoute, orig.Provider)
	}
	auth, ok := replayAuthFor(route.Format)
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrReplayUnsupported, orig.Provider)
	}
	var key string
	if p.opts.LookupKey != nil {
		key = p.opts.LookupKey(auth.env)
	}
	if key == "" {
		return nil, fmt.Errorf("%w: set %s to replay %s requests (keys are never stored)", ErrNoKey, auth.env, orig.Provider)
	}

	sink := &recordSink{}
	req, err := http.NewRequestWithContext(context.WithValue(ctx, ctxKeySink{}, sink), orig.Method,
		"http://localhost/s/replay/"+orig.Provider+orig.Path, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build replay request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Restore the captured behavior-affecting headers (anthropic-beta etc.)
	// so the replay reproduces the original request faithfully.
	for k, v := range orig.ReqHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set(auth.header, auth.prefix+key)
	if route.Format == provider.FormatAnthropic && req.Header.Get("Anthropic-Version") == "" {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	rw := &captureResponseWriter{header: http.Header{}}
	p.ServeHTTP(rw, req)

	if sink.rec == nil {
		return nil, fmt.Errorf("replay completed (status %d) but %w", rw.status, ErrNotCaptured)
	}
	sink.rec.RequestBody, sink.rec.ResponseBody = nil, nil
	return sink.rec, nil
}

// readRequest reads up to rewriteLimit of the request body. If the whole body
// fits, it can be rewritten (usage injection); if not, the remainder streams
// untouched, so large uploads are never truncated.
func (p *Proxy) readRequest(r *http.Request, format provider.Format) (outbound, error) {
	head, err := io.ReadAll(io.LimitReader(r.Body, rewriteLimit))
	if err != nil {
		return outbound{}, err
	}
	ob := outbound{stored: &cappedBuffer{max: maxStoredBody}}
	ob.stored.keep(head)
	if int64(len(head)) < rewriteLimit {
		body := head
		if format == provider.FormatOpenAI && p.cfg.InjectUsageEnabled() {
			body = provider.InjectStreamUsage(body)
			ob.stored.buf.Reset()
			ob.stored.keep(body)
		}
		ob.body, ob.length = bytes.NewReader(body), int64(len(body))
		return ob, nil
	}
	ob.body = io.MultiReader(bytes.NewReader(head), io.TeeReader(r.Body, ob.stored))
	ob.length = r.ContentLength // may be -1 (chunked); passed through as-is
	return ob, nil
}

// copyHeaders adds the end-to-end headers of src to dst.
func copyHeaders(dst, src http.Header) {
	h := src.Clone()
	stripHopHeaders(h)
	for k, vv := range h {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

// usageOf parses the usage of an exchange. The model falls back to the
// request body, then to a Gemini path.
func usageOf(route Route, rest, contentType string, reqBody, respBody []byte) provider.Usage {
	usage := provider.Parse(route.Format, respBody, contentType)
	if usage.Model == "" {
		usage.Model = provider.RequestModel(reqBody)
	}
	if usage.Model == "" && route.Format == provider.FormatGemini {
		usage.Model = provider.GeminiModelFromPath(rest)
	}
	return usage
}

// forward sends r upstream, relays the response and records the exchange.
// The server closes r.Body after the handler returns.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, session string, route Route, rest string) {
	started := time.Now()
	ob, err := p.readRequest(r, route.Format)
	if err != nil {
		http.Error(w, "read request: "+err.Error(), http.StatusBadGateway)
		return
	}
	storedReq := ob.stored

	target := *route.Upstream
	target.Path = strings.TrimSuffix(target.Path, "/") + rest
	// Query params are forwarded but never stored: Gemini carries the API
	// key in ?key=.
	target.RawQuery = r.URL.RawQuery

	out, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), ob.body)
	if err != nil {
		http.Error(w, "build upstream request: "+err.Error(), http.StatusBadGateway)
		return
	}
	out.Header = r.Header.Clone()
	stripHopHeaders(out.Header)
	out.Header.Del("Accept-Encoding") // keep stored bodies uncompressed
	out.ContentLength = ob.length
	out.Host = target.Host

	resp, err := p.transport.RoundTrip(out)
	if err != nil {
		http.Error(w, "upstream: "+err.Error(), http.StatusBadGateway)
		p.record(r.Context(), store.Record{
			StartedAt: started, DurationMS: time.Since(started).Milliseconds(),
			Session: session, Provider: route.Name, Method: r.Method, Path: rest,
			Status: http.StatusBadGateway, RequestBody: storedReq.buf.Bytes(),
			Model: provider.RequestModel(storedReq.buf.Bytes()), Error: err.Error(),
		})
		return
	}
	// The body is read to the end or abandoned; a Close error adds nothing.
	defer func() { _ = resp.Body.Close() }()

	copyHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)

	rl := relay(w, resp.Body, started)
	storedResp, ttft, copyErr := rl.stored, rl.ttft, rl.err

	contentType := resp.Header.Get("Content-Type")
	sse := provider.IsSSE(contentType)
	usage := usageOf(route, rest, contentType, storedReq.buf.Bytes(), storedResp.buf.Bytes())
	reqHeaders := keepHeaders(r.Header)
	cost, priced := p.price(usage)

	rec := store.Record{
		StartedAt:        started,
		DurationMS:       time.Since(started).Milliseconds(),
		TTFTMS:           ttft.Milliseconds(),
		Session:          session,
		Provider:         route.Name,
		Model:            usage.Model,
		Method:           r.Method,
		Path:             rest,
		Status:           resp.StatusCode,
		Streamed:         sse,
		InputTokens:      usage.InputTokens,
		OutputTokens:     usage.OutputTokens,
		CacheReadTokens:  usage.CacheReadTokens,
		CacheWriteTokens: usage.CacheWrite5m,
		CacheWrite1hDup:  usage.CacheWrite1h,
		ToolCalls:        int64(len(usage.ToolNames)),
		ToolNames:        usage.ToolNames,
		ReqHeaders:       reqHeaders,
		CostUSD:          cost,
		SavedUSD:         p.pricing.Saved(usage.Model, usage.CacheReadTokens),
		Priced:           priced,
		RequestBody:      storedReq.buf.Bytes(),
		ResponseBody:     storedResp.buf.Bytes(),
	}
	if copyErr != nil {
		rec.Error = copyErr.Error()
	}
	p.record(r.Context(), rec)
}

func (p *Proxy) record(ctx context.Context, r store.Record) {
	if p.cfg.NoBodies {
		r.RequestBody, r.ResponseBody = nil, nil
	} else {
		r.RequestBody = p.cfg.ApplyRedaction(r.RequestBody)
		r.ResponseBody = p.cfg.ApplyRedaction(r.ResponseBody)
	}
	// A client that went away still gets its request recorded.
	if err := p.store.Insert(context.WithoutCancel(ctx), &r); err != nil {
		if p.opts.OnStoreError != nil {
			p.opts.OnStoreError(err)
		}
		return
	}
	if sink, ok := ctx.Value(ctxKeySink{}).(*recordSink); ok {
		cp := r
		sink.rec = &cp
	}
	if p.opts.Notify != nil {
		r.RequestBody, r.ResponseBody = nil, nil
		p.opts.Notify(r)
	}
}

// captureResponseWriter is a minimal ResponseWriter for internal replays.
type captureResponseWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func (c *captureResponseWriter) Header() http.Header { return c.header }

func (c *captureResponseWriter) WriteHeader(s int) { c.status = s }

func (c *captureResponseWriter) Write(p []byte) (int, error) {
	if c.buf.Len() < 1<<20 {
		c.buf.Write(p)
	}
	return len(p), nil
}

// price returns the cost of usage, and whether a price was found for it.
func (p *Proxy) price(usage provider.Usage) (cost float64, priced bool) {
	if usage.ProviderCostUSD > 0 {
		return usage.ProviderCostUSD, true
	}
	cost, priced = p.pricing.Cost(usage.Model, usage.InputTokens, usage.OutputTokens,
		usage.CacheReadTokens, usage.CacheWrite5m, usage.CacheWrite1h)
	// A request with no tokens (error responses, health probes) has nothing
	// to price — don't flag it as an unpriced model.
	if usage.InputTokens+usage.OutputTokens+usage.CacheReadTokens+usage.CacheWrite5m+usage.CacheWrite1h == 0 {
		priced = true
	}
	return cost, priced
}
