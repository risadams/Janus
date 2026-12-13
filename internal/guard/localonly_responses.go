package guard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
)

// The local-only policy for the Codex CLI's requests (#485). A Responses
// request's input is a list of items, not Claude Code's messages and
// blocks, and the CLI's tools are its own, so the policy reads them here:
//
//   - A call that names a protected path has its output withheld: the
//     CLI's exec_command and write_stdin, a shell call, view_image, and
//     any MCP or other function tool, every argument of which is searched,
//     as an unknown tool's are for Claude Code. A command that keeps
//     running is followed by its session: what write_stdin later reads
//     from it is withheld too.
//   - An apply_patch that adds, updates, deletes, or moves a protected
//     file has its patch withheld as well as its output: the patch holds
//     the file's lines, which LM Studio may have written.
//   - A command the user ran with ! is sent as a message; it is withheld
//     if the command named a protected path.
//   - Any text carrying a marker is withheld: a message's, a reasoning
//     summary's, or a call's output.
//   - A line of a call's output that quotes a protected file, as a search
//     prints it, is withheld by itself.
//
// Withholding rewrites only the items it changes, and the same request
// always comes out the same, so a conversation's earlier turns are sent
// in the same bytes every time.

// ResponsesMatch is what a policy found in one Responses request.
type ResponsesMatch struct {
	// Reasons says why the request holds local-only content, naming paths
	// and markers, never content.
	Reasons []string
	// Quoted says which protected files the outputs of other calls quote
	// lines of.
	Quoted []string

	outputs map[string]string  // call_id -> why its output is withheld
	inputs  map[string]string  // call_id -> why its own input is withheld
	texts   map[partRef]string // a text part -> why it is withheld
	lines   map[partRef]bool   // a text part with lines quoting a protected file
}

// partRef names one text in the input: item's field, and within it the
// part'th entry, or the field itself when part is -1. item is -1 for a
// request whose input is a string.
type partRef struct {
	item  int
	field string
	part  int
}

// Any reports whether there is anything to keep from the upstream.
func (m ResponsesMatch) Any() bool {
	return len(m.Reasons) > 0 || len(m.Quoted) > 0
}

// errNotResponses is the answer for a body with no input to read, such
// as the Codex CLI's memory summaries: the policy cannot tell what in it
// came from where, so it is not sent.
var errNotResponses = errors.New("the request is not a Responses request, so its local-only content cannot be found")

// responsesInput is a Responses request, split so that its input items
// can be rewritten one at a time and everything else kept byte for byte.
type responsesInput struct {
	body  []byte
	items []inputItem
	// text is the input when it is one string rather than a list.
	text *inputItem
	// instructions is the request's instructions, when they are a string.
	instructions string
}

// inputItem is one item of the input, where it lies in the body, and its
// members.
type inputItem struct {
	start, end int
	kind       string
	fields     map[string]json.RawMessage // nil when the item is not an object
}

// readInput finds the input in a Responses request. An empty body is a
// request with nothing to check.
func readInput(body []byte) (responsesInput, error) {
	in := responsesInput{body: body}
	if len(bytes.TrimSpace(body)) == 0 {
		return in, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return in, errors.New("the body is not a JSON object")
	}
	found := false
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return in, err
		}
		key, _ := t.(string)
		if key != "input" {
			if strings.EqualFold(key, "input") {
				// Read one way by one reader and another by the next.
				return in, fmt.Errorf("the request has a member %q, which may be read as its input", key)
			}
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return in, err
			}
			if key == "instructions" {
				_ = json.Unmarshal(skip, &in.instructions) // not a string: nothing the CLI sends
			}
			continue
		}
		if found {
			return in, errors.New("the request has two inputs")
		}
		found = true
		if err := in.readItems(dec); err != nil {
			return in, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return in, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return in, errors.New("the body has data after its JSON")
	}
	if !found {
		return in, errNotResponses
	}
	return in, nil
}

