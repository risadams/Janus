// Package responses holds the OpenAI Responses API wire types as the Codex
// CLI sends and receives them: request bodies, output items, usage, and
// stream events (#387). It reads traffic without changing it, so that Janus
// can classify, guard, and count the Codex CLI's requests while relaying
// them byte for byte (docs/research/codex-cli.md).
//
// The OpenAI backend, which translates Claude Code's requests into this
// API, shares its usage accounting with it (package openai).
package responses

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Request is a Responses API request body. It is read-only: Bytes is
// always the body as it arrived, and the accessors read what Janus needs
// from it.
type Request struct {
	raw    []byte
	fields map[string]json.RawMessage

	model              string
	stream             bool
	store              *bool
	instructions       string
	input              []Item
	tools              []Tool
	previousResponseID string
	promptCacheKey     string
	clientMetadata     map[string]string
}

// ParseRequest reads a Responses request body. An error means Janus does
// not understand the body well enough to act on it; the caller decides
// whether to relay it unread or refuse it, as the guard does when it is on.
func ParseRequest(data []byte) (*Request, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var fields map[string]json.RawMessage
	if err := dec.Decode(&fields); err != nil {
		return nil, fmt.Errorf("request: %w", err)
	}
	if fields == nil {
		return nil, errors.New("request: expected a JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("request: unexpected data after the JSON object")
	}
	r := &Request{raw: data, fields: fields}
	for key, val := range fields {
		var err error
		switch key {
		case "model":
			err = json.Unmarshal(val, &r.model)
		case "stream":
			err = json.Unmarshal(val, &r.stream)
		case "store":
			err = json.Unmarshal(val, &r.store)
		case "instructions":
			err = json.Unmarshal(val, &r.instructions)
		case "input":
			r.input, err = parseInput(val)
		case "tools":
			r.tools, err = parseTools(val)
		case "previous_response_id":
			err = json.Unmarshal(val, &r.previousResponseID)
		case "prompt_cache_key":
			err = json.Unmarshal(val, &r.promptCacheKey)
		case "client_metadata":
			err = json.Unmarshal(val, &r.clientMetadata)
		}
		if err != nil {
			return nil, fmt.Errorf("request.%s: %w", key, err)
		}
	}
	return r, nil
}

// Bytes is the request body exactly as it arrived.
func (r *Request) Bytes() []byte { return r.raw }

// Model is the model asked for.
func (r *Request) Model() string { return r.model }

// Stream reports whether the answer is to be streamed.
func (r *Request) Stream() bool { return r.stream }

// Store reports the request's store setting. OpenAI's default, when it is
// left out, is true: the response is kept for at least 30 days.
func (r *Request) Store() (store, set bool) {
	if r.store == nil {
		return true, false
	}
	return *r.store, true
}

// Instructions is the system prompt the Codex CLI sends as instructions.
func (r *Request) Instructions() string { return r.instructions }

// Input is the conversation, item by item. An input given as a single
// string is one user message.
func (r *Request) Input() []Item { return r.input }

// Tools is the tools array, in order.
func (r *Request) Tools() []Tool { return r.tools }

// PreviousResponseID is set when the request continues one OpenAI stored,
// rather than carrying the whole history. Over HTTP the Codex CLI never
// sets it.
func (r *Request) PreviousResponseID() string { return r.previousResponseID }

// PromptCacheKey is the key OpenAI's prompt cache groups requests by.
func (r *Request) PromptCacheKey() string { return r.promptCacheKey }

// ClientMetadata is the request's client_metadata, string to string. It
// holds the Codex CLI's installation id, which must be kept out of the
// ledger and captures (#388).
func (r *Request) ClientMetadata() map[string]string { return r.clientMetadata }

// Field returns any top-level field as raw JSON, for fields that have no
// accessor (reasoning, include, text, and whatever comes next).
func (r *Request) Field(name string) (json.RawMessage, bool) {
	v, ok := r.fields[name]
	return v, ok
}

// TurnMetadataKey is the client_metadata entry in which the Codex CLI
// describes each request (core/src/responses_metadata.rs).
const TurnMetadataKey = "x-codex-turn-metadata"

// RequestKind is the Codex CLI's own word for what a request is: "turn",
// "prewarm", "compaction", or "memory", from the request_kind of its turn
// metadata. It is empty when the request has none, or it does not parse.
func (r *Request) RequestKind() string {
	blob, ok := r.clientMetadata[TurnMetadataKey]
	if !ok {
		return ""
	}
	var m struct {
		RequestKind string `json:"request_kind"`
	}
	if json.Unmarshal([]byte(blob), &m) != nil {
		return ""
	}
	return m.RequestKind
}

// Item is one entry of a request's input: a message, a function call or
// its output, a reasoning item, or any other kind, carried as it came.
type Item struct {
	// Type is the item's type. A message written in the short form, with a
	// role and no type, has Type "message".
	Type string
	// Role is a message's role: user, assistant, system, or developer.
	Role string
	raw  json.RawMessage
}

// Raw is the item exactly as it arrived. For an input given as a string,
// it is that string.
func (it Item) Raw() json.RawMessage { return it.raw }

// Decode unmarshals the item into v.
func (it Item) Decode(v any) error { return json.Unmarshal(it.raw, v) }

// Text is the text a message carries, its parts joined by newlines: a
// string content, or the text of its input_text, output_text, and text
// parts. Other items, and parts that are not text, give nothing.
func (it Item) Text() string {
	if it.Type != "message" {
		return ""
	}
	var s string
	if json.Unmarshal(it.raw, &s) == nil {
		return s // an input given as one string
	}
	var m struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(it.raw, &m) != nil || len(m.Content) == 0 {
		return ""
	}
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(m.Content, &parts) != nil {
		return ""
	}
	var texts []string
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text":
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func parseInput(data json.RawMessage) ([]Item, error) {
	var s string
	if json.Unmarshal(data, &s) == nil {
		return []Item{{Type: "message", Role: "user", raw: data}}, nil
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(raws))
	for i, raw := range raws {
		var head struct {
			Type string `json:"type"`
			Role string `json:"role"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			return nil, fmt.Errorf("[%d]: %w", i, err)
		}
		if head.Type == "" {
			if head.Role == "" {
				return nil, fmt.Errorf("[%d]: an item with neither a type nor a role", i)
			}
			head.Type = "message"
		}
		items = append(items, Item{Type: head.Type, Role: head.Role, raw: raw})
	}
	return items, nil
}

// Tool is one entry of the tools array: a function, a custom (freeform)
// tool, or a built-in such as web_search, carried as it came.
type Tool struct {
	// Type is the tool's type: function, custom, web_search, and so on.
	Type string
	// Name is a function's or custom tool's name; built-in tools have none.
	Name string
	raw  json.RawMessage
}

// Raw is the tool exactly as it arrived.
func (t Tool) Raw() json.RawMessage { return t.raw }

func parseTools(data json.RawMessage) ([]Tool, error) {
	var raws []json.RawMessage
	if err := json.Unmarshal(data, &raws); err != nil {
		return nil, err
	}
	tools := make([]Tool, 0, len(raws))
	for i, raw := range raws {
		var head struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			return nil, fmt.Errorf("[%d]: %w", i, err)
		}
		tools = append(tools, Tool{Type: head.Type, Name: head.Name, raw: raw})
	}
	return tools, nil
}

// Opaque reports whether a body with this Content-Encoding cannot be read:
// any encoding but identity. The Codex CLI compresses request bodies with
// zstd under a ChatGPT sign-in, and the standard library has no zstd
// decoder, so such a body is relayed unread, or refused when the guard
// needs to read it (docs/research/codex-cli.md, Decision).
func Opaque(contentEncoding string) bool {
	e := strings.TrimSpace(strings.ToLower(contentEncoding))
	return e != "" && e != "identity"
}
