package responses

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Usage is OpenAI's count for one response. Input includes the tokens read
// from and written to the prompt cache, and Output includes reasoning.
type Usage struct {
	Input, Cached, CacheWrite, CacheWrite30m, CacheWrite12h int
	Output, Reasoning                                       int
}

// WireUsage is a response's usage object as it appears on the wire.
type WireUsage struct {
	InputTokens        int `json:"input_tokens"`
	InputTokensDetails struct {
		CachedTokens            int `json:"cached_tokens"`
		CacheWriteTokens        int `json:"cache_write_tokens"`
		CacheWriteTokensDetails struct {
			TTL30m int `json:"ttl_30m_tokens"`
			TTL12h int `json:"ttl_12h_tokens"`
		} `json:"cache_write_tokens_details"`
	} `json:"input_tokens_details"`
	OutputTokens        int `json:"output_tokens"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

// Usage is the count the wire object gives; a nil one counts nothing.
func (u *WireUsage) Usage() Usage {
	if u == nil {
		return Usage{}
	}
	d := u.InputTokensDetails
	return Usage{
		Input: u.InputTokens, Cached: d.CachedTokens, CacheWrite: d.CacheWriteTokens,
		CacheWrite30m: d.CacheWriteTokensDetails.TTL30m, CacheWrite12h: d.CacheWriteTokensDetails.TTL12h,
		Output: u.OutputTokens, Reasoning: u.OutputTokensDetails.ReasoningTokens,
	}
}

// APIError is the error object OpenAI returns, in a failed response, an
// error event, or an HTTP error's body.
type APIError struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Summary is what Janus learns from a Responses answer by watching it go
// past: enough for the ledger and the console, without holding the answer.
type Summary struct {
	ID    string
	Model string
	// Status is how the response ended: completed, incomplete, or failed.
	// IncompleteReason says why one was incomplete, such as
	// max_output_tokens.
	Status           string
	IncompleteReason string
	// Items lists the type of each output item in order, for example
	// ["reasoning", "message", "function_call"].
	Items []string
	// Tools lists the name of each function or custom tool the model
	// called, in order.
	Tools []string
	Usage Usage
	// Error is set when the response failed, or the stream carried an
	// error event, or the whole body was an error.
	Error *APIError
	// Complete means the response ended as the protocol says: a stream
	// reached response.completed, response.incomplete, or response.failed,
	// or a JSON body parsed. A stream cut off is not complete.
	Complete bool
	// Malformed counts stream events that could not be read. They are
	// skipped, not fatal: the answer is relayed either way.
	Malformed int
	// Metadata is the payload of the stream's response.metadata event, as
	// it came, if there was one.
	Metadata json.RawMessage
	// RateLimits is the latest codex.rate_limits event, as it came: the
	// Codex backend's usage limits, which #382 and #392 read.
	RateLimits json.RawMessage
}

// wireResponse is a response object: a whole answer's body, and the
// payload of the events that start and end a stream.
type wireResponse struct {
	ID                string     `json:"id"`
	Model             string     `json:"model"`
	Status            string     `json:"status"`
	Output            []wireItem `json:"output"`
	Usage             *WireUsage `json:"usage"`
	Error             *APIError  `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

type wireItem struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// Observer watches a Responses answer and builds a Summary. Write the body
// to it as the body is relayed; it never fails and never holds more than
// one stream event, or one JSON body up to a limit.
//
// It reads both forms of answer, a server-sent event stream and a single
// JSON document, telling them apart by the content type.
type Observer struct {
	sse     bool
	buf     []byte
	dropped bool // the buffer overflowed and the rest was discarded
	summary Summary

	event string // the SSE event name being assembled
	data  []byte // the SSE data lines being assembled
}

// maxBuffered bounds what an Observer keeps: the longest stream line, or
// the largest JSON body, it will try to read. Past it the answer is still
// relayed; Janus just stops learning from it.
const maxBuffered = 16 << 20

// NewObserver returns an Observer for an answer with the given
// Content-Type.
func NewObserver(contentType string) *Observer {
	return &Observer{sse: strings.HasPrefix(strings.TrimSpace(strings.ToLower(contentType)), "text/event-stream")}
}

// Write feeds the next piece of the body. It always accepts all of it.
func (o *Observer) Write(p []byte) (int, error) {
	if o.dropped {
		return len(p), nil
	}
	o.buf = append(o.buf, p...)
	if o.sse {
		o.drainLines()
	}
	if len(o.buf) > maxBuffered {
		o.buf, o.dropped = nil, true
	}
	return len(p), nil
}

// Summary reports what has been seen. Call it once the body has ended; of
// a JSON answer nothing is known before then.
func (o *Observer) Summary() Summary {
	if !o.sse && !o.dropped && len(o.buf) > 0 {
		o.readJSONBody()
		o.buf = nil
	}
	return o.summary
}

func (o *Observer) readJSONBody() {
	var body struct {
		wireResponse
		Object string `json:"object"`
	}
	if err := json.Unmarshal(o.buf, &body); err != nil {
		o.summary.Malformed++
		return
	}
	o.summary.Complete = true
	if body.Object != "response" && body.Error != nil {
		o.summary.Error = body.Error // an HTTP error's body
		return
	}
	o.response(&body.wireResponse)
	for _, it := range body.Output {
		o.item(it)
	}
}

// response takes what a response object says about how the answer ended.
func (o *Observer) response(r *wireResponse) {
	if r == nil {
		return
	}
	if r.ID != "" {
		o.summary.ID = r.ID
	}
	if r.Model != "" {
		o.summary.Model = r.Model
	}
	if r.Status != "" {
		o.summary.Status = r.Status
	}
	if r.IncompleteDetails != nil {
		o.summary.IncompleteReason = r.IncompleteDetails.Reason
	}
	if r.Usage != nil {
		o.summary.Usage = r.Usage.Usage()
	}
	if r.Error != nil {
		o.summary.Error = r.Error
	}
}

func (o *Observer) item(it wireItem) {
	o.summary.Items = append(o.summary.Items, it.Type)
	switch it.Type {
	case "function_call", "custom_tool_call":
		o.summary.Tools = append(o.summary.Tools, it.Name)
	}
}

// drainLines consumes every complete line in the buffer. A partial line at
// the end stays for the next Write.
func (o *Observer) drainLines() {
	for {
		i := bytes.IndexByte(o.buf, '\n')
		if i < 0 {
			return
		}
		o.line(bytes.TrimSuffix(o.buf[:i], []byte("\r")))
		o.buf = o.buf[i+1:]
	}
}

// line handles one line of the event stream format: field lines build up
// an event, and a blank line dispatches it.
func (o *Observer) line(line []byte) {
	switch {
	case len(line) == 0:
		if o.data != nil {
			o.dispatch()
		}
		o.event, o.data = "", nil
	case line[0] == ':':
		// A comment, used as a keep-alive.
	default:
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			o.event = string(value)
		case "data":
			if o.data != nil {
				o.data = append(o.data, '\n')
			}
			o.data = append(o.data, value...)
		}
	}
}

func (o *Observer) dispatch() {
	if string(o.data) == "[DONE]" {
		return // a sentinel some servers send; OpenAI's docs do not
	}
	var ev struct {
		Type     string        `json:"type"`
		Response *wireResponse `json:"response"`
		Item     *wireItem     `json:"item"`
		APIError
	}
	if err := json.Unmarshal(o.data, &ev); err != nil {
		o.summary.Malformed++
		return
	}
	// The type inside the data is what OpenAI documents; the event: line,
	// if any, is only a fallback (docs/research/openai.md, Response stream).
	kind := ev.Type
	if kind == "" {
		kind = o.event
	}
	switch kind {
	case "response.created", "response.in_progress":
		o.response(ev.Response)
	case "response.output_item.added":
		if ev.Item != nil {
			o.item(*ev.Item)
		}
	case "response.completed", "response.incomplete", "response.failed":
		o.response(ev.Response)
		o.summary.Complete = true
	case "error":
		e := ev.APIError // its code and message; the event's type is "error"
		o.summary.Error = &e
	case "response.metadata":
		o.summary.Metadata = append(json.RawMessage(nil), o.data...)
	case "codex.rate_limits":
		o.summary.RateLimits = append(json.RawMessage(nil), o.data...)
	}
}
