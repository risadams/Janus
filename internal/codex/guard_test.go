package codex

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/risadams/janus/internal/guard"
	"github.com/risadams/janus/internal/guard/guardtest"
	"github.com/risadams/janus/internal/ledger"
	"github.com/risadams/janus/internal/proxy"
)

// The Codex CLI's leak tests (#390): a turn seeded with every secret in the
// corpus, dealt over every part of a Responses request that carries the
// user's text, and local-only content in each way the CLI can carry it
// (#485), goes down both of the CLI's paths with the guard on, and none
// of the secrets, and nothing protected, may appear in any byte the fake
// OpenAI receives.

// localOnlyContent is what the policy protects in the seeded turn. None of
// it is shaped like a secret, so only the policy can keep it back.
var localOnlyContent = []string{
	"the merger closes on the ninth",   // read from a protected path
	"our bid will be four million",     // quoted by a search that never named the file
	"layoffs are planned for the west", // in a message carrying a marker
	"rotation happens on fridays",      // in a patch to a protected file
	"the badge photo is in the safe",   // read by a command the user ran with !
}

// codexPolicy is the policy the leak tests run under.
func codexPolicy(t *testing.T) *guard.Policy {
	t.Helper()
	p, err := guard.NewPolicy([]string{"secrets/**"}, []string{"COMPANY CONFIDENTIAL"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// localOnlyIn is which local-only content is in a body.
func localOnlyIn(body []byte) []string {
	var found []string
	for _, c := range localOnlyContent {
		if strings.Contains(string(body), c) {
			found = append(found, c)
		}
	}
	return found
}

// seededTurn is that turn, built by hand in the CLI's shape.
func seededTurn() string {
	all := guardtest.Secrets()
	part := func(n int) string {
		var texts []string
		for i, s := range all {
			if i%8 == n {
				texts = append(texts, s.Text)
			}
		}
		return strings.Join(texts, "\n")
	}
	args, _ := json.Marshal(map[string]any{"command": []string{"bash", "-lc", "deploy '" + part(3) + "'"}, "workdir": "/app"})
	body, _ := json.Marshal(map[string]any{
		"model": "gpt-6.1-sol", "stream": true, "store": false, "instructions": "You are Codex.\n" + part(0),
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": part(1)}}},
			map[string]any{"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": part(2)}}, "encrypted_content": "gAAAABopaque-reasoning"},
			map[string]any{"type": "function_call", "call_id": "call_1", "name": "shell", "arguments": string(args)},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": part(4)},
			map[string]any{"type": "custom_tool_call", "call_id": "call_2", "name": "apply_patch", "input": "*** Begin Patch\n+" + part(5) + "\n*** End Patch"},
			map[string]any{"type": "custom_tool_call_output", "call_id": "call_2", "output": part(6)},
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": part(7)}}},
			map[string]any{"type": "function_call", "call_id": "call_3", "name": "exec_command", "arguments": `{"cmd":"cat secrets/board.md"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_3", "output": "Wall time: 0.0100 seconds\nProcess exited with code 0\nOutput:\n" + localOnlyContent[0]},
			map[string]any{"type": "function_call", "call_id": "call_4", "name": "exec_command", "arguments": `{"cmd":"rg -n bid"}`},
			map[string]any{"type": "function_call_output", "call_id": "call_4", "output": "secrets/plan.md:4:" + localOnlyContent[1] + "\nsrc/bid.go:1:// bids"},
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "COMPANY CONFIDENTIAL\n" + localOnlyContent[2]}}},
			map[string]any{"type": "custom_tool_call", "call_id": "call_5", "name": "apply_patch", "input": "*** Begin Patch\n*** Update File: secrets/ops.md\n+" + localOnlyContent[3] + "\n*** End Patch"},
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "<user_shell_command>\n<command>\ncat secrets/badge.txt\n</command>\n<result>\nOutput:\n" + localOnlyContent[4] + "\n</result>\n</user_shell_command>"}}},
		},
		"client_metadata": map[string]string{"installation_id": "5b0c1d2e-inst-0001", "x-codex-turn-metadata": `{"request_kind":"turn"}`},
	})
	return string(body)
}

// secrets is every secret in the corpus, once.
func secrets() []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range guardtest.Secrets() {
		if !seen[s.Want] {
			seen[s.Want] = true
			out = append(out, s.Want)
		}
	}
	return out
}

// leaksIn is which secrets are in a body: as they are, as JSON escapes
// them once, and twice, as they would sit inside a call's arguments.
func leaksIn(body []byte) []string {
	var found []string
	for _, s := range secrets() {
		once, _ := json.Marshal(s)
		twice, _ := json.Marshal(string(once))
		forms := []string{s, strings.Trim(string(once), `"`), strings.Trim(string(twice), `"`)}
		for _, line := range strings.Split(s, "\n") {
			if len(line) >= 20 && !strings.HasPrefix(line, "-----") {
				forms = append(forms, line)
			}
		}
		for _, form := range forms {
			if strings.Contains(string(body), form) {
				found = append(found, fmt.Sprintf("%.12s… (%d bytes)", s, len(s)))
				break
			}
		}
	}
	return found
}

var placeholder = regexp.MustCompile(`JANUS_REDACTED_[0-9a-f]{12}`)

// echo is a fake OpenAI that records what it receives and answers with
// every placeholder it was sent, in prose and in a shell call's arguments,
// streamed in small pieces, so that the CLI gets them back only if Janus
// restores them.
type echo struct {
	mu   sync.Mutex
	sent [][]byte
}

func (e *echo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	e.mu.Lock()
	e.sent = append(e.sent, body)
	e.mu.Unlock()
	tokens := strings.Join(placeholder.FindAllString(string(body), -1), " ")
	args, _ := json.Marshal(map[string]any{"command": []string{"echo", tokens}})
	w.Header().Set("Content-Type", "text/event-stream")
	event := func(fields map[string]any) {
		data, _ := json.Marshal(fields)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", fields["type"], data)
	}
	event(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_1"}})
	text := "Using " + tokens + "."
	for i := 0; i < len(text); i += 7 {
		event(map[string]any{"type": "response.output_text.delta", "item_id": "m1", "output_index": 0, "content_index": 0, "delta": text[i:min(i+7, len(text))]})
	}
	event(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": text}}}})
	for i := 0; i < len(args); i += 5 {
		event(map[string]any{"type": "response.function_call_arguments.delta", "item_id": "fc1", "output_index": 1, "delta": string(args[i:min(i+5, len(args))])})
	}
	event(map[string]any{"type": "response.output_item.done", "output_index": 1, "item": map[string]any{"type": "function_call", "call_id": "c", "name": "shell", "arguments": string(args)}})
	event(map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_1", "status": "completed", "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}})
}

// guarded is Janus with the guard on in front of an echo.
func guarded(t *testing.T, done func(proxy.Exchange)) (http.Handler, *echo) {
	t.Helper()
	e := &echo{}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return Handler(Options{
		OpenAI: mustURL(t, srv.URL+"/v1"), ChatGPT: mustURL(t, srv.URL+"/backend-api/codex"), SignIn: true,
		Redactor: guard.NewRedactor(&guard.Detector{}), LocalOnly: codexPolicy(t), KeepBodies: true, Done: done,
	}), e
}

func post(t *testing.T, handler http.Handler, path, body string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	for k, vs := range header {
		req.Header[k] = vs
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	return w
}

// TestTheCodexLeakCheckCanFail shows the check is not vacuous: with the
// guard off, the seeded turn sends every secret, and leaksIn says so.
func TestTheCodexLeakCheckCanFail(t *testing.T) {
	e := &echo{}
	srv := httptest.NewServer(e)
	defer srv.Close()
	handler := Handler(Options{OpenAI: mustURL(t, srv.URL+"/v1"), ChatGPT: mustURL(t, srv.URL)})
	if w := post(t, handler, "/openai/v1/responses", seededTurn(), apiKey()); w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if got, want := len(leaksIn(e.sent[0])), len(secrets()); got != want {
		t.Errorf("with the guard off the check found %d of %d secrets; it would miss a leak", got, want)
	}
	if got, want := len(localOnlyIn(e.sent[0])), len(localOnlyContent); got != want {
		t.Errorf("with the guard off the check found %d of %d pieces of local-only content", got, want)
	}
	if len(secrets()) < 13 {
		t.Errorf("the corpus has only %d secrets", len(secrets()))
	}
}

func TestNoSecretReachesOpenAIFromTheCodexCLI(t *testing.T) {
	exchanges := make(chan proxy.Exchange, 4)
	handler, e := guarded(t, func(ex proxy.Exchange) { exchanges <- ex })
	for _, path := range []string{"/openai/v1/responses", "/chatgpt/backend-api/codex/responses"} {
		w := post(t, handler, path, seededTurn(), signedIn())
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", path, w.Code, w.Body)
		}
		sent := e.sent[len(e.sent)-1]
		if leaks := leaksIn(sent); len(leaks) > 0 {
			t.Errorf("%s: %d secrets reached OpenAI: %v", path, len(leaks), leaks)
		}
		if leaks := localOnlyIn(sent); len(leaks) > 0 {
			t.Errorf("%s: local-only content reached OpenAI: %q", path, leaks)
		}
		// The CLI gets every one back, in the text and in the call it
		// would run, and no placeholder.
		answer := w.Body.String()
		if placeholder.MatchString(answer) {
			t.Errorf("%s: a placeholder reached the CLI", path)
		}
		echoed := placeholder.FindAllString(string(sent), -1)
		var call string
		for _, line := range strings.Split(answer, "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, `"function_call"`) {
				var ev struct{ Item struct{ Arguments string } }
				_ = json.Unmarshal([]byte(data), &ev)
				call = ev.Item.Arguments
			}
		}
		var args struct{ Command []string }
		if err := json.Unmarshal([]byte(call), &args); err != nil || len(args.Command) != 2 {
			t.Fatalf("%s: the call's arguments do not read: %q", path, call)
		}
		for _, s := range secrets() {
			if strings.Contains(seededTurn(), strings.Trim(string(mustJSON(s)), `"`)) && !strings.Contains(args.Command[1], s) {
				t.Errorf("%s: %.12s… did not come back in the call's arguments", path, s)
			}
		}
		ex := <-exchanges
		if g := ex.Guard; g == nil || !g.Scanned || g.Replaced != len(secrets()) || g.Restored < len(echoed) || g.Blocked != "" ||
			g.Withheld != len(localOnlyContent) || len(g.LocalOnly) == 0 {
			t.Errorf("%s: the exchange's guard is %+v", path, g)
		}
		if rec := ledger.FromExchange(ex); rec.Class != "main" {
			t.Errorf("%s: classified %q", path, rec.Class)
		}
		if len(leaksIn(ex.SentBody)) > 0 || len(leaksIn(ex.RequestBody)) == 0 {
			t.Errorf("%s: the capture should hold what the CLI sent and, apart, what reached OpenAI", path)
		}
	}
	// The same turn sent again reaches OpenAI in the same bytes.
	post(t, handler, "/openai/v1/responses", seededTurn(), apiKey())
	if string(e.sent[0]) != string(e.sent[len(e.sent)-1]) {
		t.Error("the same turn was sent in different bytes, which would break OpenAI's cache")
	}
}

func mustJSON(s string) []byte {
	b, _ := json.Marshal(s)
	return b
}

func TestACompressedBodyIsRefusedWhileTheGuardIsOn(t *testing.T) {
	exchanges := make(chan proxy.Exchange, 1)
	handler, e := guarded(t, func(ex proxy.Exchange) { exchanges <- ex })
	header := signedIn()
	header.Set("Content-Encoding", "zstd")
	w := post(t, handler, "/chatgpt/backend-api/codex/responses", "\x28\xb5\x2f\xfd compressed", header)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status %d", w.Code)
	}
	if _, message := openAIError(t, w.Body.Bytes()); !strings.Contains(message, "enable_request_compression=false") {
		t.Errorf("the refusal does not say what to do: %s", message)
	}
	if len(e.sent) != 0 {
		t.Error("a body the guard could not read was sent")
	}
	if ex := <-exchanges; ex.Guard == nil || ex.Guard.Blocked == "" || ex.Backend != "none" {
		t.Errorf("the ledger is not told: guard %+v, backend %q", ex.Guard, ex.Backend)
	}
}

