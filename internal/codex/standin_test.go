package codex

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/risadams/janus/internal/backend"
	"github.com/risadams/janus/internal/guard"
	"github.com/risadams/janus/internal/ledger"
	"github.com/risadams/janus/internal/proxy"
	"github.com/risadams/janus/internal/route"
)

// localCall is LM Studio's answer to a turn: a call of apply_patch, which
// it was sent as a function tool.
const localCall = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_l\",\"model\":\"qwen/qwen3.8-27b\",\"status\":\"in_progress\"}}\n\n" +
	"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"status\":\"in_progress\",\"call_id\":\"call_1\",\"name\":\"apply_patch\",\"arguments\":\"\"}}\n\n" +
	"event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":0,\"delta\":\"{\\\"input\\\":\\\"*** Begin Patch\"}\n\n" +
	"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"call_1\",\"name\":\"apply_patch\",\"arguments\":\"{\\\"input\\\":\\\"*** Begin Patch\\\\n*** End Patch\\\"}\"}}\n\n" +
	"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_l\",\"model\":\"qwen/qwen3.8-27b\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1200,\"output_tokens\":40}}}\n\n"

// atLocal is a request as the fake LM Studio saw it.
type atLocal struct {
	path   string
	header http.Header
	body   string
}

// fakeLMStudio is LM Studio with qwen/qwen3.8-27b loaded, answering every
// Responses request with localCall.
func fakeLMStudio(t *testing.T) (*backend.Local, chan atLocal) {
	t.Helper()
	got := make(chan atLocal, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v0/models" {
			_, _ = io.WriteString(w, `{"data":[{"id":"qwen/qwen3.8-27b","state":"loaded","loaded_context_length":61696,"max_context_length":262144}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		got <- atLocal{r.URL.Path, r.Header.Clone(), string(body)}
		stream(localCall, nil)(w, r)
	}))
	t.Cleanup(srv.Close)
	return backend.NewLocal(mustURL(t, srv.URL), nil), got
}

// standInRouter has one rule for the Codex CLI: its upstream, then qwen.
func standInRouter(local *backend.Local) *route.Router {
	qwen := route.LocalModel{ID: "qwen/qwen3.8-27b", Timeout: time.Minute}
	return &route.Router{Local: local, Rules: []route.Rule{{
		Name: "codex", Client: route.ClientCodex, Route: route.RouteUpstream,
		Fallback: []route.Provider{{Name: "upstream"}, {Name: "qwen", Local: &qwen}},
	}}}
}

func TestLMStudioStandsInWhenTheCLIsUpstreamIsLimitedUntilItResets(t *testing.T) {
	resets := time.Now().Add(2 * time.Hour).Unix()
	for _, c := range []struct {
		name, path string
		header     http.Header
		refusal    http.Header
		quota      string
	}{
		{"api key", "/openai/v1/responses", apiKey(), h("Retry-After", "3600", "x-ratelimit-limit-tokens", "1000000", "x-ratelimit-remaining-tokens", "0", "x-ratelimit-reset-tokens", "1h0m0s"), "openai.gpt-6.1-sol.tokens"},
		{"chatgpt", "/chatgpt/backend-api/codex/responses", signedIn(), h("x-codex-primary-used-percent", "100", "x-codex-primary-window-minutes", "300", "x-codex-primary-reset-at", strconv.FormatInt(resets, 10)), "chatgpt.5h"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var asked atomic.Int32
			refusal := c.refusal
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				reply(http.StatusTooManyRequests, refusal, []byte(`{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached"}}`))(w, r)
			}))
			defer upstream.Close()
			local, lmGot := fakeLMStudio(t)
			router := standInRouter(local)
			exchanges := make(chan proxy.Exchange, 2)
			handler := Handler(Options{
				OpenAI: mustURL(t, upstream.URL+"/v1"), ChatGPT: mustURL(t, upstream.URL+"/backend-api/codex"), SignIn: true, Router: router,
				Done: func(ex proxy.Exchange) { router.Report(ex); exchanges <- ex },
			})

			for turn := 1; turn <= 2; turn++ {
				w := send(t, handler, http.MethodPost, c.path, c.header)
				if w.Code != http.StatusOK {
					t.Fatalf("turn %d: status %d: %s", turn, w.Code, w.Body)
				}
				// The CLI gets the custom tool call it offered, not the
				// function call LM Studio was asked for.
				if got := w.Body.String(); !strings.Contains(got, `"type":"custom_tool_call"`) || !strings.Contains(got, `"input":"*** Begin Patch\n*** End Patch"`) || strings.Contains(got, `"type":"function_call"`) {
					t.Errorf("turn %d: the CLI got\n%s", turn, got)
				}
				sent := <-lmGot
				checkSentToLMStudio(t, sent)

				rec := ledger.FromExchange(<-exchanges)
				if rec.Backend != "local" || rec.Client != "codex" || rec.Response == nil || rec.Response.Model != "qwen/qwen3.8-27b" || rec.Response.StopReason != "tool_use" {
					t.Errorf("turn %d: record %+v %+v", turn, rec, rec.Response)
				}
				switch turn {
				case 1:
					// Tried, refused, stood in for; the refusal's limits kept.
					if rec.Attempt == nil || rec.Attempt.Backend == "local" || rec.Attempt.Verdict != ledger.VerdictFailed || !strings.HasSuffix(rec.Reason, "sent local") {
						t.Errorf("turn 1: attempt %+v, reason %q", rec.Attempt, rec.Reason)
					}
					if rec.Quota == nil || rec.Quota.Windows[c.quota].Status != "rejected" {
						t.Errorf("turn 1: quota %+v, want %s rejected", rec.Quota, c.quota)
					}
				case 2:
					// Until the reset, the upstream is passed over, not asked.
					if len(rec.Tried) != 1 || rec.Tried[0].Outcome != ledger.OutcomePassedOver || !strings.Contains(rec.Reason, "is out") {
						t.Errorf("turn 2: tried %+v, reason %q", rec.Tried, rec.Reason)
					}
				}
			}
			if n := asked.Load(); n != 1 {
				t.Errorf("the upstream was asked %d times, want once: after its refusal it waits for the reset", n)
			}
		})
	}
}

