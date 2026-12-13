package responses

import (
	"bytes"
	"reflect"
	"testing"
)

// Seeds for FuzzParseRequest: hand-built, in the shapes the Codex CLI
// sends. Real captures are never used; they hold prompts and credentials.
var requestSeeds = []string{
	codexRequest,
	`{"model":"m","input":"hi"}`,
	`{"input":[{"role":"user","content":[{"type":"input_text","text":"a"},{"type":"input_file","file_data":"x"}]}],"client_metadata":{"x-codex-turn-metadata":"{\"request_kind\":\"memory\"}"}}`,
	`{"previous_response_id":"resp_1","input":[{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"x"}]}],"unknown":[1,{"deep":null}]}`,
}

// Whatever a request holds, reading it never panics, and a request Janus
// reads goes out as the bytes it came in.
func FuzzParseRequest(f *testing.F) {
	for _, s := range requestSeeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		r, err := ParseRequest(data)
		if err != nil {
			return
		}
		if !bytes.Equal(r.Bytes(), data) {
			t.Fatal("Bytes is not the body as it arrived")
		}
		for _, it := range r.Input() {
			_ = it.Text()
		}
		_ = r.RequestKind()
	})
}

const streamSeed = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-6.1-sol","status":"in_progress"}}` + "\n\n" +
	`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning"}}` + "\n\n" +
	`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","name":"shell"}}` + "\n\n" +
	": keep-alive\r\n\r\n" +
	`data: {"type":"codex.rate_limits","primary":{"used_percent":1}}` + "\n\n" +
	`data: {"type":"error","code":"server_error","message":"x"}` + "\n\n" +
	`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":3,"output_tokens":1}}}` + "\n\n"

// The Observer reads an answer as it is relayed, in whatever pieces the
// network delivers. How a body is cut must not change what it learns.
func FuzzObserverIgnoresHowTheBodyIsCut(f *testing.F) {
	f.Add([]byte(streamSeed), uint16(41), true)
	f.Add([]byte(`{"id":"resp_1","object":"response","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message"}],"usage":{"input_tokens":1}}`), uint16(7), false)
	f.Add([]byte(`{"error":{"message":"busy","type":"server_error","code":"server_error"}}`), uint16(3), false)
	f.Fuzz(func(t *testing.T, body []byte, cut uint16, stream bool) {
		contentType := "application/json"
		if stream {
			contentType = "text/event-stream"
		}
		whole := NewObserver(contentType)
		_, _ = whole.Write(body)
		at := int(cut) % (len(body) + 1)
		pieces := NewObserver(contentType)
		_, _ = pieces.Write(body[:at])
		_, _ = pieces.Write(body[at:])
		if a, b := whole.Summary(), pieces.Summary(); !reflect.DeepEqual(a, b) {
			t.Fatalf("cut at %d of %d changed the summary:\nwhole  %+v\npieces %+v", at, len(body), a, b)
		}
	})
}
