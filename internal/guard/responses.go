package guard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// RedactResponses replaces the secrets in a request body from the Codex
// CLI: a Responses request, or any other JSON it sends, such as a memory
// summary's traces (#390). It fails closed as Redact does. An empty body
// carries nothing to check and is returned as it is.
func (r *Redactor) RedactResponses(body []byte) (*Redaction, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return &Redaction{Body: body}, nil
	}
	return r.redact(body, responsesTexts)
}

// ScanResponses is ScanRequest for a request body from the Codex CLI. An
// error means the body could not be read, so nothing is known about it.
func (d *Detector) ScanResponses(body []byte) (Report, error) {
	var f found
	if len(bytes.TrimSpace(body)) == 0 {
		return Report{Kinds: map[string]int{}}, nil
	}
	err := d.scanTexts(body, responsesTexts, &f)
	return f.report, err
}

// maxDepth is how deeply nested a request may be. A deeper one is refused
// rather than read in part: the guard does not send what it has not read.
const maxDepth = 64

// responsesTexts is texts for the Codex CLI's JSON bodies. Rather than
// list the fields that carry the user's text, which a new item type would
// slip past, it reads every string in the body, each with its key before
// it, as stringsIn does for tool arguments. It leaves out only what is
// opaque by design and never the user's: an item's own ids, OpenAI's
// encrypted reasoning, images and files, and the CLI's client metadata
// and cache key. A function call's arguments are a JSON document inside a
// string, so they are read as one, key by key.
func responsesTexts(body []byte, visit func(where, text string)) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("the body has data after its JSON")
	}
	top, ok := v.(map[string]any)
	if !ok {
		return errors.New("the body is not a JSON object")
	}
	for _, key := range sortedKeys(top) {
		if opaqueTop[key] {
			continue
		}
		items, isList := top[key].([]any)
		if key != "input" || !isList {
			var text strings.Builder
			if err := writeStrings(key, top[key], &text, 1); err != nil {
				return err
			}
			if text.Len() > 0 {
				visit(key, text.String())
			}
			continue
		}
		for i, item := range items {
			var text strings.Builder
			if err := writeItem(item, &text); err != nil {
				return err
			}
			if text.Len() > 0 {
				visit(fmt.Sprintf("input[%d] %s", i, itemKind(item)), text.String())
			}
		}
	}
	return nil
}

// opaqueTop are a request's own fields that never hold the user's text.
var opaqueTop = map[string]bool{
	"client_metadata":      true, // the CLI's installation and turn ids
	"prompt_cache_key":     true,
	"previous_response_id": true,
}

// opaqueInItem are an input item's own fields that never hold the user's
// text: ids, and OpenAI's encrypted reasoning, which is random by design.
var opaqueInItem = map[string]bool{
	"id":                true,
	"call_id":           true,
	"encrypted_content": true,
}

// binaryParts are content parts that are not text.
var binaryParts = map[string]bool{"input_image": true, "input_file": true, "input_audio": true}

func itemKind(item any) string {
	m, _ := item.(map[string]any)
	if t, _ := m["type"].(string); t != "" {
		return t
	}
	if role, _ := m["role"].(string); role != "" {
		return role
	}
	return "item"
}

// writeItem writes the strings of one input item, leaving out its own
// opaque fields.
func writeItem(item any, out *strings.Builder) error {
	m, ok := item.(map[string]any)
	if !ok {
		return writeStrings("", item, out, 1)
	}
	for _, key := range sortedKeys(m) {
		if opaqueInItem[key] {
			continue
		}
		if err := writeStrings(key, m[key], out, 2); err != nil {
			return err
		}
	}
	return nil
}

