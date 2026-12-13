package openai

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/risadams/janus/internal/anthropic"
	"github.com/risadams/janus/internal/backend"
	"github.com/risadams/janus/internal/openai/openaitest"
)

// OpenAI's reasoning travels in Claude Code's history inside a thinking
// block Janus signs with its own envelope, goes back to OpenAI in place,
// and never reaches Claude (#410).

// inputItems is a translated request's input, each item as it will be
// sent.
func inputItems(t *testing.T, body []byte) []json.RawMessage {
	t.Helper()
	var b struct {
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatal(err)
	}
	return b.Input
}

// doneItems is every item a Responses stream finished, as OpenAI sent it.
func doneItems(t *testing.T, stream []byte) []json.RawMessage {
	t.Helper()
	var items []json.RawMessage
	for _, line := range strings.Split(string(stream), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var e struct {
			Type string          `json:"type"`
			Item json.RawMessage `json:"item"`
		}
		if json.Unmarshal([]byte(data), &e) == nil && e.Type == "response.output_item.done" {
			items = append(items, e.Item)
		}
	}
	return items
}

// sameJSON reports whether two JSON values are the same once compacted.
func sameJSON(a, b []byte) bool {
	var ca, cb bytes.Buffer
	return json.Compact(&ca, a) == nil && json.Compact(&cb, b) == nil && bytes.Equal(ca.Bytes(), cb.Bytes())
}

// openAITurn asks the fake OpenAI for the reply, translates its stream as
// Janus does for a request to model, and returns what Claude Code keeps and
// the items OpenAI finished.
func openAITurn(t *testing.T, tr *Translated, model string, reply ...openaitest.Item) (string, []json.RawMessage) {
	t.Helper()
	srv := openaitest.New(t, openaitest.Answer(reply...))
	raw, err := io.ReadAll(ask(t, srv, true).Body)
	if err != nil {
		t.Fatal(err)
	}
	var stream bytes.Buffer
	opts := ResponseOptions{Model: "claude-sonnet-5-5", Tools: tr.Tools, family: reasoningFamily(model)}
	if _, err := TranslateStream(&stream, bytes.NewReader(raw), opts); err != nil {
		t.Fatal(err)
	}
	return received(t, stream.String()), doneItems(t, raw)
}

