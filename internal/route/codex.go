package route

import (
	"net/http"
	"strings"

	"github.com/risadams/janus/internal/responses"
)

// The clients Janus tells apart, as the ledger's client field and a rule's
// client name them. Everything on the Codex CLI's paths is the Codex CLI;
// everything else speaks the Anthropic API, as Claude Code does.
const (
	ClientClaudeCode = "claude-code"
	ClientCodex      = "codex"
)

// The paths on Janus the Codex CLI is pointed at (#388): CodexOpenAIPath
// for an API key, passed to api.openai.com/v1, and CodexChatGPTPath for a
// ChatGPT sign-in, passed to the Codex backend at chatgpt.com. The second
// must end in /backend-api/codex: the CLI takes that ending to mean the
// Codex backend's own routes, such as its model list, are there.
const (
	CodexOpenAIPath  = "/openai/v1"
	CodexChatGPTPath = "/chatgpt/backend-api/codex"
)

// The Codex CLI's own classes of request, beside those it shares with
// Claude Code (Main, Subagent, Compaction, Safety, Unknown), from
// docs/research/codex-cli.md.
const (
	// Review is the /review command's reviewer.
	Review Class = "review"
	// Memory is the CLI summarising past sessions for its memory feature.
	Memory Class = "memory"
	// Models is the CLI reading the list of models.
	Models Class = "models"
	// Prewarm is the CLI sending a turn's prompt ahead of the turn, to
	// warm OpenAI's cache, with no answer wanted.
	Prewarm Class = "prewarm"
)

// TestedCodex is the range of Codex CLI releases Janus has been tested
// with, as TestedClaudeCode is for Claude Code. Oldest is the release
// docs/research/codex-cli.md read the source of, and the hand-built
// fixtures are shaped after; Newest is the newest in the captures
// TestRealCapturesAreClassified last passed over, and that test fails on
// a newer one until Newest is raised.
var TestedCodex = struct{ Oldest, Newest string }{"0.163.0", "0.163.0"}

// CodexPath reports whether path is one of the Codex CLI's, and if so
// the rest of it after Janus's prefix, such as /responses.
func CodexPath(path string) (rest string, ok bool) {
	for _, prefix := range []string{CodexOpenAIPath, CodexChatGPTPath} {
		if rest, ok := strings.CutPrefix(path, prefix); ok && (rest == "" || rest[0] == '/') {
			return rest, true
		}
	}
	return "", false
}

// ClientOf names the client that sent a request on path.
func ClientOf(path string) string {
	if _, ok := CodexPath(path); ok {
		return ClientCodex
	}
	return ClientClaudeCode
}

// CodexVersion is the Codex CLI release that sent a request, from the
// version header it sends beside its originator, or "" when the request
// is from some other client.
func CodexVersion(header http.Header) string {
	if !strings.HasPrefix(header.Get("originator"), "codex") {
		return ""
	}
	return plainVersion(header.Get("version"))
}

// plainVersion is v if it is a plain dotted version, and "" otherwise:
// the ledger is no place for whatever else a header might carry.
func plainVersion(v string) string {
	if v == "" || len(v) > 32 || strings.Trim(v, "0123456789.") != "" {
		return ""
	}
	return v
}

// ClassifyCodex names a request from the Codex CLI, from its method, the
// path after Janus's prefix (CodexPath), its headers, and its body if
// Janus could read it. req is nil for a body Janus cannot read, such as
// one compressed with zstd; such a request is classified from its headers
// alone, and a turn that says nothing in them is Unknown, since the body
// is what separates a turn from a prewarm or a compaction.
//
// The x-openai-subagent header is read first: the CLI sets it for every
// request that is not the main thread's. The request_kind of the turn
// metadata then separates the main thread's own requests.
func ClassifyCodex(method, rest string, header http.Header, req *responses.Request) Class {
	switch {
	case method == http.MethodGet && rest == "/models":
		return Models
	case method == http.MethodPost && rest == "/memories/trace_summarize":
		return Memory
	case method != http.MethodPost || rest != "/responses":
		return Unknown
	}
	switch header.Get("x-openai-subagent") {
	case "":
	case "compact":
		return Compaction
	case "review":
		return Review
	case "guardian":
		return Safety
	case "memory_consolidation":
		return Memory
	default:
		// collab_spawn, and any label the CLI adds later (such as worker),
		// is work the main thread handed off.
		return Subagent
	}
	if req == nil {
		return Unknown
	}
	switch req.RequestKind() {
	case "turn":
		return Main
	case "compaction":
		return Compaction
	case "memory":
		return Memory
	case "prewarm":
		return Prewarm
	}
	return Unknown
}

// CodexClasses are the classes a rule for the Codex CLI may name.
var CodexClasses = []Class{Main, Subagent, Compaction, Review, Safety, Memory, Models, Prewarm, Unknown}