func TestABodyTheGuardCannotReadIsNotSent(t *testing.T) {
	handler, e := guarded(t, nil)
	w := post(t, handler, "/openai/v1/responses", `{"input": "unfinished`, apiKey())
	if w.Code != http.StatusInternalServerError || len(e.sent) != 0 {
		t.Errorf("status %d, %d sent", w.Code, len(e.sent))
	}
	openAIError(t, w.Body.Bytes())
}

func TestARequestWithNoBodyPassesTheGuard(t *testing.T) {
	handler, e := guarded(t, nil)
	if w := send(t, handler, http.MethodGet, "/chatgpt/backend-api/codex/models", signedIn()); w.Code != http.StatusOK || len(e.sent) != 1 {
		t.Errorf("status %d, %d sent", w.Code, len(e.sent))
	}
}

func TestAnAnswerJanusCannotReadIsWithheldWhenItHasSecretsToRestore(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "br")
		_, _ = io.WriteString(w, "\x8b\x02\x80compressed")
	}))
	defer upstream.Close()
	handler := Handler(Options{OpenAI: mustURL(t, upstream.URL+"/v1"), ChatGPT: mustURL(t, upstream.URL), Redactor: guard.NewRedactor(&guard.Detector{})})
	w := post(t, handler, "/openai/v1/responses", seededTurn(), apiKey())
	if w.Code != http.StatusBadGateway {
		t.Errorf("status %d", w.Code)
	}
	openAIError(t, w.Body.Bytes())
}