// writeStrings writes every string inside v to out, one per line, with
// its key before it.
func writeStrings(key string, v any, out *strings.Builder, depth int) error {
	if depth > maxDepth {
		return fmt.Errorf("the body is nested more than %d deep", maxDepth)
	}
	switch x := v.(type) {
	case string:
		if key == "arguments" {
			var args any
			if json.Unmarshal([]byte(x), &args) == nil {
				if _, isString := args.(string); !isString {
					return writeStrings("", args, out, depth+1)
				}
			}
		}
		if key != "" {
			out.WriteString(key)
			out.WriteString(": ")
		}
		out.WriteString(x)
		out.WriteString("\n")
	case json.Number:
		// A number is not text, though a long one could be a secret's
		// digits; the detector has no number formats, so it is skipped.
	case []any:
		for _, item := range x {
			if err := writeStrings(key, item, out, depth+1); err != nil {
				return err
			}
		}
	case map[string]any:
		if t, _ := x["type"].(string); binaryParts[t] {
			return nil
		}
		for _, k := range sortedKeys(x) {
			if err := writeStrings(k, x[k], out, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// prose are the kinds of output item that are read rather than run. A
// placeholder Janus cannot restore is left in these as the model wrote
// it; in any other item, a tool call, it stops the answer.
var prose = map[string]bool{"message": true, "reasoning": true}

// RestoreResponsesJSON puts secrets back into a Responses answer that was
// not streamed, or any other JSON body the Codex CLI is answered with.
func (rd *Redaction) RestoreResponsesJSON(body []byte) (out []byte, restored int, err error) {
	if err := rd.checkTools(toolsInResponse(body)); err != nil {
		return nil, 0, err
	}
	out, restored = rd.restoreTree(body)
	return out, restored, nil
}

// restoreTree puts secrets back into a JSON document string by string. A
// placeholder can sit at two depths in the Codex CLI's answers: in an
// ordinary string, and inside a call's arguments, which are a JSON
// document in a string, where the secret must be escaped once more. So
// the document is read, each string restored for where it sits, and
// written again. A document that does not read is restored as text, one
// level deep. Placeholders Janus cannot restore are left as they are;
// checkTools has already stopped those that matter.
func (rd *Redaction) restoreTree(doc []byte) ([]byte, int) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		text, n, _ := rd.restoreIn(string(doc), jsonEscape)
		return []byte(text), n
	}
	n := 0
	var walk func(key string, v any) any
	walk = func(key string, v any) any {
		switch x := v.(type) {
		case string:
			escape := func(s string) string { return s }
			if key == "arguments" {
				escape = jsonEscape
			}
			restored, k, _ := rd.restoreIn(x, escape)
			n += k
			return restored
		case []any:
			for i := range x {
				x[i] = walk(key, x[i])
			}
		case map[string]any:
			for k := range x {
				x[k] = walk(k, x[k])
			}
		}
		return v
	}
	v = walk("", v)
	if n == 0 {
		return doc, 0
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v) // what was decoded encodes
	return bytes.TrimRight(b.Bytes(), "\n"), n
}

// toolsInResponse is the output items of a response object that are not
// prose.
func toolsInResponse(body []byte) []json.RawMessage {
	var r struct {
		Output []json.RawMessage `json:"output"`
	}
	if json.Unmarshal(body, &r) != nil {
		return nil
	}
	var tools []json.RawMessage
	for _, item := range r.Output {
		var kind struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(item, &kind) == nil && !prose[kind.Type] {
			tools = append(tools, item)
		}
	}
	return tools
}

// checkTools fails if any of parts refers to a secret in a form Janus
// cannot restore.
func (rd *Redaction) checkTools(parts []json.RawMessage) error {
	for _, part := range parts {
		restored, _, err := rd.restoreIn(string(part), jsonEscape)
		if err != nil || damaged(restored, rd) {
			return ErrUnresolvable
		}
	}
	return nil
}

// ResponsesRestorer wraps a streamed Responses answer and puts secrets
// back as it goes by, as Restorer does for a Messages stream.
//
// Pieces of text, a call's arguments, and a custom tool's input arrive in
// delta events, and a placeholder can be cut between two of them, so each
// stream of deltas has any tail that could begin a placeholder held back
// until the next piece shows whether it does. The events that end an item
// carry its whole text, and the CLI acts on those: they are restored
// whole, and a tool call in one that refers to a secret Janus cannot put
// back stops the answer. Events that cannot involve a placeholder pass
// through as the exact bytes they arrived in.
type ResponsesRestorer struct {
	events
	rd      *Redaction
	pending map[string]*heldDelta // per stream of deltas
	order   []string              // pending's keys, oldest first
	id      string                // the response's id, for an error

	// Restored counts placeholders replaced so far.
	Restored int
	// Err is set if the answer was stopped because the model referred
	// to a secret in a form that could not be restored.
	Err error
}

// heldDelta is the tail held back from one stream of deltas, and the
// last event of that stream, as the shape to release it in.
type heldDelta struct {
	tail string
	name string                     // the event's event: line
	last map[string]json.RawMessage // the last delta event's fields
	tool bool
	json bool // the deltas are pieces of a JSON document
}

// RestoreResponses returns body with secrets put back as it is read.
func (rd *Redaction) RestoreResponses(body io.ReadCloser) *ResponsesRestorer {
	r := &ResponsesRestorer{rd: rd, pending: map[string]*heldDelta{}}
	r.src = body
	return r
}

func (r *ResponsesRestorer) Read(p []byte) (int, error) { return r.read(p, r.handle, r.finish) }

// Outcome is how many placeholders were restored, and why the answer was
// stopped, if it was.
func (r *ResponsesRestorer) Outcome() (int, error) { return r.Restored, r.Err }

// deltaStreams are the delta events Janus restores in, by type: whether
// each is a tool call's, and whether its pieces are JSON text.
var deltaStreams = map[string]struct{ tool, json bool }{
	"response.output_text.delta":             {},
	"response.refusal.delta":                 {},
	"response.reasoning_text.delta":          {},
	"response.reasoning_summary_text.delta":  {},
	"response.function_call_arguments.delta": {tool: true, json: true},
	"response.mcp_call_arguments.delta":      {tool: true, json: true},
	"response.custom_tool_call_input.delta":  {tool: true},
}

func (r *ResponsesRestorer) handle(event []byte) {
	data := dataOf(event)
	mayHold := bytes.Contains(data, []byte(`.delta"`))
	if !mayHold && len(r.pending) == 0 && !bytes.Contains(bytes.ToUpper(data), []byte(placeholderPrefix)) {
		r.out = append(r.out, event...) // the common case: nothing to do
		return
	}
	var ev map[string]json.RawMessage
	var kind string
	if json.Unmarshal(data, &ev) != nil || json.Unmarshal(ev["type"], &kind) != nil {
		r.whole(event, "", data, nil)
		return
	}
	if kind == "response.created" {
		var resp struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(ev["response"], &resp) // an id is only for the error
		r.id = resp.ID
	}
	var piece string
	stream, isDelta := deltaStreams[kind]
	if strings.HasSuffix(kind, ".delta") && json.Unmarshal(ev["delta"], &piece) == nil {
		if !isDelta {
			// A delta Janus does not know: what it carries is unknown,
			// so it is treated as strictly as a tool call's.
			stream = struct{ tool, json bool }{tool: true}
		}
		r.delta(event, kind, ev, piece, stream.tool, stream.json)
		return
	}
	// Anything else ends whatever was held back: a delta stream is over
	// before the event that closes its part, and the rest are not text.
	r.release()
	if !r.stopped {
		r.whole(event, kind, data, ev)
	}
}

// key names the stream of deltas an event belongs to.
func deltaKey(kind string, ev map[string]json.RawMessage) string {
	return kind + "/" + string(ev["item_id"]) + "/" + string(ev["output_index"]) + "/" +
		string(ev["content_index"]) + "/" + string(ev["summary_index"])
}

func (r *ResponsesRestorer) delta(event []byte, kind string, ev map[string]json.RawMessage, piece string, tool, isJSON bool) {
	key := deltaKey(kind, ev)
	h := r.pending[key]
	if h == nil {
		h = &heldDelta{tool: tool, json: isJSON}
		r.pending[key] = h
		r.order = append(r.order, key)
	}
	h.name, h.last = eventName(event), ev
	work := h.tail + piece
	hold := heldBack(work)
	if h.tail == "" && hold == 0 && !strings.Contains(strings.ToUpper(work), placeholderPrefix) {
		r.out = append(r.out, event...)
		return
	}
	h.tail = work[len(work)-hold:]
	r.emitDelta(h, work[:len(work)-hold])
}

// release lets go of every tail held back. Whatever was held never
// became a placeholder: ordinary text that only looked like the start of
// one is released as it is; a cut-off placeholder in a tool call is an
// error.
func (r *ResponsesRestorer) release() {
	for _, key := range r.order {
		if h := r.pending[key]; h != nil && h.tail != "" {
			tail := h.tail
			h.tail = ""
			r.emitDelta(h, tail)
		}
	}
	clear(r.pending)
	r.order = r.order[:0]
}

// emitDelta restores secrets in a piece of a delta stream and writes it as
// an event of that stream.
func (r *ResponsesRestorer) emitDelta(h *heldDelta, piece string) {
	if piece == "" || r.stopped {
		return
	}
	escape := func(s string) string { return s }
	if h.json {
		escape = jsonEscape
	}
	restored, n, err := r.rd.restoreIn(piece, escape)
	if err == nil && damaged(restored, r.rd) {
		err = ErrUnresolvable
	}
	if err != nil && h.tool {
		r.fail(err)
		return
	}
	r.Restored += n
	fields := make(map[string]json.RawMessage, len(h.last))
	for k, v := range h.last {
		fields[k] = v
	}
	fields["delta"] = encodeString(restored)
	writeEvent(&r.out, h.name, encodeObject(fields))
}

// whole restores secrets in an event that is not a delta. A tool call in
// it that refers to a secret Janus cannot restore stops the answer.
func (r *ResponsesRestorer) whole(event []byte, kind string, data []byte, ev map[string]json.RawMessage) {
	if !bytes.Contains(bytes.ToUpper(data), []byte(placeholderPrefix)) {
		r.out = append(r.out, event...)
		return
	}
	if err := r.rd.checkTools(toolsInEvent(kind, data, ev)); err != nil {
		r.fail(err)
		return
	}
	restored, n := r.rd.restoreTree(data)
	if n == 0 {
		r.out = append(r.out, event...)
		return
	}
	r.Restored += n
	writeEvent(&r.out, eventName(event), restored)
}

// toolsInEvent is the parts of an event that are tool calls. An event
// Janus does not know is taken as one whole, to be safe.
func toolsInEvent(kind string, data []byte, ev map[string]json.RawMessage) []json.RawMessage {
	switch kind {
	case "response.output_text.done", "response.refusal.done", "response.reasoning_text.done",
		"response.reasoning_summary_text.done", "response.reasoning_summary_part.added",
		"response.reasoning_summary_part.done", "response.content_part.added", "response.content_part.done":
		return nil
	case "response.output_item.added", "response.output_item.done":
		var item struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(ev["item"], &item) == nil && prose[item.Type] {
			return nil
		}
		return []json.RawMessage{ev["item"]}
	case "response.created", "response.in_progress", "response.completed", "response.incomplete", "response.failed":
		return toolsInResponse(ev["response"])
	}
	return []json.RawMessage{data}
}

// fail stops the answer with an event saying why. What has been sent
// cannot be taken back, but the CLI treats a failed response as a failed
// turn and does not act on it.
func (r *ResponsesRestorer) fail(err error) {
	r.Err = err
	r.stopped = true
	r.in = nil
	failed, _ := json.Marshal(map[string]any{
		"type": "response.failed",
		"response": map[string]any{
			"id": r.id, "object": "response", "status": "failed",
			"error": map[string]string{"code": "server_error", "message": fmt.Sprintf("janus: %v. The turn was stopped so that nothing acts on it; try again.", err)},
		},
	})
	writeEvent(&r.out, "response.failed", failed)
}

// finish runs at the end of the stream: a tail still held back is let go.
func (r *ResponsesRestorer) finish() { r.release() }

// eventName is the value of an event's event: line, or "".
func eventName(event []byte) string {
	for _, line := range bytes.Split(event, []byte("\n")) {
		if rest, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("event:")); ok {
			return string(bytes.TrimSpace(rest))
		}
	}
	return ""
}

// writeEvent writes an event to out, its data one line at a time.
func writeEvent(out *[]byte, name string, data []byte) {
	if name != "" {
		*out = append(*out, "event: "+name+"\n"...)
	}
	for _, line := range bytes.Split(data, []byte("\n")) {
		*out = append(*out, "data: "...)
		*out = append(*out, line...)
		*out = append(*out, '\n')
	}
	*out = append(*out, '\n')
}

// encodeString is s as a JSON string, without escaping HTML.
func encodeString(s string) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // a string always encodes, into a Buffer that cannot fail
	return bytes.TrimRight(b.Bytes(), "\n")
}

// encodeObject is fields as a JSON object, its members in a fixed order.
func encodeObject(fields map[string]json.RawMessage) []byte {
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(encodeString(k))
		b.WriteByte(':')
		b.Write(fields[k])
	}
	b.WriteByte('}')
	return b.Bytes()
}
