package responses

import (
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/risadams/janus/internal/openai/openaitest"
)

// answer asks the fake OpenAI for reply and returns the body and its
// content type.
func answer(t *testing.T, reply openaitest.Reply, stream bool) ([]byte, string) {
	t.Helper()
	srv := openaitest.New(t, reply)
	body := `{"model":"gpt-6.1-sol","input":[],"store":false,"stream":` + map[bool]string{true: "true", false: "false"}[stream] + `}`
	resp, err := http.Post(srv.URL+"/v1/responses", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil && !reply.Break {
		t.Fatal(err)
	}
	return data, resp.Header.Get("Content-Type")
}

func observe(body []byte, contentType string) Summary {
	o := NewObserver(contentType)
	_, _ = o.Write(body)
	return o.Summary()
}

var turn = openaitest.Reply{
	Output: []openaitest.Item{
		openaitest.Reasoning{Summary: "Looking.", Encrypted: "gAAAA"},
		openaitest.Text{Text: "I'll list it."},
		openaitest.Call{CallID: "call_1", Name: "shell", Arguments: `{"command":["ls"]}`},
	},
	Usage: openaitest.Usage{Input: 1200, Cached: 1000, Write30m: 100, Output: 50, Reasoning: 20},
}

func TestAStreamIsSummarisedAsItGoesPast(t *testing.T) {
	for _, omit := range []bool{false, true} {
		reply := turn
		srv := openaitest.New(t, reply)
		srv.OmitEventLines = omit
		resp, err := http.Post(srv.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"gpt-6.1-sol","input":[],"stream":true}`))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		s := observe(body, resp.Header.Get("Content-Type"))
		if !s.Complete || s.Status != "completed" || s.Error != nil || s.Malformed != 0 {
			t.Errorf("event lines left out %v: %+v", omit, s)
		}
		if !reflect.DeepEqual(s.Items, []string{"reasoning", "message", "function_call"}) || !reflect.DeepEqual(s.Tools, []string{"shell"}) {
			t.Errorf("items %v, tools %v", s.Items, s.Tools)
		}
		want := Usage{Input: 1200, Cached: 1000, CacheWrite: 100, CacheWrite30m: 100, Output: 50, Reasoning: 20}
		if s.Usage != want || s.Model != "gpt-6.1-sol" || !strings.HasPrefix(s.ID, "resp_") {
			t.Errorf("usage %+v, model %q, id %q", s.Usage, s.Model, s.ID)
		}
	}
}

func TestAWholeAnswerIsSummarisedToo(t *testing.T) {
	body, contentType := answer(t, turn, false)
	s := observe(body, contentType)
	if !s.Complete || s.Status != "completed" || len(s.Items) != 3 || s.Tools[0] != "shell" || s.Usage.Output != 50 {
		t.Errorf("%+v", s)
	}
}

func TestHowAnAnswerEndedIsKept(t *testing.T) {
	incomplete, ct := answer(t, openaitest.Reply{Output: []openaitest.Item{openaitest.Text{Text: "Part"}}, Status: "incomplete", Reason: "max_output_tokens"}, true)
	if s := observe(incomplete, ct); !s.Complete || s.Status != "incomplete" || s.IncompleteReason != "max_output_tokens" {
		t.Errorf("incomplete: %+v", s)
	}
	failed, ct := answer(t, openaitest.Reply{Status: "failed", Reason: "server_error", Message: "boom"}, true)
	if s := observe(failed, ct); !s.Complete || s.Status != "failed" || s.Error == nil || s.Error.Code != "server_error" {
		t.Errorf("failed: %+v", s)
	}
	broken, ct := answer(t, openaitest.Reply{Output: []openaitest.Item{openaitest.Text{Text: "Hal"}}, StreamError: &openaitest.StreamError{Code: "rate_limit_exceeded", Message: "slow down"}}, true)
	if s := observe(broken, ct); s.Complete || s.Error == nil || s.Error.Code != "rate_limit_exceeded" || s.Error.Message != "slow down" {
		t.Errorf("error event: %+v", s)
	}
	cut, ct := answer(t, openaitest.Reply{Output: []openaitest.Item{openaitest.Text{Text: "Hal"}}, Break: true}, true)
	if s := observe(cut, ct); s.Complete || s.Error != nil {
		t.Errorf("cut short: %+v", s)
	}
	refused, ct := answer(t, openaitest.Fail(http.StatusTooManyRequests, "requests", "rate_limit_exceeded", "Rate limit reached"), false)
	if s := observe(refused, ct); s.Error == nil || s.Error.Code != "rate_limit_exceeded" {
		t.Errorf("HTTP error: %+v", s)
	}
}

func TestTheCodexBackendsOwnEventsAreKept(t *testing.T) {
	// Hand-built: the Codex backend's events are not in OpenAI's reference
	// (docs/research/codex-cli.md, Headers and Decision).
	stream := "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_9\",\"model\":\"gpt-6.1-sol\"}}\n\n" +
		"data: {\"type\":\"response.metadata\",\"metadata\":{\"turn\":1}}\n\n" +
		"data: {\"type\":\"codex.rate_limits\",\"primary\":{\"used_percent\":42}}\n\n" +
		": keep-alive\n\n" +
		"data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"custom_tool_call\",\"name\":\"apply_patch\"}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_9\",\"status\":\"completed\",\"usage\":{\"input_tokens\":9,\"output_tokens\":1}}}\n\n"
	s := observe([]byte(stream), "text/event-stream; charset=utf-8")
	if !s.Complete || string(s.Metadata) != `{"type":"response.metadata","metadata":{"turn":1}}` || !strings.Contains(string(s.RateLimits), `"used_percent":42`) {
		t.Errorf("%+v", s)
	}
	if !reflect.DeepEqual(s.Tools, []string{"apply_patch"}) {
		t.Errorf("tools %v", s.Tools)
	}
}

func TestEventsThatDoNotParseAreCountedAndSkipped(t *testing.T) {
	s := observe([]byte("data: {not json\n\ndata: [DONE]\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"), "text/event-stream")
	if s.Malformed != 1 || !s.Complete {
		t.Errorf("%+v", s)
	}
}
