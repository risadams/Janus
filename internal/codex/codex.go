// Package codex passes OpenAI's Codex CLI's traffic through Janus (#388),
// with the promises Claude Code's gets: with every feature off, what
// reaches OpenAI and what comes back match a direct connection, and the
// CLI's credentials pass through untouched and are never logged or
// captured (docs/research/codex-cli.md).
//
// The CLI is pointed at one of two paths on Janus, by its openai_base_url
// setting: PathOpenAI for an API key, passed to api.openai.com/v1, and
// PathChatGPT for a ChatGPT sign-in, passed to the Codex backend at
// chatgpt.com. The rest of each request's path follows the prefix, as
// /responses or /models, and goes to the same place under the upstream's
// own base path.
package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/risadams/janus/internal/anthropic"
	"github.com/risadams/janus/internal/guard"
	"github.com/risadams/janus/internal/proxy"
	"github.com/risadams/janus/internal/responses"
	"github.com/risadams/janus/internal/route"
)

// The paths on Janus the Codex CLI is pointed at; see route.CodexOpenAIPath.
const (
	PathOpenAI  = route.CodexOpenAIPath
	PathChatGPT = route.CodexChatGPTPath
)

// Options configures the handler.
type Options struct {
	// OpenAI is where an API key's traffic goes: https://api.openai.com/v1
	// by default.
	OpenAI *url.URL
	// ChatGPT is where a ChatGPT sign-in's traffic goes, if SignIn allows
	// it: https://chatgpt.com/backend-api/codex by default.
	ChatGPT *url.URL
	// SignIn lets a ChatGPT sign-in's traffic through (codex.chatgpt).
	// Off, it is refused with a message saying how to use an API key.
	SignIn bool
	// KeepBodies makes each Exchange carry its bodies, for captures. The
	// installation id in a request's client metadata is taken out of the
	// copy kept; what is sent is untouched.
	KeepBodies bool
	// Done is called once per request, after the response has ended.
	Done func(proxy.Exchange)
	// Redactor, when set, is the guard: each request's secrets are
	// replaced before it is sent, and put back in the answer (#390). A
	// request it cannot check, such as one with a compressed body, is
	// refused.
	Redactor *guard.Redactor
	// Router, when set, plans the CLI's turns by its rules for the Codex
	// CLI, so that a local model can stand in when the CLI's upstream
	// cannot answer (#392). Nil sends every request to the upstream.
	Router *route.Router
	// LocalOnly, when set, is the local-only policy (guard.localOnly):
	// what it protects is replaced with a notice before a request leaves
	// for the CLI's upstream, and a request it cannot check is refused
	// (#485). A local model standing in is sent it as it is.
	LocalOnly *guard.Policy
	// KeepFrom, when set, is guard.keepFrom: a request holding what it
	// keeps from OpenAI is not sent to OpenAI or to ChatGPT.
	KeepFrom *guard.KeepFrom
}

// Owns reports whether a request's path is one of the Codex CLI's.
func Owns(path string) bool {
	_, ok := route.CodexPath(path)
	return ok
}

