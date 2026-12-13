package route

import (
	"net/http"
	"slices"
	"testing"

	"github.com/risadams/janus/internal/config"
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