// checkSentToLMStudio checks what LM Studio was sent: a Responses request
// for its own model, apply_patch as a function tool, and nothing that
// names the CLI's account or carries its credentials.
func checkSentToLMStudio(t *testing.T, sent atLocal) {
	t.Helper()
	if sent.path != "/v1/responses" {
		t.Errorf("LM Studio was sent %s", sent.path)
	}
	for _, private := range privateValues {
		if strings.Contains(sent.body, private) || strings.Contains(strings.Join(flatten(sent.header), "\n"), private) {
			t.Errorf("LM Studio was sent %q", private)
		}
	}
	var body struct {
		Model string `json:"model"`
		Tools []struct {
			Type, Name string
		} `json:"tools"`
		ClientMetadata json.RawMessage `json:"client_metadata"`
	}
	if err := json.Unmarshal([]byte(sent.body), &body); err != nil {
		t.Fatalf("LM Studio was sent %s: %v", sent.body, err)
	}
	if body.Model != "qwen/qwen3.8-27b" || body.ClientMetadata != nil || len(body.Tools) != 2 || body.Tools[1].Type != "function" || body.Tools[1].Name != "apply_patch" {
		t.Errorf("LM Studio was sent %s", sent.body)
	}
}

func flatten(header http.Header) (out []string) {
	for k, vs := range header {
		out = append(out, k+": "+strings.Join(vs, ", "))
	}
	return out
}

func TestABriefFailureIsTheCLIsToRetryNotAStandIns(t *testing.T) {
	upstream := httptest.NewServer(reply(http.StatusInternalServerError, h("Content-Type", "application/json"), []byte(`{"error":{"type":"server_error","message":"try again"}}`)))
	defer upstream.Close()
	local, lmGot := fakeLMStudio(t)
	handler := Handler(Options{OpenAI: mustURL(t, upstream.URL+"/v1"), ChatGPT: mustURL(t, upstream.URL), Router: standInRouter(local)})
	if w := send(t, handler, http.MethodPost, "/openai/v1/responses", apiKey()); w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "try again") {
		t.Errorf("status %d: %s", w.Code, w.Body)
	}
	select {
	case got := <-lmGot:
		t.Errorf("LM Studio was asked: %s", got.body)
	default:
	}
}