func under(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// Route sends the Codex CLI's paths to codex and everything else to next.
func Route(next, codex http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if Owns(r.URL.Path) {
			codex.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Handler passes the Codex CLI's requests through to OpenAI or ChatGPT, by
// path, as they came.
func Handler(opts Options) http.Handler {
	done := opts.Done
	if done == nil {
		done = func(proxy.Exchange) {}
	}
	pass := func(name, prefix string, to *url.URL) http.Handler {
		up := &upstream{name: name, prefix: prefix, base: to}
		return proxy.New(proxy.Options{
			Upstream:   up,
			PlanBody:   planner(opts.Router, up),
			KeepBodies: opts.KeepBodies,
			// The ledger reads each request's body to classify it (#389).
			KeepRequests: true,
			Screen:       screen(opts),
			Observe:      observe,
			ErrorBody:    ErrorBody,
			Done: func(ex proxy.Exchange) {
				ex.RequestBody = withoutInstallationID(ex.RequestBody)
				ex.SentBody = withoutInstallationID(ex.SentBody)
				done(ex)
			},
		})
	}
	toOpenAI := pass("openai", PathOpenAI, opts.OpenAI)
	toChatGPT := pass("chatgpt", PathChatGPT, opts.ChatGPT)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if upgrade(r) {
			// The CLI prefers a WebSocket to /responses, and on a 426 falls
			// back to HTTP for the rest of the session, with no retry. Over
			// HTTP every request carries the whole history, which the guard
			// and the ledger need. This is the Codex path's one sanctioned
			// change to how the CLI talks to OpenAI (codex-cli.md).
			writeError(w, http.StatusUpgradeRequired, "invalid_request_error",
				"janus: Janus passes the Codex CLI's traffic over HTTP, not WebSocket; the CLI falls back to HTTP by itself")
			return
		}
		switch {
		case under(r.URL.Path, PathOpenAI):
			toOpenAI.ServeHTTP(w, r)
		case !opts.SignIn:
			writeError(w, http.StatusForbidden, "permission_error",
				"janus: this Codex CLI is signed in with ChatGPT, and Janus passes only an API key's traffic. "+
					"Sign in with an API key (codex login --with-api-key), or set \"codex\": {\"chatgpt\": true} in janus.config.json; "+
					"whether OpenAI's terms allow a ChatGPT plan's traffic through a local proxy is not settled")
		default:
			toChatGPT.ServeHTTP(w, r)
		}
	})
}

// observe sums up the answer to a turn for the ledger (#391). Other
// requests, such as the model list, have no usage to read.
func observe(r *http.Request, contentType string) proxy.Observer {
	if rest, _ := route.CodexPath(r.URL.Path); r.Method != http.MethodPost || rest != "/responses" {
		return nil
	}
	return observer{responses.NewObserver(contentType)}
}

// observer is a Responses observer that sums up in the ledger's terms.
type observer struct{ *responses.Observer }

func (o observer) Summary() anthropic.Summary { return summaryOf(o.Observer.Summary()) }

// summaryOf is a Responses summary in the Messages API's terms, which the
// ledger, the console, and janus stats read, mapped as the OpenAI backend
// maps an answer for Claude Code: input counts only what was not read
// from or written to the cache, reasoning is thinking, and OpenAI's two
// cache lifetimes stand for Anthropic's two.
func summaryOf(s responses.Summary) anthropic.Summary {
	u := s.Usage
	cacheRead, cacheWrite, write5m, write1h, reasoning := u.Cached, u.CacheWrite, u.CacheWrite30m, u.CacheWrite12h, u.Reasoning
	out := anthropic.Summary{
		ID: s.ID, Model: s.Model, StopReason: stopReason(s), Blocks: s.Items, Tools: s.Tools,
		Complete: s.Complete, Malformed: s.Malformed,
		Usage: anthropic.Usage{
			Input: max(u.Input-u.Cached-u.CacheWrite, 0), Output: u.Output,
			CacheRead: &cacheRead, CacheWrite: &cacheWrite, CacheWrite5m: &write5m, CacheWrite1h: &write1h, Thinking: &reasoning,
		},
	}
	if e := s.Error; e != nil {
		kind := e.Type
		if kind == "" {
			kind = e.Code
		}
		out.Error = &anthropic.APIError{Type: kind, Message: e.Message}
	}
	return out
}

// stopReason is how a response ended, as the Messages API says it.
func stopReason(s responses.Summary) string {
	switch {
	case s.Status == "incomplete" && s.IncompleteReason == "max_output_tokens":
		return "max_tokens"
	case s.Status == "incomplete" && s.IncompleteReason == "content_filter":
		return "refusal"
	case s.Status == "incomplete":
		return "incomplete"
	case s.Status != "completed":
		return ""
	case len(s.Items) > 0 && s.Items[len(s.Items)-1] != "message" && s.Items[len(s.Items)-1] != "reasoning":
		return "tool_use"
	}
	return "end_turn"
}

// screen is the guard for the Codex CLI's traffic, or nil with the guard
// off. Every request with a body is checked: a turn, a compaction, a
// memory summary. A body Janus cannot read is refused, never sent
// unchecked.
func screen(opts Options) *proxy.Screen {
	if opts.Redactor == nil && opts.LocalOnly == nil && opts.KeepFrom == nil {
		return nil
	}
	s := &proxy.Screen{
		Applies: func(r *http.Request) bool {
			return r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions
		},
		Unreadable: func(r *http.Request) string {
			if encoding := r.Header.Get("Content-Encoding"); responses.Opaque(encoding) {
				return "the guard is on, and this request's body is compressed (" + encoding + "), so the guard cannot check it. " +
					"Start it with janus codex, which turns compression off, or run it with -c features.enable_request_compression=false"
			}
			return ""
		},
	}
	if opts.Redactor != nil {
		s.Redact = opts.Redactor.RedactResponses
		s.Restore = func(rd *guard.Redaction, body io.ReadCloser) proxy.Restoring { return rd.RestoreResponses(body) }
		s.RestoreJSON = func(rd *guard.Redaction, body []byte) ([]byte, int, error) { return rd.RestoreResponsesJSON(body) }
	}
	if policy := opts.LocalOnly; policy != nil {
		s.LocalOnly = func(r *http.Request, body []byte) (reasons, quoted []string, err error) {
			m, err := policy.CheckResponses(body)
			if err != nil {
				return nil, nil, fmt.Errorf("guard.localOnly cannot be checked in this request: %w", err)
			}
			return m.Reasons, m.Quoted, nil
		}
		s.Withhold = policy.WithholdResponses
	}
	if keep := opts.KeepFrom; keep != nil {
		// ChatGPT's Codex backend is OpenAI's too.
		s.Barred = func(_ string, body []byte) string { return keep.BarredResponses(route.RouteOpenAI, body) }
	}
	return s
}

// upgrade reports whether r asks to become a WebSocket.
func upgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, v := range r.Header.Values("Connection") {
		for _, token := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

// upstream is one of the Codex CLI's destinations, as a pass-through
// backend: the path after prefix goes under base's path.
type upstream struct {
	name   string
	prefix string
	base   *url.URL
}

func (u *upstream) Name() string  { return u.name }
func (u *upstream) URL() *url.URL { return u.base }

// Prepare replaces Janus's prefix with the upstream's base path. The proxy
// has already joined the base path to the path as it came, so
// /openai/v1/responses arrives here as /v1/openai/v1/responses. Nothing
// else is changed.
func (u *upstream) Prepare(out *http.Request, _ bool) {
	base := strings.TrimSuffix(u.base.Path, "/")
	rest := strings.TrimPrefix(strings.TrimPrefix(out.URL.Path, base), u.prefix)
	out.URL.Path = base + rest
	if out.URL.RawPath != "" {
		raw := strings.TrimSuffix(u.base.EscapedPath(), "/")
		out.URL.RawPath = raw + strings.TrimPrefix(strings.TrimPrefix(out.URL.RawPath, raw), u.prefix)
	}
}

// Health asks only whether the upstream answers at all, sending no
// credentials.
func (u *upstream) Health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.base.String(), nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close() // any answer will do
	return nil
}

// ErrorBody is an error janus answers itself, in OpenAI's shape, which is
// what the Codex CLI reads: {"error": {"message", "type", "param", "code"}}.
// kind is an Anthropic error type, mapped to OpenAI's nearest.
func ErrorBody(kind, message string) []byte {
	if kind == "api_error" {
		kind = "server_error"
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message": message, "type": kind, "param": nil, "code": nil,
	}})
	return append(body, '\n')
}

