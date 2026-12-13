package guard

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/risadams/janus/internal/guard/guardtest"
)

// codexTurn is a Codex CLI turn, built by hand in the shape
// docs/research/codex-cli.md describes, with the corpus's secrets dealt
// out over every part of it that carries the user's text.
func codexTurn(t *testing.T) (body []byte, secrets []string) {
	t.Helper()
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
	args, _ := json.Marshal(map[string]any{"command": []string{"bash", "-lc", "deploy --token '" + part(3) + "'"}, "env": map[string]string{"note": part(4)}})
	body, err := json.Marshal(map[string]any{
		"model": "gpt-6.1-sol", "stream": true, "store": false,
		"instructions": "You are Codex.\n" + part(0),
		"tools":        []any{map[string]any{"type": "function", "name": "shell", "description": "Runs a command.", "parameters": map[string]any{"type": "object"}}},
		"input": []any{
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "set this up:\n" + part(1)}}},
			map[string]any{"type": "reasoning", "id": "rs_1", "summary": []any{map[string]any{"type": "summary_text", "text": "They gave me " + part(2)}}, "encrypted_content": "gAAAAB" + guardtest.Rnd},
			map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "shell", "arguments": string(args)},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": part(5)},
			map[string]any{"type": "custom_tool_call", "call_id": "call_2", "name": "apply_patch", "input": "*** Begin Patch\n+" + part(6) + "\n*** End Patch"},
			map[string]any{"type": "custom_tool_call_output", "call_id": "call_2", "output": []any{map[string]any{"type": "input_text", "text": part(7)}}},
			map[string]any{"role": "assistant", "content": "I used them."},
			map[string]any{"type": "input_image", "image_url": "data:image/png;base64,iVBORw0KGgo"},
		},
		"client_metadata":  map[string]string{"installation_id": "inst-1"},
		"prompt_cache_key": "thread-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range all {
		secrets = append(secrets, s.Want)
	}
	return body, secrets
}

func TestTheCodexCLIsSecretsAreReplacedEverywhereTheyCanBe(t *testing.T) {
	body, secrets := codexTurn(t)
	r := NewRedactor(&Detector{})
	rd, err := r.RedactResponses(body)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range secrets {
		for _, form := range escapedForms(s) {
			if strings.Contains(string(rd.Body), string(form)) {
				t.Errorf("%.12s… is still in the request", s)
			}
		}
	}
	if rd.Report.Findings < len(secrets) {
		t.Errorf("%d findings for %d secrets: %v", rd.Report.Findings, len(secrets), rd.Report.Where)
	}
	for _, kept := range []string{`"encrypted_content":"gAAAAB` + guardtest.Rnd, `"call_id":"call_1"`, `"installation_id":"inst-1"`, `"name":"shell"`} {
		if !strings.Contains(string(rd.Body), kept) {
			t.Errorf("%q was changed", kept)
		}
	}
	// The same turn again sends the same bytes, which the cache needs.
	again, err := r.RedactResponses(body)
	if err != nil || string(again.Body) != string(rd.Body) {
		t.Errorf("the second redaction differs (%v)", err)
	}
}

func TestACodexRequestThatCannotBeReadIsNotSent(t *testing.T) {
	r := NewRedactor(&Detector{})
	deep := strings.Repeat(`{"a":`, maxDepth+1) + `"x"` + strings.Repeat(`}`, maxDepth+1)
	for name, body := range map[string]string{
		"not JSON":           `{"input": "unfinished`,
		"not an object":      `["input"]`,
		"data after it":      `{"input":"hi"} {"input":"more"}`,
		"nested too deeply":  `{"input":[` + deep + `]}`,
		"compressed, unread": "\x28\xb5\x2f\xfd\x00\x58\x61\x00\x00",
	} {
		if _, err := r.RedactResponses([]byte(body)); err == nil {
			t.Errorf("%s: no error, so it would be sent unchecked", name)
		}
	}
	if rd, err := r.RedactResponses(nil); err != nil || rd.Active() {
		t.Errorf("an empty body: %v", err)
	}
}

func TestDetectOnlyFindsTheSameInTheCodexCLIsRequests(t *testing.T) {
	body, secrets := codexTurn(t)
	report, err := (&Detector{}).ScanResponses(body)
	if err != nil || report.Findings < len(secrets) {
		t.Errorf("%d findings for %d secrets (%v)", report.Findings, len(secrets), err)
	}
}

