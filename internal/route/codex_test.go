package route

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/risadams/janus/internal/backend"
	"github.com/risadams/janus/internal/config"
	"github.com/risadams/janus/internal/proxy"
	"github.com/risadams/janus/internal/responses"
)

// codexTurn is a Codex CLI request body of the given request_kind, in the
// shape docs/research/codex-cli.md describes, built by hand.
func codexTurn(t *testing.T, kind string) *responses.Request {
	t.Helper()
	meta := ""
	if kind != "" {
		meta = `,"client_metadata":{"x-codex-turn-metadata":"{\"request_kind\":\"` + kind + `\"}"}`
	}
	req, err := responses.ParseRequest([]byte(`{"model":"gpt-6.1-sol","input":"hi","stream":true` + meta + `}`))
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestTheCodexCLIsRequestsAreClassified(t *testing.T) {
	subagent := func(label string) http.Header { return http.Header{"X-Openai-Subagent": {label}} }
	cases := []struct {
		name         string
		method, rest string
		header       http.Header
		kind         string // the body's request_kind; "-" for a body Janus cannot read
		want         Class
	}{
		{"a turn of the main thread", "POST", "/responses", nil, "turn", Main},
		{"a prewarm", "POST", "/responses", nil, "prewarm", Prewarm},
		{"a compaction the body names", "POST", "/responses", nil, "compaction", Compaction},
		{"a compaction the header names", "POST", "/responses", subagent("compact"), "turn", Compaction},
		{"the /review command", "POST", "/responses", subagent("review"), "turn", Review},
		{"the approval reviewer", "POST", "/responses", subagent("guardian"), "turn", Safety},
		{"a spawned agent", "POST", "/responses", subagent("collab_spawn"), "turn", Subagent},
		{"a label the CLI adds later", "POST", "/responses", subagent("worker"), "turn", Subagent},
		{"memory consolidation by header", "POST", "/responses", subagent("memory_consolidation"), "turn", Memory},
		{"memory consolidation by body", "POST", "/responses", nil, "memory", Memory},
		{"a memory summary", "POST", "/memories/trace_summarize", nil, "", Memory},
		{"the model list", "GET", "/models", nil, "", Models},
		{"a turn whose body is compressed", "POST", "/responses", nil, "-", Unknown},
		{"a review whose body is compressed", "POST", "/responses", subagent("review"), "-", Review},
		{"a turn with no turn metadata", "POST", "/responses", nil, "", Unknown},
		{"a request_kind not yet known", "POST", "/responses", nil, "summon", Unknown},
		{"a path not yet known", "POST", "/conversations", nil, "", Unknown},
		{"the right path with the wrong method", "GET", "/responses", nil, "", Unknown},
	}
	for _, c := range cases {
		var req *responses.Request
		if c.kind != "-" {
			req = codexTurn(t, c.kind)
		}
		if got := ClassifyCodex(c.method, c.rest, c.header, req); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestTheCodexCLIIsKnownByItsPaths(t *testing.T) {
	for path, want := range map[string]struct {
		rest   string
		client string
	}{
		"/openai/v1":                            {"", ClientCodex},
		"/openai/v1/responses":                  {"/responses", ClientCodex},
		"/chatgpt/backend-api/codex/models":     {"/models", ClientCodex},
		"/openai/v10/responses":                 {"", ClientClaudeCode},
		"/chatgpt/backend-api/codexx/responses": {"", ClientClaudeCode},
		"/v1/messages":                          {"", ClientClaudeCode},
	} {
		rest, _ := CodexPath(path)
		if rest != want.rest || ClientOf(path) != want.client {
			t.Errorf("%s: rest %q, client %s; want %q, %s", path, rest, ClientOf(path), want.rest, want.client)
		}
	}
}

func TestTheCodexCLIsVersionIsReadFromItsHeaders(t *testing.T) {
	for _, c := range []struct {
		originator, version, want string
	}{
		{"codex_cli_rs", "0.163.0", "0.163.0"},
		{"codex_vscode", "0.164.1", "0.164.1"},
		{"codex_cli_rs", "0.163.0; rm -rf", ""},
		{"", "0.163.0", ""},
		{"someone_else", "1.0.0", ""},
	} {
		h := http.Header{}
		if c.originator != "" {
			h.Set("originator", c.originator)
		}
		h.Set("version", c.version)
		if got := CodexVersion(h); got != c.want {
			t.Errorf("originator %q, version %q: %q, want %q", c.originator, c.version, got, c.want)
		}
	}
	if !atLeast(TestedCodex.Newest, TestedCodex.Oldest) {
		t.Errorf("TestedCodex %+v is not oldest then newest", TestedCodex)
	}
}

func TestARuleIsForOneClient(t *testing.T) {
	claude := Facts{Class: Main}
	codex := Facts{Client: ClientCodex, Class: Main}
	for _, c := range []struct {
		rule        Rule
		claude, cdx bool
	}{
		{Rule{}, true, false},
		{Rule{Class: Main}, true, false},
		{Rule{Client: ClientClaudeCode, Class: Main}, true, false},
		{Rule{Client: ClientCodex}, false, true},
		{Rule{Client: ClientCodex, Class: Main}, false, true},
		{Rule{Client: ClientCodex, Class: Review}, false, false},
	} {
		if got := c.rule.mismatch(claude, false) == ""; got != c.claude {
			t.Errorf("%+v matches Claude Code's main turn: %v", c.rule, got)
		}
		if got := c.rule.mismatch(codex, false) == ""; got != c.cdx {
			t.Errorf("%+v matches the Codex CLI's main turn: %v", c.rule, got)
		}
	}
}

func TestTheConfigAndTheRouterAgreeOnTheCodexCLIsClasses(t *testing.T) {
	// config cannot import route, so it keeps its own list; this keeps the
	// two the same.
	var names []string
	for _, c := range CodexClasses {
		names = append(names, string(c))
	}
	if !slices.Equal(names, config.CodexClasses) {
		t.Errorf("route has %v, config has %v", names, config.CodexClasses)
	}
	if ClientClaudeCode != config.ClientClaudeCode || ClientCodex != config.ClientCodex {
		t.Error("route and config name the clients differently")
	}
}

func TestTheCodexCLIsLimitsAreKeptApartFromClaudeCodes(t *testing.T) {
	r := &Router{}
	refused := http.Header{"Retry-After": {"3600"}}
	if !r.leaveCodex(codexKey("openai"), http.StatusTooManyRequests, refused) {
		t.Fatal("an hour's limit was not left at once")
	}
	if r.resets.out(codexKey("openai")) == "" {
		t.Error("the Codex CLI's OpenAI limit was not kept")
	}
	for _, other := range []string{RouteUpstream, openaiKey("gpt-6.1-sol"), RouteOpenAI, codexKey("chatgpt")} {
		if why := r.resets.out(other); why != "" {
			t.Errorf("%s is out too: %s", other, why)
		}
	}
	// Claude Code's OpenAI answering says nothing about the CLI's account,
	// and the CLI's answering ends only its own limit.
	r.Report(proxy.Exchange{Method: "POST", Path: "/v1/messages", Backend: RouteOpenAI, BackendModel: "gpt-6.1-sol", Status: 200})
	if r.resets.out(codexKey("openai")) == "" {
		t.Error("Claude Code's answer from OpenAI ended the Codex CLI's limit")
	}
	r.resets.limit(openaiKey("gpt-6.1-sol"), time.Now().Add(time.Hour), "Claude Code's")
	r.Report(proxy.Exchange{Method: "POST", Path: CodexOpenAIPath + "/responses", Backend: "openai", Status: 200})
	if why := r.resets.out(codexKey("openai")); why != "" {
		t.Errorf("the CLI's answer did not end its limit: %s", why)
	}
	if r.resets.out(openaiKey("gpt-6.1-sol")) == "" {
		t.Error("the CLI's answer ended Claude Code's limit")
	}
}

func TestAChatGPTPlansResetIsReadFromItsHeaders(t *testing.T) {
	now := time.Unix(1765650000, 0)
	h := http.Header{}
	h.Set("x-codex-primary-used-percent", "40")
	h.Set("x-codex-primary-reset-at", strconv.FormatInt(now.Add(time.Hour).Unix(), 10))
	h.Set("x-codex-secondary-used-percent", "100")
	h.Set("x-codex-secondary-reset-at", strconv.FormatInt(now.Add(30*time.Hour).Unix(), 10))
	if got := codexWait(h, now); got != 30*time.Hour {
		t.Errorf("wait %s, want the used-up weekly limit's 30h", got)
	}
	h.Set("x-codex-secondary-used-percent", "99")
	if got := codexWait(h, now); got != 0 {
		t.Errorf("wait %s with no limit used up", got)
	}
}

func TestACodexRuleStandsInOnlyForTheClassesItNames(t *testing.T) {
	qwen := LocalModel{ID: "qwen/qwen3.8-27b"}
	r := &Router{Rules: []Rule{
		{Client: ClientClaudeCode, Route: RouteUpstream, Fallback: []Provider{{Name: "upstream"}, {Name: "qwen", Local: &qwen}}},
		{Name: "reviews", Client: ClientCodex, Class: Review, Route: RouteUpstream, Fallback: []Provider{{Name: "upstream"}, {Name: "qwen", Local: &qwen}}},
	}}
	if !r.StandsInForCodex() {
		t.Error("StandsInForCodex = false")
	}
	up := backend.NewUpstream(&url.URL{Scheme: "https", Host: "api.openai.com"}, nil)
	adapt := func(LocalModel) (proxy.Plan, error) { return proxy.Plan{}, nil }
	for class, wantFallback := range map[Class]bool{Review: true, Main: false} {
		plan := r.PlanCodex(context.Background(), CodexTurn{Class: class, Upstream: up, Local: adapt})
		if (plan.Fallback != nil) != wantFallback || plan.Backend != backend.Backend(up) {
			t.Errorf("%s: fallback %v, backend %s, reason %q", class, plan.Fallback != nil, plan.Backend.Name(), plan.Reason)
		}
	}
	if (&Router{Rules: r.Rules[:1]}).StandsInForCodex() {
		t.Error("a rule for Claude Code stands in for the Codex CLI")
	}
}
