package guard

import (
	"encoding/json"
	"strings"
	"testing"
)

// codexPolicy protects what the Codex CLI's local-only tests reach for.
func codexPolicy(t *testing.T) *Policy {
	t.Helper()
	p, err := NewPolicy([]string{"secrets/**", ".env*"}, []string{"COMPANY CONFIDENTIAL"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// localOnlyTurn is a request in the Codex CLI's shape, with the items given.
func localOnlyTurn(t *testing.T, items ...any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"model": "gpt-6.1-sol", "instructions": "You are Codex.", "input": items, "stream": true})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func call(id, name string, args map[string]any) map[string]any {
	encoded, _ := json.Marshal(args)
	return map[string]any{"type": "function_call", "call_id": id, "name": name, "arguments": string(encoded)}
}

func output(id string, text any) map[string]any {
	return map[string]any{"type": "function_call_output", "call_id": id, "output": text}
}

func userText(text string) map[string]any {
	return map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": text}}}
}

// withheld runs WithholdResponses and fails the test on an error.
func withheld(t *testing.T, p *Policy, body []byte) (string, int) {
	t.Helper()
	out, n, err := p.WithholdResponses(body)
	if err != nil {
		t.Fatalf("WithholdResponses: %v", err)
	}
	return string(out), n
}

func TestACodexCommandThatReadsAProtectedFileHasItsOutputWithheld(t *testing.T) {
	p := codexPolicy(t)
	body := localOnlyTurn(t,
		call("c1", "exec_command", map[string]any{"cmd": "cat secrets/db.yaml", "workdir": "/app"}),
		output("c1", "password: hunter2-db"),
		call("c2", "exec_command", map[string]any{"cmd": "ls"}),
		output("c2", "README.md\nsecrets"),
		call("c3", "view_image", map[string]any{"path": "secrets/badge.png"}),
		output("c3", []any{map[string]any{"type": "input_image", "image_url": "data:image/png;base64,AAAA"}}),
		map[string]any{"type": "local_shell_call", "call_id": "c4", "action": map[string]any{"type": "exec", "command": []string{"bash", "-lc", "head .env.local"}}},
		map[string]any{"type": "function_call_output", "call_id": "c4", "output": "API_TOKEN=from-the-env-file"},
	)
	out, n := withheld(t, p, body)
	for _, gone := range []string{"hunter2-db", "AAAA", "from-the-env-file"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q was sent:\n%s", gone, out)
		}
	}
	if n != 3 || !strings.Contains(out, "README.md\\nsecrets") || !strings.Contains(out, `exec_command read secrets/db.yaml, which \"secrets/**\" makes local-only`) {
		t.Errorf("withheld %d, want 3, with the listing kept and the reason given:\n%s", n, out)
	}
}

func TestWhatACodexCommandReadsLaterFromAProtectedSessionIsWithheld(t *testing.T) {
	p := codexPolicy(t)
	body := localOnlyTurn(t,
		call("c1", "exec_command", map[string]any{"cmd": "tail -f secrets/app.log", "yield_time_ms": 1000}),
		output("c1", "Chunk ID: a1\nWall time: 1.0000 seconds\nProcess running with session ID 7\nOutput:\nfirst line"),
		call("c2", "write_stdin", map[string]any{"session_id": 7, "chars": ""}),
		output("c2", "Wall time: 5.0000 seconds\nProcess running with session ID 7\nOutput:\nsecond protected line"),
		call("c3", "write_stdin", map[string]any{"session_id": 8, "chars": ""}),
		output("c3", "another session's line"),
	)
	out, _ := withheld(t, p, body)
	if strings.Contains(out, "first line") || strings.Contains(out, "second protected line") {
		t.Errorf("a protected session's output was sent:\n%s", out)
	}
	if !strings.Contains(out, "another session's line") {
		t.Errorf("another session's output was withheld:\n%s", out)
	}
}

func TestAPatchToAProtectedFileIsWithheldWithItsOutput(t *testing.T) {
	p := codexPolicy(t)
	body := localOnlyTurn(t,
		map[string]any{"type": "custom_tool_call", "call_id": "p1", "name": "apply_patch",
			"input": "*** Begin Patch\n*** Update File: secrets/db.yaml\n@@\n-password: old-db-password\n+password: new-db-password\n*** End Patch"},
		map[string]any{"type": "custom_tool_call_output", "call_id": "p1", "output": "Success. Updated secrets/db.yaml"},
		map[string]any{"type": "custom_tool_call", "call_id": "p2", "name": "apply_patch",
			"input": "*** Begin Patch\n*** Add File: notes.md\n+Rotate secrets/db.yaml monthly.\n*** End Patch"},
	)
	out, n := withheld(t, p, body)
	if strings.Contains(out, "db-password") || strings.Contains(out, "Success.") || n != 2 {
		t.Errorf("withheld %d, want the patch and its output:\n%s", n, out)
	}
	if !strings.Contains(out, "Rotate secrets/db.yaml monthly.") {
		t.Errorf("a patch that only mentions a protected file was withheld:\n%s", out)
	}
}

func TestAMentionInACodexCommandsDataIsNotARead(t *testing.T) {
	p := codexPolicy(t)
	body := localOnlyTurn(t,
		call("c1", "exec_command", map[string]any{"cmd": "cat > notes.md <<'EOF'\nNever commit secrets/db.yaml\nEOF"}),
		output("c1", "kept"),
		call("c2", "shell", map[string]any{"command": []string{"bash", "-lc", "rg 'secrets/' src"}}),
		output("c2", "also kept"),
	)
	if out, n := withheld(t, p, body); n != 0 || out != string(body) {
		t.Errorf("withheld %d from commands that only mention a protected path:\n%s", n, out)
	}
}

func TestACommandTheUserRanThatReadAProtectedFileIsWithheld(t *testing.T) {
	p := codexPolicy(t)
	ran := "<user_shell_command>\n<command>\ncat .env\n</command>\n<result>\nExit code: 0\nDuration: 0.0100 seconds\nOutput:\nAPI_TOKEN=typed-by-hand\n</result>\n</user_shell_command>"
	other := "<user_shell_command>\n<command>\nrg TODO\n</command>\n<result>\nExit code: 0\nDuration: 0.0100 seconds\nOutput:\nsecrets/plan.md:12: TODO merge on the ninth\nsrc/a.go:3: TODO tidy\n</result>\n</user_shell_command>"
	out, _ := withheld(t, p, localOnlyTurn(t, userText(ran), userText(other)))
	if strings.Contains(out, "typed-by-hand") || strings.Contains(out, "merge on the ninth") {
		t.Errorf("a command the user ran sent protected content:\n%s", out)
	}
	if !strings.Contains(out, "TODO tidy") {
		t.Errorf("the rest of a search the user ran was withheld:\n%s", out)
	}
}

func TestMarkedTextInACodexRequestIsWithheld(t *testing.T) {
	p := codexPolicy(t)
	body := localOnlyTurn(t,
		userText("COMPANY CONFIDENTIAL: the bid is four million"),
		map[string]any{"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "COMPANY CONFIDENTIAL plan recalled"}}, "encrypted_content": "gAAAAB-opaque"},
		call("c1", "exec_command", map[string]any{"cmd": "cat docs/plan.md"}),
		output("c1", "COMPANY CONFIDENTIAL\nlayoffs in the west"),
		map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Done."}}},
	)
	out, n := withheld(t, p, body)
	for _, gone := range []string{"four million", "plan recalled", "layoffs"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q was sent:\n%s", gone, out)
		}
	}
	if n != 3 || !strings.Contains(out, "gAAAAB-opaque") || !strings.Contains(out, "Done.") {
		t.Errorf("withheld %d, want 3, with everything else kept:\n%s", n, out)
	}

	s, n := withheld(t, p, []byte(`{"model":"m","input":"COMPANY CONFIDENTIAL: hi"}`))
	if n != 1 || strings.Contains(s, ": hi") {
		t.Errorf("a string input with a marker: withheld %d:\n%s", n, s)
	}
}

func TestASearchQuotingAProtectedFileLosesOnlyThoseLines(t *testing.T) {
	p := codexPolicy(t)
	body := localOnlyTurn(t,
		call("c1", "exec_command", map[string]any{"cmd": "rg -n merger ."}),
		output("c1", "secrets/board.md:3:the merger closes on the ninth\nsrc/news.go:9:// merger notes go elsewhere"),
	)
	out, n := withheld(t, p, body)
	if n != 1 || strings.Contains(out, "closes on the ninth") || !strings.Contains(out, "merger notes go elsewhere") {
		t.Errorf("withheld %d:\n%s", n, out)
	}
	m, _ := p.CheckResponses(body)
	if len(m.Reasons) != 0 || len(m.Quoted) != 1 {
		t.Errorf("a quoting search made the request local-only: %+v", m)
	}
}

func TestWithholdingACodexRequestKeepsEveryOtherByte(t *testing.T) {
	p := codexPolicy(t)
	// Spacing and escapes the CLI might send, which re-encoding would lose.
	body := []byte(`{"model":"gpt-6.1-sol",  "input":[ {"type":"message","role":"user","content":[{"type":"input_text","text":"fix \u003cdiv\u003e"}]},
  {"type":"function_call","call_id":"c1","name":"exec_command","arguments":"{\"cmd\":\"cat secrets/x\"}"},
  {"type":"function_call_output","call_id":"c1","output":"top secret"} ], "stream":true}`)
	out, n := withheld(t, p, body)
	if n != 1 || strings.Contains(out, "top secret") {
		t.Fatalf("withheld %d:\n%s", n, out)
	}
	cut := strings.Index(string(body), `{"type":"function_call_output"`)
	if !strings.HasPrefix(out, string(body[:cut])) || !strings.HasSuffix(out, ` ], "stream":true}`) {
		t.Errorf("bytes outside the withheld item changed:\n%s", out)
	}
	again, n2 := withheld(t, p, []byte(out))
	if again != out || n2 != 0 {
		t.Errorf("withholding again changed the request (%d):\n%s", n2, again)
	}
	if next, _ := withheld(t, p, body); next != out {
		t.Errorf("the same request came out differently:\n%s\n%s", out, next)
	}
}

func TestACodexRequestThePolicyCannotReadIsNotSent(t *testing.T) {
	p := codexPolicy(t)
	for name, body := range map[string]string{
		"a memory summary":            `{"traces":[{"text":"cat secrets/x"}]}`,
		"not JSON":                    `{"input":[`,
		"two inputs":                  `{"input":[],"input":[]}`,
		"an input by another case":    `{"input":[],"Input":[{"type":"message","content":"COMPANY CONFIDENTIAL"}]}`,
		"marked instructions":         `{"instructions":"COMPANY CONFIDENTIAL","input":[]}`,
		"a marker in an unknown item": `{"input":[{"type":"web_search_call","action":{"query":"COMPANY CONFIDENTIAL"}}]}`,
	} {
		if _, _, err := p.WithholdResponses([]byte(body)); err == nil {
			t.Errorf("%s: withheld without an error", name)
		}
	}
	if out, n, err := p.WithholdResponses(nil); err != nil || n != 0 || len(out) != 0 {
		t.Errorf("an empty body: %q %d %v", out, n, err)
	}
}

func TestKeepFromCoversTheCodexCLIsRequests(t *testing.T) {
	k := NewKeepFrom()
	if err := k.Add("openai", []string{"secrets/**"}, nil, false); err != nil {
		t.Fatal(err)
	}
	read := localOnlyTurn(t, call("c1", "exec_command", map[string]any{"cmd": "cat secrets/x"}), output("c1", "x"))
	if why := k.BarredResponses("openai", read); !strings.Contains(why, "guard.keepFrom.openai") {
		t.Errorf("a request that read a protected file may go to openai: %q", why)
	}
	if why := k.BarredResponses("openai", localOnlyTurn(t, userText("hello"))); why != "" {
		t.Errorf("a plain request was barred: %q", why)
	}
	if why := k.BarredResponses("openai", []byte(`{"traces":[]}`)); why == "" {
		t.Error("a request that cannot be checked was not barred")
	}
}