func TestARequestTheLocalOnlyPolicyCannotReadIsNotSent(t *testing.T) {
	handler, e := guarded(t, nil)
	// A memory summary carries traces of past sessions, which the policy
	// cannot tell the sources of.
	w := post(t, handler, "/openai/v1/memories/trace_summarize", `{"traces":[{"items":[]}]}`, apiKey())
	if _, message := openAIError(t, w.Body.Bytes()); w.Code != http.StatusInternalServerError || !strings.Contains(message, "janus: guard.localOnly cannot be checked") {
		t.Errorf("status %d: %s", w.Code, message)
	}
	if len(e.sent) != 0 {
		t.Error("a request the policy could not read was sent")
	}
}

func TestKeepFromOpenAIKeepsTheCodexCLIsTurnsFromBothOfItsUpstreams(t *testing.T) {
	e := &echo{}
	srv := httptest.NewServer(e)
	defer srv.Close()
	keep := guard.NewKeepFrom()
	if err := keep.Add("openai", []string{"secrets/**"}, nil, false); err != nil {
		t.Fatal(err)
	}
	handler := Handler(Options{OpenAI: mustURL(t, srv.URL+"/v1"), ChatGPT: mustURL(t, srv.URL+"/backend-api/codex"), SignIn: true, KeepFrom: keep})
	for _, path := range []string{"/openai/v1/responses", "/chatgpt/backend-api/codex/responses"} {
		w := post(t, handler, path, seededTurn(), signedIn())
		if _, message := openAIError(t, w.Body.Bytes()); !strings.Contains(message, "guard.keepFrom.openai keeps this from it") {
			t.Errorf("%s: status %d: %s", path, w.Code, message)
		}
	}
	if len(e.sent) != 0 {
		t.Errorf("%d turns keepFrom bars reached OpenAI", len(e.sent))
	}
	if w := post(t, handler, "/openai/v1/responses", `{"input":"hello"}`, apiKey()); w.Code != http.StatusOK || len(e.sent) != 1 {
		t.Errorf("a turn keepFrom does not name: status %d, %d sent", w.Code, len(e.sent))
	}
}
