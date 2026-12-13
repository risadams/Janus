package codex

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/risadams/janus/internal/responses"
)

// FuzzWithoutInstallationID holds the capture's copy of a request body to
// two promises, whatever the body: the installation id is gone from it,
// and a body that carries none is kept as it came.
func FuzzWithoutInstallationID(f *testing.F) {
	for _, seed := range []string{
		turn,
		`{"client_metadata":{"installation_id":"ab"},"input":"ab"}`,
		`{"client_metadata":{"installation_id":"<inst-0001>"}}`,
		`{"client_metadata":{"installation_id":"inst\"0001-quoted"},"input":"inst\"0001-quoted"}`,
		`{"client_metadata":{"installation_id":""}}`,
		`{"client_metadata":{"installation_id":7}}`,
		`{"client_metadata":{"installation_id":"inst\/0001\u0041-escaped"},"input":"inst\/0001\u0041-escaped"}`,
		`{"input":"x"}`,
		`not json`,
		``,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		kept := withoutInstallationID(body)
		req, err := responses.ParseRequest(body)
		if err != nil {
			if !bytes.Equal(kept, body) {
				t.Fatalf("a body Janus cannot read was changed: %q became %q", body, kept)
			}
			return
		}
		id, ok := req.ClientMetadata()["installation_id"]
		if !ok || id == "" {
			if !bytes.Equal(kept, body) {
				t.Fatalf("a body without an id was changed: %q became %q", body, kept)
			}
			return
		}
		quoted, _ := json.Marshal(id)
		if bytes.Contains(kept, quoted) {
			t.Fatalf("the id %s is still in %q", quoted, kept)
		}
		if after, err := responses.ParseRequest(kept); err == nil && after.ClientMetadata()["installation_id"] == id {
			t.Fatalf("the id %q is still the installation id in %q", id, kept)
		}
	})
}

// FuzzToLocal holds the adaptation of a request for LM Studio to its
// promises, whatever the request: it never panics, and what it sends is a
// JSON object naming the local model, with no client_metadata and no
// custom tool left in it.
func FuzzToLocal(f *testing.F) {
	for _, seed := range []string{
		turn,
		`{"input":[{"type":"custom_tool_call","call_id":"c","name":"p","input":"x"},{"type":"custom_tool_call_output","call_id":"c","output":"ok"}],"tools":[{"type":"custom","name":"p","format":{"type":"grammar","syntax":"lark","definition":"start: x"}}]}`,
		`{"tools":[{"type":"web_search"},{"type":"namespace","name":"n"}],"tool_choice":{"type":"custom","name":"p"}}`,
		`{"input":"plain","tools":null}`,
		`{"tools":"no"}`,
		`[]`,
		`not json`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		sent, _, err := toLocal(body, "local/model")
		if err != nil {
			return
		}
		var got struct {
			Model          string          `json:"model"`
			ClientMetadata json.RawMessage `json:"client_metadata"`
			Tools          []struct {
				Type string `json:"type"`
			} `json:"tools"`
		}
		if err := json.Unmarshal(sent, &got); err != nil {
			t.Fatalf("sent %q, not JSON: %v", sent, err)
		}
		if got.Model != "local/model" || got.ClientMetadata != nil {
			t.Fatalf("sent %s", sent)
		}
		for _, tool := range got.Tools {
			if tool.Type != "function" {
				t.Fatalf("sent a %s tool: %s", tool.Type, sent)
			}
		}
	})
}

// FuzzFromLocalIgnoresHowTheStreamIsCut holds the rewriting of LM
// Studio's stream to two promises, whatever it sends and however it
// arrives: the same bytes come out whether it is read whole or a few
// bytes at a time, and a stream with no function call comes out as it
// went in.
func FuzzFromLocalIgnoresHowTheStreamIsCut(f *testing.F) {
	for _, seed := range []string{
		localCall,
		events,
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"function_call\",\"name\":\"apply_patch\",\"arguments\":\"plain\"}}\r\n\r\n",
		"data: {\"item\":{\"type\":\"function_call\",\"name\":\"apply_patch\"}} trailing\n",
		"data:{\"response\":{\"output\":[{\"type\":\"function_call\",\"name\":\"apply_patch\",\"arguments\":\"{\\\"input\\\":7}\"}]}}",
		"",
	} {
		f.Add([]byte(seed), uint8(3))
	}
	f.Fuzz(func(t *testing.T, stream []byte, size uint8) {
		read := func(step int) []byte {
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(bytes.NewReader(stream))}
			if err := fromLocal(resp, map[string]bool{"apply_patch": true}); err != nil {
				t.Fatal(err)
			}
			var out []byte
			buf := make([]byte, step)
			for {
				n, err := resp.Body.Read(buf)
				out = append(out, buf[:n]...)
				if err != nil {
					return out
				}
			}
		}
		whole := read(1 << 16)
		if cut := read(int(size%16) + 1); !bytes.Equal(whole, cut) {
			t.Fatalf("read whole:\n%q\nread in pieces of %d:\n%q", whole, size%16+1, cut)
		}
		if !bytes.Contains(stream, []byte(`"function_call"`)) && !bytes.Equal(whole, stream) {
			t.Fatalf("a stream with no function call was changed:\n%q\n%q", stream, whole)
		}
	})
}