// responsesStream is a streamed Responses answer: text in the given
// pieces, a function call whose arguments are args in the given pieces,
// and the items' done events and the completed response carrying them
// whole, as OpenAI sends them.
func responsesStream(text []string, args []string) string {
	var b strings.Builder
	event := func(kind string, fields map[string]any) {
		fields["type"] = kind
		data, _ := json.Marshal(fields)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", kind, data)
	}
	whole := strings.Join(text, "")
	message := map[string]any{"type": "message", "id": "msg_1", "role": "assistant", "status": "completed",
		"content": []any{map[string]any{"type": "output_text", "text": whole}}}
	call := map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "shell", "arguments": strings.Join(args, ""), "status": "completed"}
	event("response.created", map[string]any{"response": map[string]any{"id": "resp_1", "status": "in_progress"}})
	event("response.output_item.added", map[string]any{"output_index": 0, "item": map[string]any{"type": "message", "id": "msg_1", "role": "assistant", "content": []any{}}})
	for i, p := range text {
		event("response.output_text.delta", map[string]any{"item_id": "msg_1", "output_index": 0, "content_index": 0, "delta": p, "sequence_number": i})
	}
	event("response.output_text.done", map[string]any{"item_id": "msg_1", "output_index": 0, "content_index": 0, "text": whole})
	event("response.output_item.done", map[string]any{"output_index": 0, "item": message})
	event("response.output_item.added", map[string]any{"output_index": 1, "item": map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "shell", "arguments": ""}})
	for _, p := range args {
		event("response.function_call_arguments.delta", map[string]any{"item_id": "fc_1", "output_index": 1, "delta": p})
	}
	event("response.function_call_arguments.done", map[string]any{"item_id": "fc_1", "output_index": 1, "arguments": strings.Join(args, "")})
	event("response.output_item.done", map[string]any{"output_index": 1, "item": call})
	event("response.completed", map[string]any{"response": map[string]any{"id": "resp_1", "status": "completed", "output": []any{message, call},
		"usage": map[string]any{"input_tokens": 9, "output_tokens": 4}}})
	return b.String()
}

// readResponses reads what the client got: the text and arguments put
// together from the deltas, the same from the done events, and whether
// the answer was stopped.
type readBack struct {
	deltaText, deltaArgs, doneText, doneArgs, completed string
	failed                                              bool
}

func readResponses(t *testing.T, stream string) readBack {
	t.Helper()
	var got readBack
	for _, line := range strings.Split(stream, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var ev struct {
			Type, Delta, Text, Arguments string
			Item                         json.RawMessage
			Response                     json.RawMessage
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatalf("an event in the output is not valid JSON: %q", data)
		}
		switch ev.Type {
		case "response.output_text.delta":
			got.deltaText += ev.Delta
		case "response.function_call_arguments.delta":
			got.deltaArgs += ev.Delta
		case "response.output_text.done":
			got.doneText = ev.Text
		case "response.function_call_arguments.done":
			got.doneArgs = ev.Arguments
		case "response.completed":
			got.completed = string(ev.Response)
		case "response.failed":
			got.failed = true
		}
	}
	return got
}

func restoreResponses(t *testing.T, rd *Redaction, stream string, bytewise bool) (string, *ResponsesRestorer) {
	t.Helper()
	var src io.Reader = strings.NewReader(stream)
	if bytewise {
		src = iotest.OneByteReader(src)
	}
	r := rd.RestoreResponses(io.NopCloser(src))
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out), r
}

// codexRedaction redacts a request holding secret, and returns the
// placeholder it was given.
func codexRedaction(t *testing.T, secret string) (*Redaction, string) {
	t.Helper()
	r := NewRedactor(&Detector{})
	body, _ := json.Marshal(map[string]any{"input": "the key: " + secret, "model": "m"})
	r.known[secret] = "test"
	rd, err := r.RedactResponses(body)
	if err != nil || !rd.Active() {
		t.Fatalf("nothing was redacted (%v)", err)
	}
	return rd, r.placeholder(secret)
}