func TestARequestIsAdaptedForLMStudio(t *testing.T) {
	body := `{"model":"gpt-6.1-sol","input":[` +
		`{"type":"custom_tool_call","id":"ctc_1","call_id":"c1","name":"apply_patch","input":"*** Begin Patch\n*** End Patch"},` +
		`{"type":"custom_tool_call_output","call_id":"c1","output":"Done <ok> & 1.50"},` +
		`{"type":"function_call","call_id":"c2","name":"shell","arguments":"{\"cmd\":[\"ls\"]}"}],` +
		`"tools":[{"type":"function","name":"shell","parameters":{"type":"object"}},{"type":"custom","name":"apply_patch","description":"Edit files.","format":{"type":"grammar","syntax":"lark","definition":"start: patch"}},{"type":"web_search"},{"type":"namespace","name":"mcp__docs"}],` +
		`"tool_choice":{"type":"custom","name":"apply_patch"},"temperature":0.20,"client_metadata":{"installation_id":"i"}}`
	sent, a, err := toLocal([]byte(body), "qwen/qwen3.8-27b")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"model":"qwen/qwen3.8-27b"`,
		`{"arguments":"{\"input\":\"*** Begin Patch\\n*** End Patch\"}","call_id":"c1","name":"apply_patch","type":"function_call"}`,
		`{"call_id":"c1","output":"Done <ok> & 1.50","type":"function_call_output"}`,
		`"arguments":"{\"cmd\":[\"ls\"]}"`,
		`"description":"Edit files.\n\nThe input must follow this lark grammar:\nstart: patch"`,
		`"tool_choice":{"name":"apply_patch","type":"function"}`,
		`"temperature":0.20`,
	} {
		if !strings.Contains(string(sent), want) {
			t.Errorf("sent lacks %s:\n%s", want, sent)
		}
	}
	if strings.Contains(string(sent), "client_metadata") || strings.Contains(string(sent), "web_search") || strings.Contains(string(sent), `"custom"`) {
		t.Errorf("sent %s", sent)
	}
	if !a.custom["apply_patch"] || strings.Join(a.dropped, ", ") != "web_search tool, namespace tool mcp__docs" {
		t.Errorf("adapted %+v", a)
	}
	if _, _, err := toLocal([]byte(`[1]`), "m"); err == nil {
		t.Error("a body that is not an object was adapted")
	}
}

func TestAWholeAnswerHasItsCustomCallsTurnedBack(t *testing.T) {
	whole := `{"id":"resp_l","output":[{"type":"function_call","call_id":"c1","name":"apply_patch","arguments":"not json"},{"type":"function_call","call_id":"c2","name":"shell","arguments":"{}"}]}`
	resp := &http.Response{StatusCode: http.StatusOK, Header: h("Content-Type", "application/json"), Body: io.NopCloser(strings.NewReader(whole))}
	if err := fromLocal(resp, map[string]bool{"apply_patch": true}); err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	if want := `{"call_id":"c1","input":"not json","name":"apply_patch","type":"custom_tool_call"}`; !strings.Contains(string(got), want) || !strings.Contains(string(got), `"name":"shell","type":"function_call"`) {
		t.Errorf("got %s", got)
	}
	if resp.ContentLength != int64(len(got)) {
		t.Errorf("Content-Length %d for %d bytes", resp.ContentLength, len(got))
	}
}

func TestWithTheGuardOnTheUpstreamGetsPlaceholdersAndLMStudioStandsIn(t *testing.T) {
	var upstreamGot []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamGot, _ = io.ReadAll(r.Body)
		reply(http.StatusTooManyRequests, h("Retry-After", "3600"), []byte(`{"error":{"type":"rate_limit_exceeded","message":"later"}}`))(w, r)
	}))
	defer upstream.Close()
	local, lmGot := fakeLMStudio(t)
	exchanges := make(chan proxy.Exchange, 1)
	handler := Handler(Options{
		OpenAI: mustURL(t, upstream.URL+"/v1"), ChatGPT: mustURL(t, upstream.URL), Router: standInRouter(local),
		Redactor: guard.NewRedactor(&guard.Detector{}), LocalOnly: codexPolicy(t), Done: func(ex proxy.Exchange) { exchanges <- ex },
	})
	w := post(t, handler, "/openai/v1/responses", seededTurn(), apiKey())
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"model":"qwen/qwen3.8-27b"`) {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if leaks := leaksIn(upstreamGot); len(leaks) > 0 {
		t.Errorf("the upstream was sent %d secrets", len(leaks))
	}
	if leaks := localOnlyIn(upstreamGot); len(leaks) > 0 {
		t.Errorf("the upstream was sent local-only content: %q", leaks)
	}
	// The local model is not guarded, as it is not for Claude Code: what
	// it is sent stays off the internet.
	sent := <-lmGot
	if len(leaksIn([]byte(sent.body))) == 0 {
		t.Error("LM Studio was sent placeholders, which it cannot answer about")
	}
	if got := localOnlyIn([]byte(sent.body)); len(got) != len(localOnlyContent) {
		t.Errorf("LM Studio was sent %d of %d pieces of local-only content, which it may have", len(got), len(localOnlyContent))
	}
	if ex := <-exchanges; ex.Backend != "local" || ex.Guard == nil || !ex.Guard.Scanned {
		t.Errorf("backend %s, guard %+v", ex.Backend, ex.Guard)
	}
}
