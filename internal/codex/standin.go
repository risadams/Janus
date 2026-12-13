package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/risadams/janus/internal/backend"
	"github.com/risadams/janus/internal/proxy"
	"github.com/risadams/janus/internal/responses"
	"github.com/risadams/janus/internal/route"
)

// LM Studio stands in for the Codex CLI's upstream through its own
// /v1/responses (#392), which took requests in the shape the CLI sends
// OpenAI (docs/research/codex-cli.md, LM Studio standing in). Two things
// need changing on the way: the model, and the CLI's custom tools, such
// as apply_patch, which take free text rather than JSON and which LM
// Studio drops without an error. Each is sent as a function tool taking
// one string, "input", and the calls come back as the custom tool calls
// the CLI expects. Tools LM Studio is not documented to support are left
// out, and named in the ledger.

// planner is the Codex CLI's turns planned by router's rules for the
// Codex CLI, so that a local model can stand in for up. It is nil when no
// rule names a local model, and every request then streams through as it
// arrived.
func planner(router *route.Router, up backend.Backend) *proxy.BodyPlanner {
	if router == nil || router.Local == nil || !router.StandsInForCodex() {
		return nil
	}
	local := localBackend{router.Local}
	return &proxy.BodyPlanner{
		Applies: func(r *http.Request) bool {
			rest, _ := route.CodexPath(r.URL.Path)
			return r.Method == http.MethodPost && rest == "/responses"
		},
		Plan: func(ctx context.Context, header http.Header, body []byte) (proxy.Plan, *proxy.Refusal) {
			t := route.CodexTurn{Header: header, Upstream: up}
			var req *responses.Request
			if !responses.Opaque(header.Get("Content-Encoding")) {
				req, _ = responses.ParseRequest(body)
			}
			t.Class = route.ClassifyCodex(http.MethodPost, "/responses", header, req)
			if req == nil {
				return router.PlanCodex(ctx, t), nil // nothing to adapt: the upstream or nothing
			}
			t.Model, t.Tokens, t.Tools = req.Model(), route.EstimateTokens(body), len(req.Tools()) > 0
			t.Local = func(m route.LocalModel) (proxy.Plan, error) {
				if _, _, err := toLocal(body, m.ID); err != nil {
					return proxy.Plan{}, err
				}
				var dropped []string
				return proxy.Plan{
					Backend: local,
					Translate: func(body []byte) ([]byte, func(*http.Response) error, error) {
						sent, adapted, err := toLocal(body, m.ID)
						if err != nil {
							return nil, nil, err
						}
						dropped = adapted.dropped
						return sent, func(resp *http.Response) error { return fromLocal(resp, adapted.custom) }, nil
					},
					Report: func() proxy.Translation { return proxy.Translation{Dropped: dropped} },
				}, nil
			}
			return router.PlanCodex(ctx, t), nil
		},
	}
}

// localBackend is LM Studio, answering the Codex CLI at its /v1/responses
// in place of the CLI's upstream.
type localBackend struct{ *backend.Local }

// accountHeaders name the CLI's account or installation. LM Studio has no
// use for them, and local.baseUrl may name another machine.
var accountHeaders = []string{"Chatgpt-Account-Id", "Openai-Organization", "Openai-Project", "X-Codex-Installation-Id"}

// Prepare sends the request to LM Studio's /v1/responses, whichever of
// Janus's paths the CLI used, without the CLI's credentials (which
// backend.Local strips) or anything naming its account.
func (l localBackend) Prepare(out *http.Request, messages bool) {
	l.Local.Prepare(out, messages)
	for _, h := range accountHeaders {
		out.Header.Del(h)
	}
	out.URL.Path = strings.TrimSuffix(l.URL().Path, "/") + "/v1/responses"
	out.URL.RawPath = ""
}

// adapted is what toLocal changed that the answer needs or the ledger
// keeps.
type adapted struct {
	// custom names the custom tools sent as function tools, whose calls
	// are turned back into custom tool calls.
	custom map[string]bool
	// dropped names the tools left out.
	dropped []string
}

