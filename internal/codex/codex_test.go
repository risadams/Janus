package codex

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/risadams/janus/internal/capture"
	"github.com/risadams/janus/internal/ledger"
	"github.com/risadams/janus/internal/proxy"
)

// The Codex CLI's fidelity suite (#388): with every feature off, Janus
// must be indistinguishable from a direct connection to OpenAI or ChatGPT,
// to both ends. Each case is sent twice to the same fake upstream, once
// directly at the upstream's own path and once through Janus at the path
// the CLI is pointed at. The upstream must see the same request, and the
// client get the same response, both times.

type seen struct {
	Method, URI, Host string
	Header            http.Header
	Body              []byte
}

type got struct {
	Status        int
	Header        http.Header
	Body          []byte
	ContentLength int64
}

type fidelityCase struct {
	name    string
	method  string
	janus   string // the path and query the CLI sends Janus
	direct  string // the same request's path and query at the upstream
	header  http.Header
	body    []byte
	respond http.HandlerFunc
}

func h(pairs ...string) http.Header {
	header := http.Header{}
	for i := 0; i < len(pairs); i += 2 {
		header.Add(pairs[i], pairs[i+1])
	}
	return header
}

func reply(status int, header http.Header, body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for k, vs := range header {
			w.Header()[k] = vs
		}
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}
}

// stream writes an event stream one event at a time, flushing after each,
// as OpenAI does.
func stream(events string, header http.Header) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for k, vs := range header {
			w.Header()[k] = vs
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range strings.SplitAfter(events, "\n\n") {
			_, _ = io.WriteString(w, e)
			w.(http.Flusher).Flush()
		}
	}
}

// turn is a Codex CLI turn in the shape it sends over HTTP, built by hand
// from docs/research/codex-cli.md.
const turn = `{"model":"gpt-6.1-sol","instructions":"You are Codex.","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Fix the test."}]}],` +
	`"tools":[{"type":"function","name":"shell","parameters":{"type":"object"}},{"type":"custom","name":"apply_patch"}],"tool_choice":"auto","parallel_tool_calls":false,` +
	`"reasoning":{"effort":"medium"},"store":false,"stream":true,"include":["reasoning.encrypted_content"],"prompt_cache_key":"019a-thread",` +
	`"client_metadata":{"installation_id":"5b0c1d2e-inst-0001","x-codex-turn-metadata":"{\"request_kind\":\"turn\",\"installation_id\":\"5b0c1d2e-inst-0001\"}"}}`

const events = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-6.1-sol\",\"status\":\"in_progress\"}}\n\n" +
	"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"role\":\"assistant\"}}\n\n" +
	"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"delta\":\"Done.\",\"obfuscation\":\"xy\"}\n\n" +
	"event: codex.rate_limits\ndata: {\"type\":\"codex.rate_limits\",\"primary\":{\"used_percent\":12}}\n\n" +
	"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":900,\"output_tokens\":5}}}\n\n"

// privateValues are the made-up credentials and identifiers in apiKey's
// and signedIn's headers and in turn, none of which may be kept.
var privateValues = []string{"sk-proj-secret", "eyJchatgpt.token.secret", "acct-secret", "org-secret", "proj_secret", "5b0c1d2e-inst-0001"}

// apiKey is the headers the Codex CLI sends with an API key.
func apiKey() http.Header {
	return h("Authorization", "Bearer sk-proj-secret", "Content-Type", "application/json", "Accept", "text/event-stream",
		"originator", "codex_cli_rs", "version", "0.163.0", "User-Agent", "codex_cli_rs/0.163.0 (Mac OS 26.1.0; arm64)",
		"session-id", "019a-session", "thread-id", "019a-thread", "x-client-request-id", "019a-thread", "x-codex-window-id", "w1",
		"x-codex-installation-id", "5b0c1d2e-inst-0001", "OpenAI-Organization", "org-secret", "OpenAI-Project", "proj_secret")
}

// signedIn is the headers it sends with a ChatGPT sign-in.
func signedIn() http.Header {
	header := apiKey()
	header.Set("Authorization", "Bearer eyJchatgpt.token.secret")
	header.Set("ChatGPT-Account-ID", "acct-secret")
	header.Set("x-codex-turn-state", "sticky-1")
	header.Del("OpenAI-Organization")
	header.Del("OpenAI-Project")
	return header
}