func writeError(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(ErrorBody(kind, message)) // a client that has gone cannot be told
}

// redacted stands in for an identifier kept out of captures.
const redacted = "[redacted]"

// withoutInstallationID is a request body as kept for a capture: the
// installation id its client metadata carries replaced wherever it
// appears, so that one installation's captures cannot be linked by it. The
// id also appears inside the CLI's turn metadata, which is why every
// occurrence goes, in each of the spellings JSON allows the body to use
// that can be known: the body's own, and the standard one. A body Janus
// cannot read, or one without the id, is kept as it is.
func withoutInstallationID(body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	req, err := responses.ParseRequest(body)
	if err != nil {
		return body
	}
	id, ok := req.ClientMetadata()["installation_id"]
	if !ok || id == "" {
		return body
	}
	var spellings [][]byte
	if raw, ok := req.Field("client_metadata"); ok {
		var meta map[string]json.RawMessage
		if json.Unmarshal(raw, &meta) == nil {
			spellings = append(spellings, bytes.TrimSpace(meta["installation_id"]))
		}
	}
	var plain bytes.Buffer
	enc := json.NewEncoder(&plain)
	enc.SetEscapeHTML(false)
	if enc.Encode(id) == nil {
		spellings = append(spellings, bytes.TrimSpace(plain.Bytes()))
	}
	if quoted, err := json.Marshal(id); err == nil {
		spellings = append(spellings, quoted)
	}
	for _, quoted := range spellings {
		if len(quoted) < 2 {
			continue
		}
		if inner := quoted[1 : len(quoted)-1]; len(inner) >= 8 {
			body = bytes.ReplaceAll(body, inner, []byte(redacted))
		} else {
			// Too short to replace everywhere without hitting other text:
			// it goes only where it is a whole JSON string.
			body = bytes.ReplaceAll(body, quoted, []byte(`"`+redacted+`"`))
		}
	}
	return body
}