// readItems reads the value of input: a list of items, or a string.
func (in *responsesInput) readItems(dec *json.Decoder) error {
	var raw json.RawMessage
	if !bytes.HasPrefix(bytes.TrimLeft(in.body[dec.InputOffset():], ": \t\r\n"), []byte("[")) {
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return errors.New("the request's input is neither a list nor a string")
		}
		end := int(dec.InputOffset())
		in.text = &inputItem{start: end - len(raw), end: end, kind: "text"}
		return nil
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	for dec.More() {
		raw = nil
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		end := int(dec.InputOffset())
		item := inputItem{start: end - len(raw), end: end}
		if json.Unmarshal(raw, &item.fields) == nil && item.fields != nil {
			_ = json.Unmarshal(item.fields["type"], &item.kind) // no type: read by what it holds
			if item.kind == "" && item.fields["role"] != nil {
				item.kind = "message"
			}
		}
		in.items = append(in.items, item)
	}
	_, err := dec.Token()
	return err
}

// stringField is one of an item's members as a string, or "".
func stringField(fields map[string]json.RawMessage, key string) string {
	var s string
	_ = json.Unmarshal(fields[key], &s) // absent or not a string: ""
	return s
}

// textParts are the texts in one of an item's members: the member itself
// if it is a string (part -1), or each entry of a list that has a text.
func textParts(raw json.RawMessage) (texts map[int]string) {
	texts = map[int]string{}
	var whole string
	if json.Unmarshal(raw, &whole) == nil {
		texts[-1] = whole
		return texts
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return texts
	}
	for i, part := range parts {
		var text string
		if json.Unmarshal(part["text"], &text) == nil {
			texts[i] = text
		}
	}
	return texts
}

// shells are the programs whose -c argument is a script.
var shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true, "pwsh": true, "powershell": true}

// callPaths is everything in a function call's arguments that could be a
// path. A command's data, such as a heredoc it only writes out or a
// pattern it searches for, is left out, as for Claude Code's Bash.
// Arguments that are not JSON are searched word by word.
func callPaths(arguments string) []string {
	var v any
	if json.Unmarshal([]byte(arguments), &v) != nil {
		return candidatesIn(arguments)
	}
	if args, ok := v.(map[string]any); ok {
		for _, key := range []string{"cmd", "command"} {
			switch c := args[key].(type) {
			case string:
				args[key] = dataArguments(dataHeredocs(c))
			case []any:
				args[key] = commandArgs(c)
			}
		}
	}
	return candidatesIn(v)
}