func fidelityCases() []fidelityCase {
	compressed := make([]byte, 4096)
	_, _ = rand.Read(compressed)
	zstd := signedIn()
	zstd.Set("Content-Encoding", "zstd")
	limits := h("x-codex-primary-used-percent", "12.5", "x-codex-primary-window-minutes", "300", "x-codex-primary-reset-at", "1765650000",
		"x-codex-turn-state", "sticky-2", "Openai-Processing-Ms", "812", "X-Request-Id", "req_1")
	json := h("Content-Type", "application/json")
	return []fidelityCase{
		{name: "a streamed turn with an API key", method: "POST", janus: "/openai/v1/responses", direct: "/v1/responses",
			header: apiKey(), body: []byte(turn), respond: stream(events, limits)},
		{name: "a streamed turn with a ChatGPT sign-in", method: "POST", janus: "/chatgpt/backend-api/codex/responses", direct: "/backend-api/codex/responses",
			header: signedIn(), body: []byte(turn), respond: stream(events, limits)},
		{name: "a zstd body, relayed unread", method: "POST", janus: "/chatgpt/backend-api/codex/responses", direct: "/backend-api/codex/responses",
			header: zstd, body: compressed, respond: stream(events, nil)},
		{name: "a review subagent's turn", method: "POST", janus: "/openai/v1/responses", direct: "/v1/responses",
			header: func() http.Header { x := apiKey(); x.Set("x-openai-subagent", "review"); return x }(), body: []byte(turn), respond: stream(events, nil)},
		{name: "the model list with a query", method: "GET", janus: "/chatgpt/backend-api/codex/models?client_version=0.163.0", direct: "/backend-api/codex/models?client_version=0.163.0",
			header: signedIn(), respond: reply(200, h("Content-Type", "application/json", "ETag", `"m1"`), []byte(`{"models":[{"slug":"gpt-6.1-sol"}]}`))},
		{name: "a memory summary", method: "POST", janus: "/openai/v1/memories/trace_summarize", direct: "/v1/memories/trace_summarize",
			header: apiKey(), body: []byte(`{"model":"gpt-6-luna","traces":[]}`), respond: reply(200, json, []byte(`{"summary":""}`))},
		{name: "rate limited", method: "POST", janus: "/openai/v1/responses", direct: "/v1/responses", header: apiKey(), body: []byte(turn),
			respond: reply(429, h("Content-Type", "application/json", "Retry-After", "3", "x-ratelimit-reset-requests", "6m0s"),
				[]byte(`{"error":{"message":"Rate limit reached","type":"requests","param":null,"code":"rate_limit_exceeded"}}`))},
		{name: "a refused key", method: "POST", janus: "/openai/v1/responses", direct: "/v1/responses", header: apiKey(), body: []byte(turn),
			respond: reply(401, json, []byte(`{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","param":null,"code":"invalid_api_key"}}`))},
		{name: "an escaped path and repeated query keys", method: "GET", janus: "/openai/v1/thing%20with%2Fescapes?a=1&a=2&b=%26", direct: "/v1/thing%20with%2Fescapes?a=1&a=2&b=%26",
			header: apiKey(), respond: reply(404, json, []byte(`{"error":{"message":"no"}}`))},
		{name: "the prefix alone", method: "GET", janus: "/openai/v1", direct: "/v1", header: apiKey(), respond: reply(200, nil, nil)},
	}
}

func perform(t *testing.T, target string, c fidelityCase, path string) got {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, c.method, target+path, bytes.NewReader(c.body))
	if err != nil {
		t.Fatal(err)
	}
	for k, vs := range c.header {
		req.Header[k] = append([]string(nil), vs...)
	}
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return got{resp.StatusCode, resp.Header, body, resp.ContentLength}
}