// toLocal rewrites a request from the Codex CLI for model in LM Studio:
// the model named, custom tools and their calls in the history as
// function tools and calls, other tools left out, and client_metadata,
// which holds the CLI's installation id, removed. Everything else is
// sent as it came.
func toLocal(body []byte, model string) ([]byte, adapted, error) {
	var a adapted
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil || top == nil {
		return nil, a, errors.New("the request is not a JSON object")
	}
	// A key that differs from one adapted here only in case means nothing
	// to the API, but some JSON readers, Go's among them, would take it
	// for the key itself, so it is left out.
	for key := range top {
		for _, adapted := range []string{"model", "client_metadata", "tools", "tool_choice", "input"} {
			if key != adapted && strings.EqualFold(key, adapted) {
				delete(top, key)
			}
		}
	}
	top["model"], _ = json.Marshal(model)
	delete(top, "client_metadata")

	if raw, ok := top["tools"]; ok && string(raw) != "null" {
		var tools []map[string]any
		if err := decode(raw, &tools); err != nil {
			return nil, a, fmt.Errorf("its tools could not be read: %w", err)
		}
		kept := make([]map[string]any, 0, len(tools))
		for _, tool := range tools {
			kind, _ := tool["type"].(string)
			name, _ := tool["name"].(string)
			switch kind {
			case "function":
				kept = append(kept, tool)
			case "custom":
				if a.custom == nil {
					a.custom = map[string]bool{}
				}
				a.custom[name] = true
				kept = append(kept, functionFor(tool))
			default:
				a.dropped = append(a.dropped, strings.TrimSpace(kind+" tool "+name))
			}
		}
		top["tools"], _ = marshal(kept)
	}
	if raw, ok := top["tool_choice"]; ok {
		var choice map[string]any
		if json.Unmarshal(raw, &choice) == nil && choice["type"] == "custom" {
			choice["type"] = "function"
			top["tool_choice"], _ = marshal(choice)
		}
	}

	if raw, ok := top["input"]; ok && len(bytes.TrimSpace(raw)) > 0 && bytes.TrimSpace(raw)[0] == '[' {
		var items []map[string]any
		if err := decode(raw, &items); err != nil {
			return nil, a, fmt.Errorf("its input could not be read: %w", err)
		}
		for i, item := range items {
			switch item["type"] {
			case "custom_tool_call":
				input, _ := item["input"].(string)
				arguments, _ := marshal(map[string]string{"input": input})
				items[i] = map[string]any{"type": "function_call", "call_id": item["call_id"], "name": item["name"], "arguments": string(arguments)}
			case "custom_tool_call_output":
				items[i] = map[string]any{"type": "function_call_output", "call_id": item["call_id"], "output": item["output"]}
			}
		}
		top["input"], _ = marshal(items)
	}
	sent, err := marshal(top)
	return sent, a, err
}

// functionFor is a custom tool as a function tool taking its free text
// as one string. A grammar the text must follow goes in the description,
// for the model to read, since a function tool has nowhere else for it.
func functionFor(tool map[string]any) map[string]any {
	description, _ := tool["description"].(string)
	if format, ok := tool["format"].(map[string]any); ok && format["type"] == "grammar" {
		if definition, _ := format["definition"].(string); definition != "" {
			syntax, _ := format["syntax"].(string)
			description = strings.TrimSpace(description + "\n\nThe input must follow this " + syntax + " grammar:\n" + definition)
		}
	}
	return map[string]any{
		"type":        "function",
		"name":        tool["name"],
		"description": description,
		"strict":      false,
		"parameters": map[string]any{
			"type":                 "object",
			"properties":           map[string]any{"input": map[string]any{"type": "string", "description": "The tool's input, as free text."}},
			"required":             []string{"input"},
			"additionalProperties": false,
		},
	}
}

// maxLocalJSON bounds a whole answer read to be rewritten. An answer to
// one turn is far below it.
const maxLocalJSON = 32 << 20