// commandArgs is a command given as a list, with the script of a shell's
// -c taken as a Bash command is.
func commandArgs(c []any) []any {
	if len(c) < 3 {
		return c
	}
	program, _ := c[0].(string)
	flag, _ := c[len(c)-2].(string)
	script, ok := c[len(c)-1].(string)
	if !ok || !shells[path.Base(strings.ReplaceAll(program, `\`, "/"))] || !strings.HasPrefix(flag, "-") || !strings.HasSuffix(flag, "c") {
		return c
	}
	out := append([]any(nil), c...)
	out[len(out)-1] = dataArguments(dataHeredocs(script))
	return out
}

// patchHeader names the files an apply_patch touches.
var patchHeader = regexp.MustCompile(`(?m)^\*\*\* (?:Add File|Update File|Delete File|Move to): (.+)$`)

// patchPaths is the files a patch adds, changes, deletes, or moves to.
// What it writes into them is data, not a path it reads.
func patchPaths(patch string) []string {
	var out []string
	for _, m := range patchHeader.FindAllStringSubmatch(patch, -1) {
		out = append(out, strings.TrimSpace(m[1]))
	}
	return out
}

// userShellCommand finds the command in a message the Codex CLI sends for
// a command the user ran with !.
var userShellCommand = regexp.MustCompile(`(?s)^\s*<user_shell_command>\s*<command>\n(.*?)\n</command>`)

// runningSession finds the session a command that is still running can be
// reached through, in exec_command's output.
var runningSession = regexp.MustCompile(`Process running with session ID (\d+)`)

// CheckResponses finds the local-only content in a request from the Codex
// CLI. An error means the request could not be read, or holds a marker
// where it cannot be withheld; such a request is not sent.
func (p *Policy) CheckResponses(body []byte) (ResponsesMatch, error) {
	in, err := readInput(body)
	if err != nil {
		return ResponsesMatch{}, err
	}
	return p.checkInput(in)
}

func (p *Policy) checkInput(in responsesInput) (ResponsesMatch, error) {
	m := ResponsesMatch{outputs: map[string]string{}, inputs: map[string]string{}, texts: map[partRef]string{}, lines: map[partRef]bool{}}
	if p == nil || (len(p.paths) == 0 && len(p.markers) == 0) {
		return m, nil
	}
	seen := map[string]bool{}
	add := func(reason string) {
		if !seen[reason] {
			seen[reason] = true
			m.Reasons = append(m.Reasons, reason)
		}
	}
	reads := func(tool string, candidates []string) string {
		for _, candidate := range candidates {
			if glob, ok := p.matchPath(candidate); ok {
				return fmt.Sprintf("%s read %s, which %q makes local-only", tool, candidate, glob)
			}
		}
		return ""
	}

	// First, the calls that named a protected path, in order, so that a
	// running command's session is known before write_stdin reads it.
	sessions := map[string]string{}  // session id -> why it is protected
	sessionOf := map[string]string{} // exec_command call_id -> its reason
	for _, it := range in.items {
		id := stringField(it.fields, "call_id")
		switch it.kind {
		case "function_call":
			name, arguments := stringField(it.fields, "name"), stringField(it.fields, "arguments")
			reason := reads(name, callPaths(arguments))
			if name == "write_stdin" {
				var args struct {
					Session json.Number `json:"session_id"`
				}
				if json.Unmarshal([]byte(arguments), &args) == nil && args.Session != "" {
					if reason == "" {
						reason = sessions[args.Session.String()]
					} else {
						sessions[args.Session.String()] = reason
					}
				}
			}
			if reason != "" {
				m.outputs[id] = reason
				add(reason)
				if name == "exec_command" {
					sessionOf[id] = reason
				}
			}
		case "local_shell_call":
			var call struct {
				Action struct {
					Command []any `json:"command"`
				} `json:"action"`
			}
			_ = json.Unmarshal(it.fields["action"], &call.Action) // not understood: nothing found
			if reason := reads("local_shell", candidatesIn(commandArgs(call.Action.Command))); reason != "" {
				m.outputs[id] = reason
				add(reason)
			}
		case "custom_tool_call":
			name, input := stringField(it.fields, "name"), stringField(it.fields, "input")
			if name == "apply_patch" {
				if reason := reads(name, patchPaths(input)); reason != "" {
					m.outputs[id], m.inputs[id] = reason, reason
					add(reason)
				}
				break
			}
			if reason := reads(name, candidatesIn(input)); reason != "" {
				m.outputs[id] = reason
				add(reason)
			}
		case "function_call_output":
			if reason := sessionOf[id]; reason != "" {
				for _, text := range textParts(it.fields["output"]) {
					if s := runningSession.FindStringSubmatch(text); s != nil {
						sessions[s[1]] = reason
					}
				}
			}
		}
	}

	// Then the texts: whole outputs of those calls, anything carrying a
	// marker, and lines quoting a protected file.
	quoted := map[string]bool{}
	marked := func(ref partRef, text string) bool {
		for _, marker := range p.markers {
			if strings.Contains(text, marker) {
				reason := fmt.Sprintf("input[%d] carries the marker %q", ref.item, marker)
				m.texts[ref] = reason
				add(reason)
				return true
			}
		}
		return false
	}
	quotes := func(ref partRef, text string) {
		_, found := p.withholdLines(text)
		for _, f := range found {
			m.lines[ref] = true
			if reason := fmt.Sprintf("a tool result quotes a file that %q makes local-only", f[1]); !quoted[reason] {
				quoted[reason] = true
				m.Quoted = append(m.Quoted, reason)
			}
		}
	}
	for _, marker := range p.markers {
		if strings.Contains(in.instructions, marker) {
			// The instructions are the CLI's own; withheld, the session
			// would have none.
			return m, fmt.Errorf("the request's instructions carry the marker %q, and janus cannot withhold them", marker)
		}
	}
	if in.text != nil {
		var text string
		_ = json.Unmarshal(in.body[in.text.start:in.text.end], &text) // readInput has shown it is a string
		marked(partRef{-1, "input", -1}, text)
	}
	for i, it := range in.items {
		switch {
		case strings.HasSuffix(it.kind, "_output"):
			whole := partRef{i, "output", -1}
			if reason := m.outputs[stringField(it.fields, "call_id")]; reason != "" {
				m.texts[whole] = reason
				continue
			}
			texts := textParts(it.fields["output"])
			for _, j := range sortedParts(texts) {
				if marked(whole, texts[j]) {
					break
				}
			}
			if m.texts[whole] != "" {
				continue
			}
			for _, j := range sortedParts(texts) {
				quotes(partRef{i, "output", j}, texts[j])
			}
		case it.kind == "message" || it.kind == "reasoning":
			for _, field := range []string{"content", "summary"} {
				texts := textParts(it.fields[field])
				for _, j := range sortedParts(texts) {
					ref := partRef{i, field, j}
					if marked(ref, texts[j]) {
						continue
					}
					if s := userShellCommand.FindStringSubmatch(texts[j]); s != nil && it.kind == "message" {
						if reason := reads("a command you ran", candidatesIn(dataArguments(dataHeredocs(s[1])))); reason != "" {
							m.texts[ref] = reason
							add(reason)
							continue
						}
						quotes(ref, texts[j])
					}
				}
			}
		case it.kind == "custom_tool_call" && m.inputs[stringField(it.fields, "call_id")] != "":
			m.texts[partRef{i, "input", -1}] = m.inputs[stringField(it.fields, "call_id")]
		case it.kind == "function_call" || it.kind == "custom_tool_call" || it.kind == "local_shell_call":
			// What the model asked to run is read for paths above, not for
			// markers, as Claude Code's tool calls are.
		default:
			// A kind of item the policy does not know: a marker in it
			// cannot be withheld, so the request is not sent.
			var v any
			_ = json.Unmarshal(in.body[it.start:it.end], &v) // decoded once already, by readInput
			for _, text := range candidatesIn(v) {
				for _, marker := range p.markers {
					if strings.Contains(text, marker) {
						return m, fmt.Errorf("input[%d] (%s) carries the marker %q in a kind of item janus cannot withhold it from", i, it.kind, marker)
					}
				}
			}
		}
	}
	sort.Strings(m.Reasons)
	sort.Strings(m.Quoted)
	return m, nil
}

func sortedParts(texts map[int]string) []int {
	out := make([]int, 0, len(texts))
	for j := range texts {
		out = append(out, j)
	}
	sort.Ints(out)
	return out
}

// WithholdResponses replaces the local-only content in a request from the
// Codex CLI with notices, and says how many pieces it replaced. Items it
// does not change keep their bytes. An error means some could not be
// replaced, and the request must not be sent.
func (p *Policy) WithholdResponses(body []byte) (out []byte, withheld int, err error) {
	in, err := readInput(body)
	if err != nil {
		return nil, 0, err
	}
	m, err := p.checkInput(in)
	if err != nil {
		return nil, 0, err
	}
	if !m.Any() {
		return body, 0, nil
	}
	out, withheld, failed := p.withholdInput(in, m)
	if failed > 0 {
		return nil, 0, fmt.Errorf("%d pieces of local-only content could not be removed from the request", failed)
	}
	// What is sent is checked again as it stands.
	again, err := readInput(out)
	if err != nil {
		return nil, 0, err
	}
	m, err = p.checkInput(again)
	if err != nil {
		return nil, 0, err
	}
	if _, pending, failed := p.withholdInput(again, m); pending+failed > 0 {
		return nil, 0, errors.New("local-only content could not be removed from the request")
	}
	return out, withheld, nil
}

// withholdInput makes each protected piece a notice. It returns the body,
// how many pieces it changed, and how many it could not.
func (p *Policy) withholdInput(in responsesInput, m ResponsesMatch) (out []byte, changed, failed int) {
	if !m.Any() {
		return in.body, 0, 0
	}
	type splice struct {
		start, end int
		with       []byte
	}
	var splices []splice
	if reason := m.texts[partRef{-1, "input", -1}]; reason != "" {
		var text string
		_ = json.Unmarshal(in.body[in.text.start:in.text.end], &text) // a string, as readInput found
		if notice := withheldNotice(reason); text != notice {
			raw, _ := plainJSON(notice)
			splices = append(splices, splice{in.text.start, in.text.end, raw})
			changed++
		}
	}
	for i, it := range in.items {
		fields := it.fields
		edited := false
		for _, field := range []string{"output", "input", "content", "summary"} {
			raw, ok := fields[field]
			if !ok {
				continue
			}
			texts := textParts(raw)
			if reason := m.texts[partRef{i, field, -1}]; reason != "" {
				// The whole member, whatever it held, becomes the notice.
				notice := withheldNotice(reason)
				if text, isString := texts[-1]; isString && text == notice {
					continue
				}
				fields[field], _ = plainJSON(notice)
				edited = true
				changed++
				continue
			}
			var parts []map[string]json.RawMessage
			partsEdited := false
			for _, j := range sortedParts(texts) {
				if j < 0 {
					reason := m.texts[partRef{i, field, -1}]
					if reason == "" && m.lines[partRef{i, field, -1}] {
						if without, _ := p.withholdLines(texts[-1]); without != texts[-1] {
							fields[field], _ = plainJSON(without)
							edited = true
							changed++
						}
					}
					continue
				}
				replacement := ""
				if reason := m.texts[partRef{i, field, j}]; reason != "" {
					replacement = withheldNotice(reason)
				} else if m.lines[partRef{i, field, j}] {
					replacement, _ = p.withholdLines(texts[j])
				} else {
					continue
				}
				if replacement == texts[j] {
					continue
				}
				if parts == nil && json.Unmarshal(raw, &parts) != nil {
					failed++
					continue
				}
				parts[j]["text"], _ = plainJSON(replacement)
				partsEdited = true
				changed++
			}
			if partsEdited {
				encoded, err := plainJSON(parts)
				if err != nil {
					failed++
					continue
				}
				fields[field] = encoded
				edited = true
			}
		}
		if !edited {
			continue
		}
		raw, err := plainJSON(fields)
		if err != nil {
			failed++
			continue
		}
		splices = append(splices, splice{it.start, it.end, raw})
	}
	if len(splices) == 0 {
		return in.body, changed, failed
	}
	sort.Slice(splices, func(a, b int) bool { return splices[a].start < splices[b].start })
	var buf bytes.Buffer
	at := 0
	for _, s := range splices {
		buf.Write(in.body[at:s.start])
		buf.Write(s.with)
		at = s.end
	}
	buf.Write(in.body[at:])
	return buf.Bytes(), changed, failed
}

// plainJSON encodes v without escaping <, >, and &, as the Codex CLI
// sends them, so that what Janus rewrites reads as the rest does.
func plainJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// BarredResponses is Barred for a request from the Codex CLI. A request
// that cannot be read is barred, since what it holds is unknown.
func (k *KeepFrom) BarredResponses(provider string, body []byte) string {
	if k == nil {
		return ""
	}
	if k.everything[provider] {
		return fmt.Sprintf("guard.keepFrom.%s keeps every request from it", provider)
	}
	p := k.policies[provider]
	if p == nil {
		return ""
	}
	m, err := p.CheckResponses(body)
	if err != nil {
		return fmt.Sprintf("guard.keepFrom.%s cannot be checked in this request (%v)", provider, err)
	}
	reasons := append(append([]string(nil), m.Reasons...), m.Quoted...)
	if len(reasons) == 0 {
		return ""
	}
	sort.Strings(reasons)
	return fmt.Sprintf("guard.keepFrom.%s keeps this from it (%s)", provider, strings.Join(reasons, "; "))
}