func headerDiff(a, b http.Header, ignore ...string) string {
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	for _, k := range ignore {
		delete(keys, k)
	}
	var diffs []string
	for k := range keys {
		if !reflect.DeepEqual(a[k], b[k]) {
			diffs = append(diffs, fmt.Sprintf("%s: direct %q, through janus %q", k, a[k], b[k]))
		}
	}
	sort.Strings(diffs)
	return strings.Join(diffs, "; ")
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestTheCodexCLIsTrafficPassesThroughUnchanged(t *testing.T) {
	for _, keep := range []bool{false, true} {
		for _, c := range fidelityCases() {
			name := c.name
			if keep {
				name += ", capture on"
			}
			t.Run(name, func(t *testing.T) {
				requests := make(chan seen, 1)
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					requests <- seen{r.Method, r.RequestURI, r.Host, r.Header.Clone(), body}
					c.respond(w, r)
				}))
				defer upstream.Close()
				janus := httptest.NewServer(Handler(Options{
					OpenAI: mustURL(t, upstream.URL+"/v1"), ChatGPT: mustURL(t, upstream.URL+"/backend-api/codex"),
					SignIn: true, KeepBodies: keep,
				}))
				defer janus.Close()

				directResp := perform(t, upstream.URL, c, c.direct)
				direct := <-requests
				viaResp := perform(t, janus.URL, c, c.janus)
				via := <-requests

				if via.Method != direct.Method || via.URI != direct.URI || via.Host != direct.Host {
					t.Errorf("request line: direct %s %s (Host %s), through janus %s %s (Host %s)",
						direct.Method, direct.URI, direct.Host, via.Method, via.URI, via.Host)
				}
				if !bytes.Equal(via.Body, direct.Body) {
					t.Errorf("request body differs: %d bytes direct, %d through janus", len(direct.Body), len(via.Body))
				}
				if d := headerDiff(direct.Header, via.Header); d != "" {
					t.Errorf("request headers differ: %s", d)
				}
				if viaResp.Status != directResp.Status || !bytes.Equal(viaResp.Body, directResp.Body) {
					t.Errorf("response: direct %d, %d bytes; through janus %d, %d bytes", directResp.Status, len(directResp.Body), viaResp.Status, len(viaResp.Body))
				}
				if d := headerDiff(directResp.Header, viaResp.Header, "Date"); d != "" {
					t.Errorf("response headers differ: %s", d)
				}
			})
		}
	}
}

// unreached is an upstream that fails the test if anything reaches it.
func unreached(t *testing.T) (*url.URL, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(srv.Close)
	return mustURL(t, srv.URL+"/v1"), &n
}

