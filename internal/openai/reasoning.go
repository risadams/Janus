package openai

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
)

// OpenAI's reasoning carried in Claude Code's history (#410).
//
// Without its earlier reasoning items an OpenAI model starts each turn's
// thinking from scratch, which is slower and caches worse. With store
// false, OpenAI returns each reasoning item with its encrypted_content, and
// the item can be sent back on a later request. Claude Code keeps every
// thinking block it is given, signature and all, and sends it back on
// later turns. So Janus answers each reasoning item with a thinking block
// whose signature is an envelope holding the item as OpenAI sent it, opens
// the envelope on the way back to OpenAI, and drops the block on the way to
// Claude, which would refuse the signature (backend.RepairForUpstream)
// (docs/research/openai.md, Carrying reasoning back).

// reasoningPrefix starts every envelope. Anthropic's own signatures are
// base64 and never hold a colon, so no signature Claude made starts this
// way. backend.RepairForUpstream drops every thinking block whose
// signature starts with it.
const reasoningPrefix = "janus-oai:1:"

// envelope is what a thinking block's signature carries: one reasoning item
// exactly as OpenAI sent it, and the model family that wrote it, since
// reasoning carries only within a family.
type envelope struct {
	Family string          `json:"family"`
	Item   json.RawMessage `json:"item"`
}

// sealReasoning returns the signature carrying item for family, or "" if
// there is nothing to carry: no family, or an item that is not JSON. An
// empty signature is what a thinking block without an envelope has, and
// it is dropped on the way to Claude in the same way.
func sealReasoning(family string, item json.RawMessage) string {
	if family == "" || len(item) == 0 {
		return ""
	}
	var compact bytes.Buffer
	if json.Compact(&compact, item) != nil {
		return ""
	}
	// The item is kept as OpenAI wrote it: json.Marshal would escape <, >,
	// and & in its summary text.
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	enc.SetEscapeHTML(false)
	if enc.Encode(envelope{Family: family, Item: compact.Bytes()}) != nil {
		return ""
	}
	return reasoningPrefix + base64.StdEncoding.EncodeToString(bytes.TrimSuffix(data.Bytes(), []byte("\n")))
}

// openReasoning reads an envelope from a thinking block's signature. It
// reports false for any other signature, and for an envelope that does not
// open, which is left out rather than refused: it is Janus's own, and the
// conversation goes on without it.
func openReasoning(signature string) (envelope, bool) {
	rest, ok := strings.CutPrefix(signature, reasoningPrefix)
	if !ok {
		return envelope{}, false
	}
	data, err := base64.StdEncoding.DecodeString(rest)
	if err != nil {
		return envelope{}, false
	}
	var e envelope
	if json.Unmarshal(data, &e) != nil || e.Family == "" || len(e.Item) == 0 {
		return envelope{}, false
	}
	var item struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(e.Item, &item) != nil || item.Type != "reasoning" {
		return envelope{}, false
	}
	return e, true
}

// reasoningFamily is the family a model's reasoning carries within: its
// name without a dated snapshot suffix and without the variant after its
// version, so "gpt-6.1-sol" and "gpt-6.1-luna" are both "gpt-6.1". OpenAI
// documents that gpt-5.6-sol and gpt-5.6-luna share reasoning, and GPT-5.6
// and GPT-5.5 do not (docs/research/openai.md). Whether gpt-6.1 and gpt-6
// share is not documented, so they are kept apart: reasoning sent to a
// family that cannot use it would only cost input tokens.
func reasoningFamily(model string) string {
	parts := strings.Split(model, "-")
	for len(parts) > 1 && allDigits(parts[len(parts)-1]) {
		parts = parts[:len(parts)-1] // a snapshot date: -2026-09-30
	}
	if len(parts) > 2 {
		parts = parts[:len(parts)-1] // the variant: -sol, -luna, -codex
	}
	return strings.Join(parts, "-")
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