func TestTheCodexCLIGetsItsSecretsBackHoweverTheAnswerIsCut(t *testing.T) {
	// A secret with a quote and a backslash, which JSON must escape inside
	// the call's arguments.
	secret := `Zq"8\Lp` + guardtest.Rnd[:12]
	rd, token := codexRedaction(t, secret)
	text := "Use " + token + " for the deploy, then " + token + " again."
	argsWith := func(s string) string {
		b, _ := json.Marshal(map[string]any{"command": []string{"deploy", "--token", s}})
		return string(b)
	}
	args := argsWith(token)
	wantText := strings.ReplaceAll(text, token, secret)
	wantArgs := argsWith(secret)

	for cut := 0; cut <= len(text); cut++ {
		for _, bytewise := range []bool{false, true} {
			argCut := cut % (len(args) + 1)
			out, r := restoreResponses(t, rd, responsesStream([]string{text[:cut], text[cut:]}, []string{args[:argCut], args[argCut:]}), bytewise)
			got := readResponses(t, out)
			if got.failed || r.Err != nil {
				t.Fatalf("cut at %d: the answer was stopped: %v", cut, r.Err)
			}
			if got.deltaText != wantText || got.doneText != wantText {
				t.Fatalf("cut at %d (bytewise %v): text %q, done %q", cut, bytewise, got.deltaText, got.doneText)
			}
			if got.deltaArgs != wantArgs || got.doneArgs != wantArgs {
				t.Fatalf("cut at %d: arguments %q, done %q", argCut, got.deltaArgs, got.doneArgs)
			}
			if strings.Contains(out, placeholderPrefix) {
				t.Fatalf("cut at %d: a placeholder reached the client", cut)
			}
			if !strings.Contains(got.completed, strings.Trim(string(encodeString(secret)), `"`)) {
				t.Fatalf("cut at %d: the completed response does not carry the secret back", cut)
			}
		}
	}
}

func TestAnAnswerWithNothingToRestoreIsByteIdentical(t *testing.T) {
	rd, _ := codexRedaction(t, "Zq8Lp"+guardtest.Rnd[:12])
	stream := responsesStream([]string{"All done.", " Nothing", " secret here, though JANUS is a name."}, []string{`{"command":`, `["ls"]}`})
	for _, bytewise := range []bool{false, true} {
		if out, r := restoreResponses(t, rd, stream, bytewise); out != stream || r.Restored != 0 {
			t.Errorf("bytewise %v: the answer was changed", bytewise)
		}
	}
}

func TestACodexToolCallWithAPlaceholderJanusCannotRestoreIsStopped(t *testing.T) {
	rd, token := codexRedaction(t, "Zq8Lp"+guardtest.Rnd[:12])
	forged := placeholderPrefix + "0123456789ab"
	cut := token[:len(token)-3]

	// In prose, it is left as the model wrote it.
	out, r := restoreResponses(t, rd, responsesStream([]string{"See " + forged + "."}, []string{`{}`}), false)
	if got := readResponses(t, out); got.failed || r.Err != nil || !strings.Contains(got.deltaText, forged) {
		t.Errorf("prose with an unknown placeholder: failed %v, text %q", got.failed, got.deltaText)
	}
	// In a tool call, whole or cut off, the answer stops before the CLI
	// can run it.
	for name, args := range map[string]string{"unknown": `{"token":"` + forged + `"}`, "cut off": `{"token":"` + cut} {
		out, r := restoreResponses(t, rd, responsesStream([]string{"Running it."}, []string{args}), false)
		got := readResponses(t, out)
		if !got.failed || r.Err == nil {
			t.Errorf("%s: the tool call went on", name)
		}
		if got.doneArgs != "" {
			t.Errorf("%s: the call's arguments reached the client whole: %q", name, got.doneArgs)
		}
	}
}

func TestACodexAnswerNotStreamedGetsItsSecretsBack(t *testing.T) {
	secret := "Zq8Lp" + guardtest.Rnd[:12]
	rd, token := codexRedaction(t, secret)
	body := `{"id":"resp_1","output":[{"type":"message","content":[{"type":"output_text","text":"use ` + token + `"}]},` +
		`{"type":"function_call","name":"shell","arguments":"{\"t\":\"` + token + `\"}"}]}`
	out, n, err := rd.RestoreResponsesJSON([]byte(body))
	if err != nil || n != 2 || strings.Contains(string(out), placeholderPrefix) || !strings.Contains(string(out), secret) {
		t.Errorf("restored %d (%v): %s", n, err, out)
	}
	forged := strings.ReplaceAll(body, `\"t\":\"`+token, `\"t\":\"`+placeholderPrefix+"0123456789ab")
	if _, _, err := rd.RestoreResponsesJSON([]byte(forged)); err == nil {
		t.Error("a tool call with a placeholder Janus never issued was let through")
	}
}
