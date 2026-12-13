package responses

import (
	"bytes"
	"reflect"
	"testing"
)

// codexRequest is a turn in the shape the Codex CLI sends over HTTP, built
// by hand from docs/research/codex-cli.md: instructions, the whole history,
// a function tool and a custom one, store false, and client metadata.
const codexRequest = `{"model":"gpt-6.1-sol","instructions":"You are Codex.",` +
	`"input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"<permissions>"}]},` +
	`{"type":"message","role":"user","content":[{"type":"input_text","text":"Fix the test."},{"type":"input_image","image_url":"data:image/png;base64,AA"}]},` +
	`{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"gAAAA"},` +
	`{"type":"function_call","call_id":"call_1","name":"shell","arguments":"{\"command\":[\"ls\"]}"},` +
	`{"type":"function_call_output","call_id":"call_1","output":"a.go"},` +
	`{"type":"custom_tool_call","call_id":"call_2","name":"apply_patch","input":"*** Begin Patch"},` +
	`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done."}]}],` +
	`"tools":[{"type":"function","name":"shell","parameters":{"type":"object"}},{"type":"custom","name":"apply_patch","format":{"type":"grammar"}},{"type":"web_search"}],` +
	`"tool_choice":"auto","parallel_tool_calls":false,"reasoning":{"effort":"medium"},"store":false,"stream":true,` +
	`"include":["reasoning.encrypted_content"],"prompt_cache_key":"019a-thread",` +
	`"client_metadata":{"installation_id":"inst-1","x-codex-turn-metadata":"{\"request_kind\":\"turn\",\"turn_id\":\"t1\"}"}}`

func TestARequestIsReadWithoutChangingIt(t *testing.T) {
	r, err := ParseRequest([]byte(codexRequest))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(r.Bytes(), []byte(codexRequest)) {
		t.Error("Bytes is not the body as it arrived")
	}
	if r.Model() != "gpt-6.1-sol" || !r.Stream() || r.Instructions() != "You are Codex." || r.PromptCacheKey() != "019a-thread" {
		t.Errorf("model %q, stream %v, instructions %q, cache key %q", r.Model(), r.Stream(), r.Instructions(), r.PromptCacheKey())
	}
	if store, set := r.Store(); store || !set {
		t.Errorf("store %v, set %v", store, set)
	}
	var types []string
	for _, it := range r.Input() {
		types = append(types, it.Type)
	}
	want := []string{"message", "message", "reasoning", "function_call", "function_call_output", "custom_tool_call", "message"}
	if !reflect.DeepEqual(types, want) {
		t.Errorf("input types %v", types)
	}
	if got := r.Input()[1].Text(); got != "Fix the test." {
		t.Errorf("the user's text is %q", got)
	}
	if got := r.Input()[6].Text(); got != "Done." || r.Input()[6].Role != "assistant" {
		t.Errorf("the assistant's text is %q", got)
	}
	if r.Input()[3].Text() != "" {
		t.Error("a function call has text")
	}
	var tools []string
	for _, tool := range r.Tools() {
		tools = append(tools, tool.Type+":"+tool.Name)
	}
	if !reflect.DeepEqual(tools, []string{"function:shell", "custom:apply_patch", "web_search:"}) {
		t.Errorf("tools %v", tools)
	}
	if r.RequestKind() != "turn" || r.ClientMetadata()["installation_id"] != "inst-1" {
		t.Errorf("request kind %q, metadata %v", r.RequestKind(), r.ClientMetadata())
	}
	if v, ok := r.Field("include"); !ok || string(v) != `["reasoning.encrypted_content"]` {
		t.Errorf("include is %s", v)
	}
	var call struct {
		Arguments string `json:"arguments"`
	}
	if err := r.Input()[3].Decode(&call); err != nil || call.Arguments != `{"command":["ls"]}` {
		t.Errorf("the call decodes to %+v, %v", call, err)
	}
}

func TestAStringInputIsOneUserMessage(t *testing.T) {
	r, err := ParseRequest([]byte(`{"model":"m","input":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	in := r.Input()
	if len(in) != 1 || in[0].Type != "message" || in[0].Role != "user" || in[0].Text() != "hello" {
		t.Errorf("input %+v", in)
	}
	if store, set := r.Store(); !store || set {
		t.Errorf("store left out reads as %v, set %v; OpenAI's default is true", store, set)
	}
}

func TestAMessageWithoutATypeIsAMessage(t *testing.T) {
	r, err := ParseRequest([]byte(`{"input":[{"role":"user","content":"short form"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if it := r.Input()[0]; it.Type != "message" || it.Text() != "short form" {
		t.Errorf("item %+v, text %q", it, it.Text())
	}
}

func TestRequestKindIsEmptyWithoutTurnMetadata(t *testing.T) {
	for _, body := range []string{
		`{"input":[]}`,
		`{"client_metadata":{"installation_id":"i"}}`,
		`{"client_metadata":{"x-codex-turn-metadata":"not json"}}`,
	} {
		r, err := ParseRequest([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if k := r.RequestKind(); k != "" {
			t.Errorf("%s: request kind %q", body, k)
		}
	}
	r, _ := ParseRequest([]byte(`{"client_metadata":{"x-codex-turn-metadata":"{\"request_kind\":\"compaction\"}"}}`))
	if r.RequestKind() != "compaction" {
		t.Errorf("request kind %q", r.RequestKind())
	}
}

func TestBodiesJanusCannotReadAreRefused(t *testing.T) {
	for _, body := range []string{
		``, `[]`, `null`, `"x"`, `{"model":"m"} trailing`, `{"input":5}`,
		`{"input":[{"content":"no type or role"}]}`, `{"tools":{}}`, `{"store":"no"}`,
		`{"client_metadata":{"a":1}}`,
	} {
		if _, err := ParseRequest([]byte(body)); err == nil {
			t.Errorf("%q was read", body)
		}
	}
}

func TestCompressedBodiesAreOpaque(t *testing.T) {
	for encoding, opaque := range map[string]bool{"": false, "identity": false, "zstd": true, "ZSTD ": true, "gzip": true} {
		if Opaque(encoding) != opaque {
			t.Errorf("Opaque(%q) = %v", encoding, !opaque)
		}
	}
}
