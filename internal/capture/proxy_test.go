package capture

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/smartystreets/goconvey/convey"

	"github.com/zkrebbekx/wireprompt/internal/config"
	"github.com/zkrebbekx/wireprompt/internal/pricing"
	"github.com/zkrebbekx/wireprompt/internal/provider"
	"github.com/zkrebbekx/wireprompt/internal/store"
)

const upstreamJSON = `{"id":"msg_01","model":"claude-opus-4-8","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":100,"output_tokens":25,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}`

const upstreamSSE = "event: message_start\n" +
	`data: {"type":"message_start","message":{"model":"claude-haiku-4-5","usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"Hello"}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","usage":{"output_tokens":9}}` + "\n\n"

// notifyLog collects feed notifications safely across goroutines: the proxy
// notifies from its handler goroutine while tests wait in the main one.
type notifyLog struct {
	mu    sync.Mutex
	recs  []store.Record
	added chan struct{}
}

func newNotifyLog() *notifyLog { return &notifyLog{added: make(chan struct{}, 64)} }

func (n *notifyLog) add(r store.Record) {
	n.mu.Lock()
	n.recs = append(n.recs, r)
	n.mu.Unlock()
	n.added <- struct{}{}
}

// waitFor waits until want records were notified, or two seconds pass.
// The proxy stores a record before it notifies, so the store has it too.
func (n *notifyLog) waitFor(want int) bool {
	timeout := time.After(2 * time.Second)
	for len(n.snapshot()) < want {
		select {
		case <-n.added:
		case <-timeout:
			return false
		}
	}
	return true
}

func (n *notifyLog) snapshot() []store.Record {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]store.Record(nil), n.recs...)
}

func newTestProxy(ctx context.Context, t *testing.T, upstream *httptest.Server) (*Proxy, *store.Store, *notifyLog) {
	t.Helper()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err = st.Close(); err != nil {
			t.Error(err)
		}
	})
	table, err := pricing.Load()
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	notified := newNotifyLog()
	p := New(st, table, &config.Config{},
		[]Route{
			{Name: "anthropic", Upstream: u, Format: provider.FormatAnthropic},
			{Name: "openai", Upstream: u, Format: provider.FormatOpenAI},
		},
		Options{Notify: notified.add})
	return p, st, notified
}

// post sends body to target as JSON and returns the status and the body. Capture completes asynchronously relative to the client:
// with a Content-Length response the client can finish reading before the
// proxy has inserted the record, so tests wait on the notifyLog.
func post(ctx context.Context, t *testing.T, target, body string, header http.Header) (status int, got []byte, err error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	maps.Copy(req.Header, header)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			t.Error(cerr)
		}
	}()
	got, err = io.ReadAll(resp.Body)
	return resp.StatusCode, got, err
}

func TestProxyJSONCapture(t *testing.T) {
	ctx := t.Context()

	Convey("Given an upstream returning a JSON message response", t, func() {
		var gotPath, gotAuth string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("X-Api-Key")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, upstreamJSON)
		}))
		defer upstream.Close()
		p, st, notified := newTestProxy(ctx, t, upstream)
		front := httptest.NewServer(p)
		defer front.Close()

		Convey("When a client posts through the session-scoped proxy path", func() {
			status, body, err := post(ctx, t, front.URL+"/s/mysession/anthropic/v1/messages",
				`{"model":"claude-opus-4-8","messages":[]}`, http.Header{"X-Api-Key": {"sk-test"}})
			So(err, ShouldBeNil)

			Convey("Then the response passes through unmodified", func() {
				So(status, ShouldEqual, 200)
				So(string(body), ShouldEqual, upstreamJSON)
			})

			Convey("Then the upstream saw the stripped path and auth header", func() {
				So(gotPath, ShouldEqual, "/v1/messages")
				So(gotAuth, ShouldEqual, "sk-test")
			})

			Convey("Then a record lands in the store with usage and cost", func() {
				So(notified.waitFor(1), ShouldBeTrue)
				recs, err := st.List(ctx, store.ListOptions{})
				So(err, ShouldBeNil)
				So(len(recs), ShouldEqual, 1)
				r := recs[0]
				So(r.Session, ShouldEqual, "mysession")
				So(r.Provider, ShouldEqual, "anthropic")
				So(r.Model, ShouldEqual, "claude-opus-4-8")
				So(r.InputTokens, ShouldEqual, 100)
				So(r.OutputTokens, ShouldEqual, 25)
				// 100 in @ $5/M + 25 out @ $25/M
				So(r.CostUSD, ShouldAlmostEqual, 100.0/1e6*5+25.0/1e6*25, 1e-12)
				So(r.TTFTMS, ShouldBeGreaterThanOrEqualTo, 0)
			})

			Convey("Then the live feed was notified without bodies", func() {
				So(notified.waitFor(1), ShouldBeTrue)
				So(notified.snapshot()[0].RequestBody, ShouldBeNil)
			})
		})
	})
}