func TestOpenAIsReasoningGoesBackToOpenAIAndNeverToClaude(t *testing.T) {
	const model = "gpt-6.1-sol"
	var c conversation
	c.add(`{"role":"user","content":"What is in this folder?"}`,
		`{"role":"assistant","content":[{"type":"thinking","thinking":"I should list it.","signature":"EqQBClaudeSig"},{"type":"text","text":"Let me look."}]}`,
		`{"role":"user","content":"Go on, on OpenAI."}`)
	sentToClaude := messagesJSON(c.toClaude(t))

	// First OpenAI turn: reasoning, then a tool call.
	first, err := TranslateRequest(c.request(), RequestOptions{Model: model})
	if err != nil {
		t.Fatal(err)
	}
	turn, done := openAITurn(t, first, model,
		openaitest.Reasoning{Summary: "Listing.", Encrypted: "gAAAA-first"},
		openaitest.Call{CallID: "call_1", Name: "Bash", Arguments: `{"command":"ls"}`})
	if !strings.Contains(turn, `"signature":"`+reasoningPrefix) {
		t.Fatalf("Claude Code was not given Janus's envelope: %s", turn)
	}
	c.add(turn, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"a.go"}]}`)

	// Second OpenAI turn: the first turn's reasoning goes back in place,
	// before its call, exactly as OpenAI sent it.
	second, err := TranslateRequest(c.request(), RequestOptions{Model: model})
	if err != nil {
		t.Fatal(err)
	}
	acceptedByOpenAI(t, second.Body)
	items := inputItems(t, second.Body)
	at := -1
	for i, it := range items {
		if sameJSON(it, done[0]) {
			at = i
		}
	}
	if at < 0 {
		t.Fatalf("the reasoning OpenAI sent, %s, did not go back:\n%s", done[0], second.Body)
	}
	if !bytes.Contains(items[at+1], []byte(`"type":"function_call"`)) {
		t.Errorf("the reasoning went back at input[%d], not just before its call: %s", at, items[at+1])
	}
	turn, done2 := openAITurn(t, second, model,
		openaitest.Reasoning{Encrypted: "gAAAA-second"},
		openaitest.Text{Text: "One Go file."})
	c.add(turn, `{"role":"user","content":"Thanks."}`)

	// Third OpenAI turn: both turns' reasoning, and every item the second
	// turn sent is sent again in the same bytes, so OpenAI's cache holds.
	third, err := TranslateRequest(c.request(), RequestOptions{Model: model})
	if err != nil {
		t.Fatal(err)
	}
	items3 := inputItems(t, third.Body)
	for i := range items {
		if !bytes.Equal(items[i], items3[i]) {
			t.Errorf("input[%d] changed between two OpenAI turns:\n%s\n%s", i, items[i], items3[i])
		}
	}
	found := false
	for _, it := range items3 {
		found = found || sameJSON(it, done2[0])
	}
	if !found {
		t.Errorf("the second turn's reasoning did not go back:\n%s", third.Body)
	}

	// Another model family cannot use it, so it is not sent.
	other, err := TranslateRequest(c.request(), RequestOptions{Model: "gpt-5.6-sol"})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(other.Body, []byte("gAAAA-")) {
		t.Errorf("reasoning went to another model family:\n%s", other.Body)
	}

	// Nor to a local model, which could make nothing of it.
	local := c.request()
	stages, err := backend.Normalize(local, "qwen3")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(local.Bytes(), []byte(reasoningPrefix)) {
		t.Errorf("OpenAI's reasoning went to the local model:\n%s", local.Bytes())
	}
	if !slices.Contains(stages, backend.StageDropReasoning) || !bytes.Contains(local.Bytes(), []byte("EqQBClaudeSig")) {
		t.Errorf("stages %v; the local model was sent:\n%s", stages, local.Bytes())
	}

	// Back to Claude: OpenAI's reasoning is left out, and what Claude was
	// sent before goes in the same bytes.
	back := c.toClaude(t)
	if bytes.Contains(back.Bytes(), []byte(reasoningPrefix)) || bytes.Contains(back.Bytes(), []byte("gAAAA-")) {
		t.Errorf("OpenAI's reasoning went to Claude:\n%s", back.Bytes())
	}
	msgs := messagesJSON(back)
	for i := range sentToClaude {
		if !bytes.Equal(sentToClaude[i], msgs[i]) {
			t.Errorf("messages[%d], sent to Claude before the move, changed:\n%s\n%s", i, sentToClaude[i], msgs[i])
		}
	}
}

func TestAnAnswerNotStreamedCarriesItsReasoningToo(t *testing.T) {
	srv := openaitest.New(t, openaitest.Answer(
		openaitest.Reasoning{Encrypted: "gAAAA-whole"},
		openaitest.Text{Text: "Done."}))
	raw, err := io.ReadAll(ask(t, srv, false).Body)
	if err != nil {
		t.Fatal(err)
	}
	out, _, err := TranslateResponse(raw, ResponseOptions{family: reasoningFamily("gpt-6.1-sol")})
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Content []anthropic.ThinkingBlock `json:"content"`
	}
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	env, ok := openReasoning(m.Content[0].Signature)
	if !ok || !bytes.Contains(env.Item, []byte(`"encrypted_content":"gAAAA-whole"`)) {
		t.Errorf("the thinking block's signature is %q", m.Content[0].Signature)
	}
}

func TestReasoningIsNotSealedWithoutAFamily(t *testing.T) {
	srv := openaitest.New(t, openaitest.Answer(openaitest.Reasoning{Encrypted: "gAAAA-x"}, openaitest.Text{Text: "Hi."}))
	var stream bytes.Buffer
	if _, err := TranslateStream(&stream, ask(t, srv, true).Body, ResponseOptions{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(received(t, stream.String()), `"signature":""`) {
		t.Errorf("reasoning without a known family was sealed: %s", stream.String())
	}
}

func TestAnEnvelopeThatDoesNotOpenIsLeftOut(t *testing.T) {
	var c conversation
	c.add(`{"role":"user","content":"Hi."}`,
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"`+reasoningPrefix+`not base64!"},{"type":"text","text":"Hello."}]}`,
		`{"role":"user","content":"Again."}`)
	tr, err := TranslateRequest(c.request(), RequestOptions{Model: "gpt-6.1-sol"})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(tr.Body, []byte(`"type":"reasoning"`)) {
		t.Errorf("a broken envelope was sent:\n%s", tr.Body)
	}
}

func TestReasoningFamilies(t *testing.T) {
	for model, want := range map[string]string{
		"gpt-6.1-sol":            "gpt-6.1",
		"gpt-6.1-luna":           "gpt-6.1",
		"gpt-6-luna":             "gpt-6",
		"gpt-5.6-sol-2026-09-30": "gpt-5.6",
		"gpt-5.3-codex":          "gpt-5.3",
		"gpt-6.1":                "gpt-6.1",
		"o3":                     "o3",
		"":                       "",
	} {
		if got := reasoningFamily(model); got != want {
			t.Errorf("reasoningFamily(%q) = %q, want %q", model, got, want)
		}
	}
}
