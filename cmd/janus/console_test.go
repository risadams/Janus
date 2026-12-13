package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/risadams/janus/internal/anthropic"
	"github.com/risadams/janus/internal/guard"
	"github.com/risadams/janus/internal/ledger"
	"github.com/risadams/janus/internal/openai"
	"github.com/risadams/janus/internal/proxy"
	"github.com/risadams/janus/internal/transform"
)

// testConsole is a plain console with a fixed clock, as record's tests
// need one.
func testConsole(w io.Writer) *Console {
	c := NewConsole(w, false, ledger.DefaultPrices)
	c.now = func() time.Time { return time.Date(2026, 10, 13, 16, 35, 50, 0, time.Local) }
	return c
}

// consoleExchange is a Messages request from Claude Code's main loop, as
// it reaches record.
func consoleExchange(edit func(*proxy.Exchange)) proxy.Exchange {
	header := http.Header{}
	header.Set("X-Claude-Code-Session-Id", "s1")
	ex := proxy.Exchange{
		ID: "x", Start: time.Date(2026, 10, 13, 20, 35, 30, 0, time.UTC), Method: "POST", Path: "/v1/messages",
		Header: header, Status: 200, Duration: 20554 * time.Millisecond, Backend: "upstream",
		RequestBody: []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`),
	}
	if edit != nil {
		edit(&ex)
	}
	return ex
}

func n(i int) *int { return &i }

func TestConsoleLines(t *testing.T) {
	cases := map[string]struct {
		ex   proxy.Exchange
		want string
	}{
		// The first line of the issue's example: a main-loop turn, nearly
		// all of it from the cache.
		"main turn": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Summary = &anthropic.Summary{Model: "claude-opus-5-5", StopReason: "tool_use", Complete: true,
					Usage: anthropic.Usage{Input: 2, Output: 2324, CacheWrite: n(1912), CacheRead: n(148855), CacheWrite1h: n(1912), CacheWrite5m: n(0)}}
			}),
			"main       Opus 5.5                ✓ 20.6s   tool call   151k in · 98% cached    2.3k out   $0.092",
		},
		"subagent": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Header.Set("X-Claude-Code-Agent-Id", "a1")
				ex.Duration = 967 * time.Millisecond
				ex.Summary = &anthropic.Summary{Model: "claude-sonnet-5", StopReason: "end_turn", Complete: true,
					Usage: anthropic.Usage{Input: 90, Output: 9, CacheWrite: n(2374), CacheRead: n(81340)}}
			}),
			"subagent   Sonnet 5                ✓ 967ms   answered    84k in · 97% cached     9 out      $0.022",
		},
		"answered locally": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Backend, ex.BackendModel, ex.Duration = "local", "qwen/qwen3.8-27b", 3180*time.Millisecond
				ex.Summary = &anthropic.Summary{Model: "qwen/qwen3.8-27b", StopReason: "end_turn", Complete: true, Usage: anthropic.Usage{Input: 22, Output: 37}}
			}),
			"main       qwen3.8-27b (local)     ✓ 3.2s    answered    22 in                   37 out     free",
		},
		"stood in for Claude": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Backend, ex.BackendModel, ex.Duration = "local", "qwen/qwen3.8-27b", 3180*time.Millisecond
				ex.Attempt = &proxy.Attempt{Backend: "upstream", Why: "upstream answered HTTP 429", Duration: 300 * time.Millisecond}
				ex.Tried = []proxy.Step{{Backend: "upstream", Sent: true, Why: "upstream answered HTTP 429", Fault: true}}
				ex.Summary = &anthropic.Summary{Model: "qwen/qwen3.8-27b", StopReason: "end_turn", Complete: true, Usage: anthropic.Usage{Input: 22, Output: 37}}
			}),
			"main       qwen3.8-27b (local)     ✓ 3.2s    answered    22 in                   37 out     free\n" +
				"          ↳ Claude could not answer (upstream answered HTTP 429), so the local model stood in",
		},
		"stood in on part of a long conversation": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Backend, ex.BackendModel, ex.Duration = "local", "qwen/qwen3.8-27b", 3180*time.Millisecond
				ex.Stages = []string{"set_model", "leave_out_messages"}
				ex.Attempt = &proxy.Attempt{Backend: "upstream", Why: "upstream answered HTTP 429", Duration: 300 * time.Millisecond}
				ex.Tried = []proxy.Step{{Backend: "upstream", Sent: true, Why: "upstream answered HTTP 429", Fault: true}}
				ex.Summary = &anthropic.Summary{Model: "qwen/qwen3.8-27b", StopReason: "end_turn", Complete: true, Usage: anthropic.Usage{Input: 22, Output: 37}}
			}),
			"main       qwen3.8-27b (local)     ✓ 3.2s    answered    22 in                   37 out     free\n" +
				"          ↳ Claude could not answer (upstream answered HTTP 429), so the local model stood in, with older turns left out to fit its context",
		},
		"escalated": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Header.Set("X-Claude-Code-Agent-Id", "a1")
				ex.Attempt = &proxy.Attempt{Backend: "local", Why: "the local answer has no text and no tool call", Duration: 9340 * time.Millisecond}
				ex.Summary = &anthropic.Summary{Model: "claude-opus-5-5", StopReason: "end_turn", Complete: true, Usage: anthropic.Usage{Input: 2, Output: 9}}
			}),
			"subagent   Opus 5.5                ✓ 20.6s   answered    2 in                    9 out      <$0.001\n" +
				"          ↳ local tried for 9.3s first, then it went to Claude: the local answer has no text and no tool call",
		},
		"rate limited": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Status, ex.Duration = 429, 505*time.Millisecond
				ex.Summary = &anthropic.Summary{Complete: true, Error: &anthropic.APIError{Type: "rate_limit_error"}}
			}),
			"main       Opus 5.5                ✗ 429 505ms  rate limited",
		},
		"Janus could not reach Claude": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Status, ex.Duration = 502, 223*time.Millisecond
				ex.Fault = "could not reach upstream: dial tcp: lookup api.anthropic.com: no such host"
			}),
			"main       Opus 5.5                ✗ 502 223ms\n" +
				"          ↳ fault: could not reach upstream: dial tcp: lookup api.anthropic.com: no such host",
		},
		"no stand-in": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Status, ex.Duration = 429, 505*time.Millisecond
				ex.NoFallback = `no local stand-in: this request is about 281000 tokens, more than the 32768-token context of local model "qwen/qwen3.8-27b"`
				ex.Summary = &anthropic.Summary{Complete: true, Error: &anthropic.APIError{Type: "rate_limit_error"}}
			}),
			"main       Opus 5.5                ✗ 429 505ms  rate limited\n" +
				`          ↳ no local stand-in: this request is about 281000 tokens, more than the 32768-token context of local model "qwen/qwen3.8-27b"`,
		},
		"refused": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Backend, ex.Status, ex.Duration, ex.Reason = "none", 403, 2*time.Millisecond, "local-only content and no local model"
			}),
			"main       Opus 5.5                ✗ refused 2ms\n" +
				"          ↳ refused: local-only content and no local model",
		},
		"cut off": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Summary = &anthropic.Summary{Model: "claude-opus-5-5", Usage: anthropic.Usage{Input: 2, Output: 4}}
			}),
			"main       Opus 5.5                ✓ 20.6s   cut off     2 in                    4 out      <$0.001",
		},
		"digested": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Transforms = []transform.Effect{{Name: "digest", Blocks: 2, Rewritten: 1, Tokens: 3373}}
				ex.Summary = &anthropic.Summary{Model: "claude-opus-5-5", StopReason: "end_turn", Complete: true, Usage: anthropic.Usage{Input: 2, Output: 9}}
			}),
			"main       Opus 5.5                ✓ 20.6s   answered    2 in                    9 out      <$0.001\n" +
				"          ↳ digest: 1 rewritten, 0 revised, about 3.4k tokens fewer",
		},
		"carried, not decided": {
			consoleExchange(func(ex *proxy.Exchange) {
				ex.Transforms = []transform.Effect{{Name: "digest", Blocks: 1, Tokens: 3000}}
				ex.Summary = &anthropic.Summary{Model: "claude-opus-5-5", StopReason: "end_turn", Complete: true, Usage: anthropic.Usage{Input: 2, Output: 9}}
			}),
			"main       Opus 5.5                ✓ 20.6s   answered    2 in                    9 out      <$0.001",
		},
		"unreadable encoding": {
			consoleExchange(func(ex *proxy.Exchange) { ex.Unread = "content-encoding br" }),
			"main       Opus 5.5                ✓ 20.6s\n" +
				"          ↳ response not read: content-encoding br",
		},
		"not a Messages request": {
			proxy.Exchange{Method: "HEAD", Path: "/api/hello", Status: 200, Duration: 154 * time.Millisecond, Header: http.Header{}},
			"ping       HEAD /api/hello         ✓ 154ms",
		},
		"a long path is cut to fit": {
			proxy.Exchange{Method: "POST", Path: "/v1/messages/count_tokens", Status: 200, Duration: 80 * time.Millisecond, Header: http.Header{}},
			"count      POST /v1/messages/cou…  ✓ 80ms",
		},
	}
	for name, c := range cases {
		rec := ledger.FromExchange(c.ex)
		got := formatRequest(c.ex, rec, exchangeNotes(c.ex), ledger.DefaultPrices, func(_ style, s string) string { return s })
		if got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
	}
}

func TestConsoleStampsTimeAndPrintsTheDateWhenItChanges(t *testing.T) {
	var out bytes.Buffer
	c := testConsole(&out)
	c.Printf("first")
	c.Logger().Printf("second")
	c.now = func() time.Time { return time.Date(2026, 10, 14, 0, 0, 1, 0, time.Local) }
	c.Printf("after midnight")

	want := "── Tuesday 13 October 2026 ──\n16:35:50  first\n16:35:50  second\n── Wednesday 14 October 2026 ──\n00:00:01  after midnight\n"
	if out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", out.String(), want)
	}
}

func TestConsoleColor(t *testing.T) {
	failed := consoleExchange(func(ex *proxy.Exchange) {
		ex.Status = 429
		ex.Summary = &anthropic.Summary{Complete: true, Error: &anthropic.APIError{Type: "rate_limit_error"}}
	})
	cached := consoleExchange(func(ex *proxy.Exchange) {
		ex.Summary = &anthropic.Summary{Model: "claude-opus-5-5", StopReason: "tool_use", Complete: true,
			Usage: anthropic.Usage{Input: 2, Output: 2324, CacheWrite: n(1912), CacheRead: n(148855)}}
	})
	local := consoleExchange(func(ex *proxy.Exchange) {
		ex.Backend, ex.BackendModel = "local", "qwen/qwen3.8-27b"
		ex.Attempt = &proxy.Attempt{Backend: "upstream", Why: "upstream answered HTTP 429"}
		ex.Tried = []proxy.Step{{Backend: "upstream", Sent: true, Why: "upstream answered HTTP 429", Fault: true}}
		ex.Summary = &anthropic.Summary{Model: "qwen/qwen3.8-27b", StopReason: "end_turn", Complete: true, Usage: anthropic.Usage{Input: 22, Output: 37}}
	})
	var plain, colored bytes.Buffer
	p := testConsole(&plain)
	c := testConsole(&colored)
	c.color = true
	for _, ex := range []proxy.Exchange{failed, cached, local} {
		p.Request(ex, ledger.FromExchange(ex), exchangeNotes(ex))
		c.Request(ex, ledger.FromExchange(ex), exchangeNotes(ex))
	}

	if strings.Contains(plain.String(), "\x1b[") {
		t.Errorf("plain output has color codes: %q", plain.String())
	}
	for _, want := range []string{"\x1b[31m✗ 429\x1b[0m", "\x1b[1mmain", "\x1b[32m98% cached\x1b[0m", "\x1b[35mqwen3.8-27b (local)", "\x1b[33m↳ Claude could not answer"} {
		if !strings.Contains(colored.String(), want) {
			t.Errorf("colored output lacks %q:\n%q", want, colored.String())
		}
	}
	// Taking the codes out leaves the plain lines: color never moves a column.
	if strip(colored.String()) != plain.String() {
		t.Errorf("colored, without codes:\n%s\nplain:\n%s", strip(colored.String()), plain.String())
	}
}

// strip removes color codes.
func strip(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == 0x1b {
			for i < len(s) && s[i] != 'm' {
				i++
			}
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func TestCacheShareIsColoredOnlyWhenItMatters(t *testing.T) {
	paint := func(s style, text string) string { return "<" + string(s) + ">" + text }
	cases := map[string]struct {
		u    ledger.Usage
		want string
	}{
		"large and cached":    {ledger.Usage{Input: 2, CacheRead: n(148855), CacheWrite: n(1912)}, "<32>98% cached"},
		"large and rewritten": {ledger.Usage{Input: 2, CacheRead: n(1000), CacheWrite: n(150000)}, "<33>0% cached"},
		"small":               {ledger.Usage{Input: 2, CacheRead: n(10), CacheWrite: n(900)}, "<2>1% cached"},
	}
	for name, c := range cases {
		if got := tokens(c.u, paint); !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestAnExpensiveTurnStandsOut(t *testing.T) {
	paint := func(s style, text string) string { return "<" + string(s) + ">" + text }
	rec := ledger.Record{Backend: "upstream", Response: &ledger.Response{Model: "claude-opus-5-5"},
		Usage: &ledger.Usage{Input: 2, CacheWrite: n(150000), CacheWrite1h: n(150000), CacheWrite5m: n(0), Output: 500}}
	if got := cost(rec, ledger.DefaultPrices, paint); got != "  <33>$1.21" {
		t.Errorf("cost = %q", got)
	}
}

func TestClaudeName(t *testing.T) {
	for in, want := range map[string]string{
		"claude-opus-5-5":           "Opus 5.5",
		"claude-sonnet-5":           "Sonnet 5",
		"claude-haiku-4-5-20251001": "Haiku 4.5",
		"claude-fable-5-1":          "Fable 5.1",
		"claude-future":             "claude-future",
		"gpt-x":                     "gpt-x",
		"":                          "",
	} {
		if got := claudeName(in); got != want {
			t.Errorf("claudeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHumanNumbers(t *testing.T) {
	for in, want := range map[int]string{0: "0", 950: "950", 1912: "1.9k", 81340: "81k", 148855: "149k", 1_234_567: "1.2M"} {
		if got := humanCount(in); got != want {
			t.Errorf("humanCount(%d) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[time.Duration]string{967 * time.Millisecond: "967ms", 20554 * time.Millisecond: "20.6s", 125 * time.Second: "2m05s"} {
		if got := humanDuration(in); got != want {
			t.Errorf("humanDuration(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestWantColor(t *testing.T) {
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	// A file is not a terminal.
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if wantColor(f, env()) {
		t.Error("color into a file")
	}
	if !wantColor(f, env("FORCE_COLOR", "1")) {
		t.Error("FORCE_COLOR was ignored")
	}
	if wantColor(f, env("FORCE_COLOR", "1", "NO_COLOR", "1")) {
		t.Error("NO_COLOR did not win")
	}
}

// A secret in the history is replaced on every turn; the console says so
// the first time in a conversation, then only when something changes.
func TestGuardNotesAreSaidOncePerConversation(t *testing.T) {
	var out bytes.Buffer
	c := testConsole(&out)
	dir := t.TempDir()
	led := ledger.Open(filepath.Join(dir, "ledger"))
	why := []string{`Bash read /app/conf/db.yaml, which "conf/**" makes local-only`}
	turn := func(session string, edit func(*proxy.Guard)) string {
		out.Reset()
		ex := exchangeCarrying("x")
		ex.Header.Set("X-Claude-Code-Session-Id", session)
		g := &proxy.Guard{Scanned: true, Report: guard.Report{Findings: 1, Kinds: map[string]int{"aws_access_key": 1}}, Replaced: 1,
			LocalOnly: why, Withheld: 1}
		if edit != nil {
			edit(g)
		}
		ex.Guard = g
		record(ex, led, nil, nil, c)
		return out.String()
	}
	replaced := "↳ guard: 1 kept from going upstream (aws_access_key)\n"
	withheld := "↳ local-only: 1 withheld from upstream"

	first := turn("s1", nil)
	if !strings.Contains(first, replaced) || !strings.Contains(first, withheld) || strings.Contains(first, "put back") {
		t.Errorf("first turn:\n%s", first)
	}
	if again := turn("s1", nil); strings.Contains(again, "↳") {
		t.Errorf("the same notes were repeated:\n%s", again)
	}
	// Something new in the same conversation is said.
	more := turn("s1", func(g *proxy.Guard) {
		g.Report.Findings, g.Report.Kinds, g.Replaced = 2, map[string]int{"aws_access_key": 1, "github_token": 1}, 2
	})
	if !strings.Contains(more, "↳ guard: 2 kept from going upstream") || strings.Contains(more, withheld) {
		t.Errorf("a new secret:\n%s", more)
	}
	// Putting a secret back in an answer is news every time.
	for range 2 {
		if back := turn("s1", func(g *proxy.Guard) { g.Restored = 1 }); !strings.Contains(back, "1 put back in the answer") {
			t.Errorf("a secret put back was not noted:\n%s", back)
		}
	}
	// Another conversation is told for itself.
	if other := turn("s2", nil); !strings.Contains(other, replaced) || !strings.Contains(other, withheld) {
		t.Errorf("another session:\n%s", other)
	}
	// A conversation idle past forgetAfter is told again.
	start := c.now()
	c.now = func() time.Time { return start.Add(forgetAfter + time.Minute) }
	if back := turn("s1", nil); !strings.Contains(back, replaced) {
		t.Errorf("after an idle hour:\n%s", back)
	}
	if len(c.said) != 1 {
		t.Errorf("idle conversations were kept: %d", len(c.said))
	}
}

// A secret that went upstream, with redaction off, is said every time:
// it was sent.
func TestDetectOnlyFindingsAreAlwaysSaid(t *testing.T) {
	var out bytes.Buffer
	c := testConsole(&out)
	led := ledger.Open(filepath.Join(t.TempDir(), "ledger"))
	for i := range 2 {
		out.Reset()
		record(exchangeCarrying(fakeAWSKey), led, nil, &guard.Detector{}, c)
		if !strings.Contains(out.String(), "↳ guard: 1 found going upstream") {
			t.Errorf("turn %d:\n%s", i+1, out.String())
		}
	}
}

// In auto mode, Claude Code asks Claude whether each tool call is safe,
// and those checks never go to the local model (#162). When the local
// model has been standing in for the conversation and such a check cannot
// reach Claude, every tool call is refused; the console says what to do,
// once per conversation (#173). With no stand-in, there is nothing local
// to keep working with, and nothing to say.
func TestASafetyCheckThatCannotReachClaudeSaysToLeaveAutoMode(t *testing.T) {
	var out bytes.Buffer
	led := ledger.Open(filepath.Join(t.TempDir(), "ledger"))
	c := testConsole(&out)
	check := `{"model":"claude-sonnet-5","max_tokens":64,"system":[{"type":"text","text":"You are a security monitor for autonomous AI coding agents."}],"messages":[{"role":"user","content":"Respond with <severity>N</severity> ONLY."}]}`
	standIn := func(session string) {
		record(consoleExchange(func(ex *proxy.Exchange) {
			ex.Header.Set("X-Claude-Code-Session-Id", session)
			ex.Backend, ex.BackendModel = "local", "qwen/qwen3.8-27b"
			ex.Attempt = &proxy.Attempt{Backend: "upstream", Why: "upstream answered HTTP 429"}
			ex.Tried = []proxy.Step{{Backend: "upstream", Sent: true, Why: "upstream answered HTTP 429", Fault: true}}
			ex.Summary = &anthropic.Summary{Model: "qwen/qwen3.8-27b", StopReason: "tool_use", Complete: true}
		}), led, nil, nil, c)
	}
	safety := func(session string, status int, failure string) string {
		out.Reset()
		record(consoleExchange(func(ex *proxy.Exchange) {
			ex.Header.Set("X-Claude-Code-Session-Id", session)
			ex.Status, ex.Duration = status, 300*time.Millisecond
			ex.RequestBody = []byte(check)
			ex.Summary = &anthropic.Summary{Complete: true}
			if failure != "" {
				ex.Summary.Error = &anthropic.APIError{Type: failure}
			}
		}), led, nil, nil, c)
		return out.String()
	}
	hint := "↳ auto mode's safety check could not reach Claude, so Claude Code will refuse tool calls; press Shift+Tab to leave auto mode"

	standIn("s1")
	if first := safety("s1", 429, "rate_limit_error"); !strings.Contains(first, "safety") || !strings.Contains(first, hint) {
		t.Errorf("first refused check after a stand-in:\n%s", first)
	}
	if again := safety("s1", 429, "rate_limit_error"); strings.Contains(again, "↳") {
		t.Errorf("the hint was repeated:\n%s", again)
	}

	// An error inside a 200 stream is Claude not answering too.
	standIn("s2")
	if got := safety("s2", 200, "overloaded_error"); !strings.Contains(got, hint) {
		t.Errorf("an overloaded_error event after a stand-in:\n%s", got)
	}

	// A check following the safety rule's list to OpenAI, which fails.
	standIn("s6")
	out.Reset()
	record(consoleExchange(func(ex *proxy.Exchange) {
		ex.Header.Set("X-Claude-Code-Session-Id", "s6")
		ex.Backend, ex.Status = "openai", 529
		ex.RequestBody = []byte(check)
		ex.Summary = &anthropic.Summary{Complete: true, Error: &anthropic.APIError{Type: "overloaded_error"}}
	}), led, nil, nil, c)
	if got := out.String(); !strings.Contains(got, "↳ auto mode's safety check could not reach OpenAI") {
		t.Errorf("a check failing on OpenAI after a stand-in:\n%s", got)
	}

	// No stand-in in the conversation, as when the main turn was too large
	// for any local model or ifDown is only on another rule: nothing local
	// is answering, so leaving auto mode would not help.
	if got := safety("s3", 429, "rate_limit_error"); strings.Contains(got, "auto mode") {
		t.Errorf("hint with no stand-in:\n%s", got)
	}
	// Nor when Claude answered the check.
	standIn("s4")
	if got := safety("s4", 200, ""); strings.Contains(got, "auto mode") {
		t.Errorf("hint when Claude answered:\n%s", got)
	}
	// Nor long after the last stand-in, by which time the conversation has
	// gone back to Claude or stopped.
	standIn("s5")
	c.now = func() time.Time { return time.Date(2026, 10, 13, 16, 55, 50, 0, time.Local) }
	if got := safety("s5", 429, "rate_limit_error"); strings.Contains(got, "auto mode") {
		t.Errorf("hint 20 minutes after the last stand-in:\n%s", got)
	}
}

// When the local model does not answer, the console says what to do about
// it. A rule passing over the local model is said once per conversation
// for each cause, since a busy model is busy on every parallel turn (#202).
func TestConsoleNamesTheNextStepWhenTheLocalModelDoesNotAnswer(t *testing.T) {
	var out bytes.Buffer
	c := testConsole(&out)
	led := ledger.Open(filepath.Join(t.TempDir(), "ledger"))

	slow := consoleExchange(func(ex *proxy.Exchange) {
		ex.Header.Set("X-Claude-Code-Agent-Id", "a1")
		ex.Attempt = &proxy.Attempt{Backend: "local", Why: "the local answer broke off: context deadline exceeded", Cause: proxy.CauseSlow, Duration: 90 * time.Second}
		ex.Summary = &anthropic.Summary{Model: "claude-opus-5-5", StopReason: "end_turn", Complete: true}
	})
	record(slow, led, nil, nil, c)
	if !strings.Contains(out.String(), "; next: raise maxSeconds or timeoutSeconds, or use a faster model") {
		t.Errorf("slow attempt:\n%s", out.String())
	}

	busy := func() string {
		out.Reset()
		record(consoleExchange(func(ex *proxy.Exchange) {
			ex.Header.Set("X-Claude-Code-Agent-Id", "a2")
			ex.Reason, ex.LocalCause = "rule subagents: qwen already has 1 requests in flight, its limit; sent upstream", proxy.CauseBusy
			ex.Summary = &anthropic.Summary{Model: "claude-opus-5-5", StopReason: "end_turn", Complete: true}
		}), led, nil, nil, c)
		return out.String()
	}
	if first := busy(); !strings.Contains(first, "↳ not sent to the local model (busy); next: raise maxConcurrent") {
		t.Errorf("first busy turn:\n%s", first)
	}
	if again := busy(); strings.Contains(again, "↳") {
		t.Errorf("the busy note was repeated:\n%s", again)
	}
}

func TestConsoleSaysTheLimitsAsTheyFill(t *testing.T) {
	c := NewConsole(io.Discard, false, ledger.DefaultPrices)
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.Local)
	c.now = func() time.Time { return now }
	resets := now.Add(3 * time.Hour)
	quota := func(fiveHour, weekly float64) *anthropic.Quota {
		return &anthropic.Quota{Windows: map[string]anthropic.QuotaWindow{
			"5h": {Utilization: fiveHour, Resets: resets},
			"7d": {Utilization: weekly, Resets: now.Add(4 * 24 * time.Hour)},
		}}
	}
	texts := func(notes []note) (out []string) {
		for _, n := range notes {
			out = append(out, fmt.Sprintf("%d %s", n.level, n.text))
		}
		return out
	}
	steps := []struct {
		q    *anthropic.Quota
		want []string
	}{
		// The first answer says where both limits stand.
		{quota(0.19, 0.06), []string{"0 five-hour limit 19% used, resets at 15:00", "0 weekly limit 6% used, resets " + now.Add(4*24*time.Hour).Format("Mon 15:04")}},
		{quota(0.19, 0.06), nil},
		{quota(0.20, 0.06), []string{"0 five-hour limit 20% used, resets at 15:00"}},
		{quota(0.19, 0.06), nil}, // wavering at the boundary
		{quota(0.83, 0.07), []string{"1 five-hour limit 83% used, resets at 15:00"}},
		{quota(1.01, 0.07), []string{"2 five-hour limit 101% used, resets at 15:00; Claude is refusing requests until then"}},
		{quota(0.02, 0.08), []string{"0 five-hour limit reset: 2% used, resets at 15:00"}},
		{nil, nil},
	}
	for i, s := range steps {
		if got := texts(c.QuotaNotes(s.q)); !slices.Equal(got, s.want) {
			t.Errorf("step %d: notes = %q, want %q", i, got, s.want)
		}
	}
}

func TestClaudeTakingAConversationBackIsMarked(t *testing.T) {
	c := NewConsole(io.Discard, false, ledger.DefaultPrices)
	now := time.Date(2026, 10, 14, 9, 54, 0, 0, time.Local)
	c.now = func() time.Time { return now }
	header := http.Header{}
	header.Set("X-Claude-Code-Session-Id", "s1")
	main := func(backend string, status int, standIn bool) (proxy.Exchange, ledger.Record) {
		ex := proxy.Exchange{ID: "x", Start: now, Method: "POST", Path: "/v1/messages", Header: header, Backend: backend, Status: status}
		if standIn {
			ex.Attempt = &proxy.Attempt{Backend: "upstream", Why: "upstream answered HTTP 429", Fault: true}
			ex.Tried = []proxy.Step{{Backend: "upstream", Sent: true, Why: "upstream answered HTTP 429", Fault: true}}
		}
		rec := ledger.FromExchange(ex)
		rec.Class = "main"
		return ex, rec
	}

	for range 3 {
		ex, rec := main("local", 200, true)
		autoModeNotes(ex, rec, c)
		now = now.Add(10 * time.Minute)
	}
	// Claude refusing again is not a handback.
	if ex, rec := main("upstream", 429, false); handBack(ex, &rec, c) != nil || rec.Handback != nil {
		t.Error("a refusal was taken for Claude answering")
	}
	// Hours later, after the reset, Claude answers.
	now = now.Add(3 * time.Hour)
	ex, rec := main("upstream", 200, false)
	n := handBack(ex, &rec, c)
	if n == nil || rec.Handback == nil || rec.Handback.LocalTurns != 3 ||
		!strings.Contains(n.text, "after 3 turns from the local model since 09:54") {
		t.Fatalf("note %+v, record %+v; want 3 turns since 09:54", n, rec.Handback)
	}
	if ex, rec := main("upstream", 200, false); handBack(ex, &rec, c) != nil {
		t.Error("the handback was marked twice")
	}
}

// Passed over while its limit resets, Claude is still the one handed back
// to, and the note names each provider that stood in (#378).
func TestTheHandBackNamesEachProviderThatStoodIn(t *testing.T) {
	c := NewConsole(io.Discard, false, ledger.DefaultPrices)
	now := time.Date(2026, 10, 14, 9, 54, 0, 0, time.Local)
	c.now = func() time.Time { return now }
	header := http.Header{"X-Claude-Code-Session-Id": {"s1"}}
	turn := func(backend string) (proxy.Exchange, ledger.Record) {
		ex := proxy.Exchange{ID: "x", Start: now, Method: "POST", Path: "/v1/messages", Header: header, Backend: backend, Status: 200}
		if backend != "upstream" {
			ex.Tried = []proxy.Step{{Backend: "upstream", Why: "Claude is out: Claude's usage limit was reached; it resets at 12:00"}}
		}
		rec := ledger.FromExchange(ex)
		rec.Class = "main"
		return ex, rec
	}
	for _, b := range []string{"openai", "openai", "local"} {
		ex, rec := turn(b)
		autoModeNotes(ex, rec, c)
	}
	ex, rec := turn("upstream")
	n := handBack(ex, &rec, c)
	if n == nil || rec.Handback == nil || rec.Handback.OpenAITurns != 2 || rec.Handback.LocalTurns != 1 ||
		!strings.Contains(n.text, "after 2 turns from OpenAI and 1 turns from the local model since 09:54") {
		t.Errorf("note %+v, record %+v", n, rec.Handback)
	}
}

func TestConsoleSaysOnceWhenAConversationHasGrownExpensive(t *testing.T) {
	c := testConsole(io.Discard)
	c.WarnAtContext(400_000)
	turn := func(session, class string, prompt int) ledger.Record {
		return ledger.Record{Session: session, Class: class, Backend: "upstream",
			Usage: &ledger.Usage{Input: 0, CacheRead: n(prompt), CacheWrite: n(0)}, Response: &ledger.Response{Model: "claude-opus-5-5"}}
	}
	said := func(rec ledger.Record) []string {
		var out []string
		for _, n := range c.fresh(rec.Session, c.ContextNotes(rec)) {
			out = append(out, fmt.Sprintf("%d %s", n.level, n.text))
		}
		return out
	}

	// Below the size, nothing. Past it, once, set beside what a turn cost
	// when the conversation was small: reads at $0.20 a million tokens.
	for _, p := range []int{60_000, 300_000} {
		if got := said(turn("s1", "main", p)); got != nil {
			t.Errorf("%d tokens: %q", p, got)
		}
	}
	want := "1 this conversation is 450k tokens, and each turn reads all of it from the cache: about $0.09 a turn, against $0.01 when it was 60k. /compact, or a new session, would start it small again"
	if got := said(turn("s1", "main", 450_000)); !slices.Equal(got, []string{want}) {
		t.Errorf("past the size: %q, want %q", got, want)
	}
	if got := said(turn("s1", "main", 520_000)); got != nil {
		t.Errorf("said twice: %q", got)
	}

	// A conversation first seen when already large has nothing to compare.
	if got := said(turn("s2", "main", 450_000)); len(got) != 1 || strings.Contains(got[0], "against") {
		t.Errorf("first seen large: %q", got)
	}
	// Only the main loop's turns to Claude count.
	if got := said(turn("s3", "subagent", 900_000)); got != nil {
		t.Errorf("a subagent: %q", got)
	}
	local := turn("s4", "main", 900_000)
	local.Backend = "local"
	if got := said(local); got != nil {
		t.Errorf("a local answer: %q", got)
	}
	// Turned off, never.
	c.WarnAtContext(0)
	if got := said(turn("s5", "main", 900_000)); got != nil {
		t.Errorf("turned off: %q", got)
	}
}

func TestTheConsoleSaysWhichProviderAnsweredAndWhyNotTheOnesBefore(t *testing.T) {
	ex := consoleExchange(func(ex *proxy.Exchange) {
		ex.Backend, ex.BackendModel = "openai", "gpt-6.1-sol"
		ex.Tried = []proxy.Step{{Backend: "upstream", Sent: true, Why: "upstream answered HTTP 429", Fault: true}}
		ex.Summary = &anthropic.Summary{Model: "gpt-6.1-sol-2026-08-01", StopReason: "end_turn", Complete: true, Usage: anthropic.Usage{Input: 22, Output: 37}}
	})
	var out bytes.Buffer
	testConsole(&out).Request(ex, ledger.FromExchange(ex), exchangeNotes(ex))
	for _, want := range []string{"gpt-6.1-sol-2026-08-01 (openai)", "↳ Claude could not answer (upstream answered HTTP 429), so it went to OpenAI"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("console lacks %q:\n%s", want, out.String())
		}
	}

	passed := consoleExchange(func(ex *proxy.Exchange) {
		ex.Tried = []proxy.Step{
			{Backend: "openai", Why: "the request cannot be translated for OpenAI: tools[0]"},
			{Backend: "local", Model: "qwen/qwen3.8-27b", Why: "qwen/qwen3.8-27b had 1 requests in flight, its limit, for 0s", Cause: proxy.CauseBusy},
		}
	})
	notes := exchangeNotes(passed)
	if len(notes) != 1 || notes[0].level != info || notes[0].once == "" ||
		notes[0].text != "OpenAI was passed over (the request cannot be translated for OpenAI: tools[0]); the local model was passed over (qwen/qwen3.8-27b had 1 requests in flight, its limit, for 0s), so it went to Claude; next: "+proxy.CauseHint(proxy.CauseBusy) {
		t.Errorf("notes = %+v", notes)
	}
}

// OpenAI's per-minute limits are said only when one is nearly used up, and
// then as OpenAI's, beside Claude's (#382).
func TestOpenAIsLimitsAreNotedOnlyWhenNearlyUsedUp(t *testing.T) {
	c := testConsole(io.Discard)
	texts := func(notes []note) (out []string) {
		for _, n := range notes {
			out = append(out, n.text)
		}
		return out
	}
	q := func(used float64) *anthropic.Quota {
		return &anthropic.Quota{Windows: map[string]anthropic.QuotaWindow{openai.QuotaTokens: {Utilization: used}}}
	}
	if got := texts(c.QuotaNotes(q(0.3))); len(got) != 0 {
		t.Errorf("notes at 30%%: %q", got)
	}
	if got := texts(c.QuotaNotes(q(0.5))); len(got) != 0 {
		t.Errorf("notes at 50%%: %q", got)
	}
	got := texts(c.QuotaNotes(&anthropic.Quota{Windows: map[string]anthropic.QuotaWindow{openai.QuotaTokens: {Utilization: 1, Status: "rejected"}}}))
	if len(got) != 1 || got[0] != "OpenAI per-minute token limit 100% used; OpenAI is refusing requests until then" {
		t.Errorf("notes at the limit: %q", got)
	}
}

func TestTheCodexCLIsTurnsAreShownAsItsOwn(t *testing.T) {
	plain := func(_ style, s string) string { return s }
	codexTurn := func(class string) proxy.Exchange {
		return consoleExchange(func(ex *proxy.Exchange) {
			ex.Path, ex.Backend, ex.Duration = "/openai/v1/responses", "openai", 4200*time.Millisecond
			ex.Header = http.Header{"Originator": {"codex_cli_rs"}, "Version": {"0.163.0"}}
			if class == "review" {
				ex.Header.Set("x-openai-subagent", "review")
			}
			ex.RequestBody = []byte(`{"model":"gpt-6.1-sol","input":"hi","client_metadata":{"x-codex-turn-metadata":"{\"request_kind\":\"turn\"}"}}`)
			ex.Summary = &anthropic.Summary{Model: "gpt-6.1-sol", StopReason: "end_turn", Complete: true,
				Usage: anthropic.Usage{Input: 1000, Output: 300, CacheRead: n(8000), CacheWrite: n(0)}}
		})
	}
	for class, want := range map[string]string{
		"main":   "main       gpt-6.1-sol (codex)     ✓ 4.2s    answered",
		"review": "review     gpt-6.1-sol (codex)     ✓ 4.2s    answered",
	} {
		ex := codexTurn(class)
		rec := ledger.FromExchange(ex)
		if got := formatRequest(ex, rec, nil, ledger.DefaultPrices, plain); !strings.HasPrefix(got, want) || !strings.Contains(got, "$") {
			t.Errorf("%s:\n got %q\nwant %q…, priced", class, got, want)
		}
	}

	c := NewConsole(io.Discard, false, ledger.DefaultPrices)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.Local)
	c.now = func() time.Time { return now }
	notes := c.QuotaNotes(&anthropic.Quota{Windows: map[string]anthropic.QuotaWindow{"chatgpt.5h": {Utilization: 1, Status: "rejected", Resets: now.Add(time.Hour)}}})
	if len(notes) != 1 || notes[0].text != "ChatGPT five-hour limit 100% used, resets at 13:00; ChatGPT is refusing requests until then" {
		t.Errorf("notes %+v", notes)
	}
}