// fromLocal turns the calls of custom tools sent as function tools back
// into custom tool calls in LM Studio's answer, as it streams. The CLI
// takes a call from the item in response.output_item.added and .done, and
// ignores the response.function_call_arguments events
// (codex-api/src/sse/responses.rs at the spike's commit), so the items
// are rewritten and those events left as they are. An error answer is
// passed on untouched.
func fromLocal(resp *http.Response, custom map[string]bool) error {
	if len(custom) == 0 || resp.StatusCode != http.StatusOK {
		return nil
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		resp.Body = &itemRewriter{src: bufio.NewReader(resp.Body), body: resp.Body, custom: custom}
		resp.Header.Del("Content-Length")
		resp.ContentLength = -1
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxLocalJSON+1))
	_ = resp.Body.Close() // read as far as it will be
	if err != nil {
		return err
	}
	if len(data) <= maxLocalJSON {
		if out, ok := rewriteItems(data, custom); ok {
			data = out
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	resp.ContentLength = int64(len(data))
	resp.Header.Set("Content-Length", strconv.Itoa(len(data)))
	return nil
}

// itemRewriter rewrites a Responses stream line by line.
type itemRewriter struct {
	src     *bufio.Reader
	body    io.Closer
	custom  map[string]bool
	pending []byte
	err     error
}

func (r *itemRewriter) Read(p []byte) (int, error) {
	for len(r.pending) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		line, err := r.src.ReadBytes('\n')
		r.pending, r.err = r.rewriteLine(line), err
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

func (r *itemRewriter) Close() error { return r.body.Close() }

// rewriteLine rewrites the custom tool calls in one data: line, keeping
// the line's own prefix and ending. Any other line is passed as it is.
func (r *itemRewriter) rewriteLine(line []byte) []byte {
	payload, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok || !bytes.Contains(payload, []byte(`"function_call"`)) {
		return line
	}
	body := bytes.TrimRight(payload, "\r\n")
	ending := payload[len(body):]
	trimmed := bytes.TrimLeft(body, " ")
	lead := body[:len(body)-len(trimmed)]
	rewritten, ok := rewriteItems(trimmed, r.custom)
	if !ok {
		return line
	}
	out := append([]byte("data:"), lead...)
	out = append(out, rewritten...)
	return append(out, ending...)
}

// rewriteItems turns the custom tools' function calls in one event, or
// one whole response, into custom tool calls: in its item, its output,
// and its response's output. It reports false if there were none.
func rewriteItems(data []byte, custom map[string]bool) ([]byte, bool) {
	var v map[string]any
	if decode(data, &v) != nil {
		return nil, false
	}
	changed := customCall(v["item"], custom)
	outputs := []any{v["output"]}
	if resp, ok := v["response"].(map[string]any); ok {
		outputs = append(outputs, resp["output"])
	}
	for _, output := range outputs {
		items, _ := output.([]any)
		for _, item := range items {
			changed = customCall(item, custom) || changed
		}
	}
	if !changed {
		return nil, false
	}
	out, err := marshal(v)
	return out, err == nil
}

// customCall turns one item, if it is a function call of a custom tool,
// into the custom tool call it stands for, its input the "input" argument
// or, if the model wrote something else, the arguments as they are.
func customCall(item any, custom map[string]bool) bool {
	m, ok := item.(map[string]any)
	if !ok || m["type"] != "function_call" {
		return false
	}
	if name, _ := m["name"].(string); !custom[name] {
		return false
	}
	arguments, _ := m["arguments"].(string)
	input := arguments
	var args struct {
		Input *string `json:"input"`
	}
	if json.Unmarshal([]byte(arguments), &args) == nil && args.Input != nil {
		input = *args.Input
	}
	m["type"], m["input"] = "custom_tool_call", input
	delete(m, "arguments")
	return true
}

// decode reads JSON keeping numbers as they were written.
func decode(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("data after the JSON value")
	}
	return nil
}

// marshal writes JSON as the API does, without escaping <, >, and &,
// which code is full of.
func marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