// openAIError reads an error in OpenAI's shape, failing the test if it is
// not one.
func openAIError(t *testing.T, body []byte) (typ, message string) {
	t.Helper()
	var e struct {
		Error *struct {
			Message string  `json:"message"`
			Type    string  `json:"type"`
			Param   *string `json:"param"`
			Code    *string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil || e.Error == nil {
		t.Fatalf("not an error in OpenAI's shape: %s", body)
	}
	if !strings.HasPrefix(e.Error.Message, "janus: ") {
		t.Errorf("message %q does not start janus:", e.Error.Message)
	}
	return e.Error.Type, e.Error.Message
}

func send(t *testing.T, handler http.Handler, method, path string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(turn))
	for k, vs := range header {
		req.Header[k] = vs
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

func TestAWebSocketUpgradeIsAnswered426SoTheCLIFallsBackToHTTP(t *testing.T) {
	to, reached := unreached(t)
	handler := Handler(Options{OpenAI: to, ChatGPT: to, SignIn: true})
	for _, path := range []string{"/openai/v1/responses", "/chatgpt/backend-api/codex/responses"} {
		header := signedIn()
		header.Set("Connection", "keep-alive, Upgrade")
		header.Set("Upgrade", "websocket")
		header.Set("OpenAI-Beta", "responses_websockets=2026-02-06")
		w := send(t, handler, http.MethodGet, path, header)
		if w.Code != http.StatusUpgradeRequired {
			t.Errorf("%s: status %d, want 426", path, w.Code)
		}
		openAIError(t, w.Body.Bytes())
	}
	if reached.Load() != 0 {
		t.Error("an upgrade reached the upstream")
	}
}

func TestAChatGPTSignInIsRefusedUnlessTheConfigAllowsIt(t *testing.T) {
	to, reached := unreached(t)
	w := send(t, Handler(Options{OpenAI: to, ChatGPT: to}), http.MethodPost, "/chatgpt/backend-api/codex/responses", signedIn())
	if w.Code != http.StatusForbidden {
		t.Errorf("status %d", w.Code)
	}
	if _, message := openAIError(t, w.Body.Bytes()); !strings.Contains(message, "--with-api-key") || !strings.Contains(message, `"chatgpt": true`) {
		t.Errorf("the refusal does not say what to do: %s", message)
	}
	if reached.Load() != 0 {
		t.Error("a ChatGPT sign-in's request reached ChatGPT")
	}
}

func TestNothingIsSentWhileTheGuardCannotCheckIt(t *testing.T) {
	to, reached := unreached(t)
	handler := Handler(Options{OpenAI: to, ChatGPT: to, SignIn: true, Refuse: "janus: the guard is on"})
	for _, path := range []string{"/openai/v1/responses", "/chatgpt/backend-api/codex/responses"} {
		if w := send(t, handler, http.MethodPost, path, apiKey()); w.Code != http.StatusForbidden {
			t.Errorf("%s: status %d", path, w.Code)
		}
	}
	if reached.Load() != 0 {
		t.Error("a request was sent while the guard could not check it")
	}
}

func TestAnUnreachableOpenAIIsExplainedInOpenAIsShape(t *testing.T) {
	handler := Handler(Options{OpenAI: mustURL(t, "http://127.0.0.1:1/v1"), ChatGPT: mustURL(t, "http://127.0.0.1:1")})
	w := send(t, handler, http.MethodPost, "/openai/v1/responses", apiKey())
	if w.Code != http.StatusBadGateway {
		t.Errorf("status %d", w.Code)
	}
	if typ, message := openAIError(t, w.Body.Bytes()); typ != "server_error" || !strings.Contains(message, "could not reach openai") {
		t.Errorf("type %q, message %q", typ, message)
	}
}

func TestCapturesAndTheLedgerKeepNoCredentialsOrIdentifiers(t *testing.T) {
	upstream := httptest.NewServer(stream(events, nil))
	defer upstream.Close()
	exchanges := make(chan proxy.Exchange, 2)
	handler := Handler(Options{
		OpenAI: mustURL(t, upstream.URL+"/v1"), ChatGPT: mustURL(t, upstream.URL+"/backend-api/codex"),
		SignIn: true, KeepBodies: true, Done: func(ex proxy.Exchange) { exchanges <- ex },
	})
	header := signedIn()
	header.Set("OpenAI-Organization", "org-secret")
	header.Set("OpenAI-Project", "proj_secret")
	for _, path := range []string{"/openai/v1/responses", "/chatgpt/backend-api/codex/responses"} {
		if w := send(t, handler, http.MethodPost, path, header); w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, w.Code)
		}
		ex := <-exchanges
		rec, err := json.Marshal(ledger.FromExchange(ex))
		if err != nil {
			t.Fatal(err)
		}
		kept := map[string]string{
			"the capture's request body": string(ex.RequestBody),
			"the capture's Markdown":     capture.Render(ex),
			"the ledger record":          string(rec),
		}
		for where, text := range kept {
			for _, private := range privateValues {
				if strings.Contains(text, private) {
					t.Errorf("%s: %s keeps %q", path, where, private)
				}
			}
		}
		if !strings.Contains(string(ex.RequestBody), `"installation_id":"[redacted]"`) {
			t.Errorf("%s: the capture's request body is %s", path, ex.RequestBody)
		}
	}
}

func TestOnlyTheCodexCLIsPathsAreTaken(t *testing.T) {
	for path, owned := range map[string]bool{
		"/openai/v1": true, "/openai/v1/responses": true, "/chatgpt/backend-api/codex/models": true,
		"/openai/v10": false, "/openai": false, "/v1/messages": false, "/chatgpt/backend-api/codexx": false, "/": false,
	} {
		if Owns(path) != owned {
			t.Errorf("Owns(%q) = %v", path, !owned)
		}
	}
	claude := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	codex := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	router := Route(claude, codex)
	if w := send(t, router, http.MethodPost, "/v1/messages", nil); w.Code != http.StatusNoContent {
		t.Errorf("Claude Code's request went to the Codex handler")
	}
	if w := send(t, router, http.MethodPost, "/openai/v1/responses", nil); w.Code != http.StatusAccepted {
		t.Errorf("the Codex CLI's request did not go to the Codex handler")
	}
}

func TestTheInstallationIDIsTakenFromAShortOrMissingEntryToo(t *testing.T) {
	short := []byte(`{"client_metadata":{"installation_id":"ab"},"input":"ab"}`)
	if got := string(withoutInstallationID(short)); got != `{"client_metadata":{"installation_id":"[redacted]"},"input":"[redacted]"}` {
		// The input "ab" is a whole JSON string equal to the id, so it goes
		// too: a short id is only replaced as a whole value.
		t.Errorf("short id: %s", got)
	}
	for _, body := range []string{`{"input":"x"}`, `not json`, ``} {
		if got := string(withoutInstallationID([]byte(body))); got != body {
			t.Errorf("%q became %q", body, got)
		}
	}
}

func TestTheLedgerNamesTheCodexCLIAndWhatItAsked(t *testing.T) {
	upstream := httptest.NewServer(stream(events, nil))
	defer upstream.Close()
	exchanges := make(chan proxy.Exchange, 1)
	// Captures are off: the ledger must still see each request's body.
	handler := Handler(Options{
		OpenAI: mustURL(t, upstream.URL+"/v1"), ChatGPT: mustURL(t, upstream.URL+"/backend-api/codex"),
		SignIn: true, Done: func(ex proxy.Exchange) { exchanges <- ex },
	})
	review := apiKey()
	review.Set("x-openai-subagent", "review")
	zstd := signedIn()
	zstd.Set("Content-Encoding", "zstd")
	for _, c := range []struct {
		name, path string
		header     http.Header
		want       string
	}{
		{"a turn", "/openai/v1/responses", apiKey(), "main"},
		{"a review", "/openai/v1/responses", review, "review"},
		{"a compressed turn", "/chatgpt/backend-api/codex/responses", zstd, "unknown"},
	} {
		if w := send(t, handler, http.MethodPost, c.path, c.header); w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", c.name, w.Code)
		}
		rec := ledger.FromExchange(<-exchanges)
		if rec.Client != "codex" || rec.Class != c.want || rec.CodexCLI != "0.163.0" {
			t.Errorf("%s: client %q, class %q, version %q; want codex, %s, 0.163.0", c.name, rec.Client, rec.Class, rec.CodexCLI, c.want)
		}
	}
}