func TestProxySSECapture(t *testing.T) {
	ctx := t.Context()

	Convey("Given an upstream that streams SSE", t, func() {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Error("the test server cannot flush")
				return
			}
			// One flush per event, so the proxy relays them as a stream.
			for _, chunk := range strings.SplitAfter(upstreamSSE, "\n\n") {
				if _, err := io.WriteString(w, chunk); err != nil {
					return
				}
				flusher.Flush()
			}
		}))
		defer upstream.Close()
		p, st, _ := newTestProxy(ctx, t, upstream)
		front := httptest.NewServer(p)
		defer front.Close()

		Convey("When a client posts through the default-session path", func() {
			_, body, err := post(ctx, t, front.URL+"/anthropic/v1/messages",
				`{"model":"claude-haiku-4-5","stream":true,"messages":[]}`, nil)
			So(err, ShouldBeNil)

			Convey("Then the full stream reaches the client", func() {
				So(string(body), ShouldEqual, upstreamSSE)
			})

			Convey("Then the record marks the request streamed with reassembled usage", func() {
				recs, err := st.List(ctx, store.ListOptions{})
				So(err, ShouldBeNil)
				So(len(recs), ShouldEqual, 1)
				r := recs[0]
				So(r.Session, ShouldEqual, "default")
				So(r.Streamed, ShouldBeTrue)
				So(r.Model, ShouldEqual, "claude-haiku-4-5")
				So(r.InputTokens, ShouldEqual, 10)
				So(r.OutputTokens, ShouldEqual, 9)
			})
		})
	})
}

func TestUsageInjection(t *testing.T) {
	ctx := t.Context()

	Convey("Given an OpenAI-format upstream", t, func() {
		var upstreamSaw []byte
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamSaw, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"gpt-4o","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1}}`)
		}))
		defer upstream.Close()
		p, _, _ := newTestProxy(ctx, t, upstream)
		front := httptest.NewServer(p)
		defer front.Close()

		Convey("When a streaming request without stream_options passes through", func() {
			_, _, err := post(ctx, t, front.URL+"/openai/v1/chat/completions",
				`{"model":"gpt-4o","stream":true,"messages":[]}`, nil)
			So(err, ShouldBeNil)

			Convey("Then the proxy injected include_usage upstream", func() {
				So(string(upstreamSaw), ShouldContainSubstring, `"include_usage":true`)
			})
		})
	})
}

func TestRedactionAndNoBodies(t *testing.T) {
	ctx := t.Context()

	Convey("Given a proxy configured with a redaction pattern", t, func() {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, upstreamJSON)
		}))
		defer upstream.Close()
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "test.db"))
		So(err, ShouldBeNil)
		defer func() { So(st.Close(), ShouldBeNil) }()
		table, err := pricing.Load()
		So(err, ShouldBeNil)
		cfg := &config.Config{}
		So(cfg.SetRedact([]string{`sk-[a-zA-Z0-9]+`}), ShouldBeNil)
		u, err := url.Parse(upstream.URL)
		So(err, ShouldBeNil)
		notified := newNotifyLog()
		p := New(st, table, cfg, []Route{{Name: "anthropic", Upstream: u, Format: provider.FormatAnthropic}},
			Options{Notify: notified.add})
		front := httptest.NewServer(p)
		defer front.Close()

		Convey("When a request containing a secret passes through", func() {
			_, _, err := post(ctx, t, front.URL+"/anthropic/v1/messages",
				`{"model":"claude-opus-4-8","messages":[{"role":"user","content":"my key is sk-abc123DEF"}]}`, nil)
			So(err, ShouldBeNil)

			Convey("Then the stored body is scrubbed", func() {
				So(notified.waitFor(1), ShouldBeTrue)
				recs, err := st.List(ctx, store.ListOptions{})
				So(err, ShouldBeNil)
				got, err := st.Get(ctx, recs[0].ID)
				So(err, ShouldBeNil)
				So(string(got.RequestBody), ShouldContainSubstring, "[REDACTED]")
				So(string(got.RequestBody), ShouldNotContainSubstring, "sk-abc123DEF")
			})
		})
	})
}

func TestSplitPath(t *testing.T) {
	Convey("Given proxy path variants", t, func() {
		Convey("When parsing a session-scoped path", func() {
			pp, ok := splitPath("/s/abc/anthropic/v1/messages")

			Convey("Then all segments are extracted", func() {
				So(ok, ShouldBeTrue)
				So(pp, ShouldResemble, proxyPath{session: "abc", route: "anthropic", rest: "/v1/messages"})
			})
		})

		Convey("When parsing a bare provider path", func() {
			pp, ok := splitPath("/openai/v1/chat/completions")

			Convey("Then the session defaults", func() {
				So(ok, ShouldBeTrue)
				So(pp, ShouldResemble, proxyPath{session: "default", route: "openai", rest: "/v1/chat/completions"})
			})
		})

		Convey("When parsing a too-short path", func() {
			_, ok := splitPath("/nothing")

			Convey("Then it does not match", func() {
				So(ok, ShouldBeFalse)
			})
		})
	})
}