func TestATurnsUsageAndLimitsReachTheLedger(t *testing.T) {
	usage := "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"reasoning\"}}\n\n" +
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":1,\"item\":{\"type\":\"function_call\",\"name\":\"shell\"}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"model\":\"gpt-6.1-sol\",\"status\":\"completed\"," +
		"\"output\":[{\"type\":\"reasoning\"},{\"type\":\"function_call\",\"name\":\"shell\"}]," +
		"\"usage\":{\"input_tokens\":9000,\"input_tokens_details\":{\"cached_tokens\":8000},\"output_tokens\":300,\"output_tokens_details\":{\"reasoning_tokens\":120}}}}\n\n"
	limits := h("x-ratelimit-limit-tokens", "1000000", "x-ratelimit-remaining-tokens", "750000", "x-ratelimit-reset-tokens", "6s",
		"x-codex-primary-used-percent", "40", "x-codex-primary-window-minutes", "300")
	upstream := httptest.NewServer(stream(usage, limits))
	defer upstream.Close()
	exchanges := make(chan proxy.Exchange, 1)
	handler := Handler(Options{
		OpenAI: mustURL(t, upstream.URL+"/v1"), ChatGPT: mustURL(t, upstream.URL+"/backend-api/codex"),
		SignIn: true, Done: func(ex proxy.Exchange) { exchanges <- ex },
	})
	for path, quota := range map[string]string{"/openai/v1/responses": "openai.gpt-6.1-sol.tokens", "/chatgpt/backend-api/codex/responses": "chatgpt.5h"} {
		if w := send(t, handler, http.MethodPost, path, apiKey()); w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, w.Code)
		}
		rec := ledger.FromExchange(<-exchanges)
		if u := rec.Usage; u == nil || u.Input != 1000 || *u.CacheRead != 8000 || u.Output != 300 || *u.Thinking != 120 {
			t.Errorf("%s: usage %+v", path, rec.Usage)
		}
		if r := rec.Response; r == nil || r.Model != "gpt-6.1-sol" || r.StopReason != "tool_use" || len(r.Tools) != 1 {
			t.Errorf("%s: response %+v", path, rec.Response)
		}
		if r := rec.Request; r == nil || r.Model != "gpt-6.1-sol" || r.Messages != 1 || r.Tools != 2 || !r.Stream {
			t.Errorf("%s: request %+v", path, rec.Request)
		}
		if rec.Quota == nil || len(rec.Quota.Windows) != 1 {
			t.Fatalf("%s: quota %+v", path, rec.Quota)
		}
		if _, ok := rec.Quota.Windows[quota]; !ok {
			t.Errorf("%s: quota %+v, want %s", path, rec.Quota.Windows, quota)
		}
		if usd, unpriced := ledger.DefaultPrices.Cost(rec.Response.Model, *rec.Usage); unpriced != "" || usd <= 0 {
			t.Errorf("%s: not priced (%s)", path, unpriced)
		}
	}
}
