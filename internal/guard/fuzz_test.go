package guard

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"unicode/utf8"
)

// However the text around a placeholder is cut into stream events, and
// however the stream is read, the secret comes back whole and nothing
// else changes.
func FuzzRestoreAnyCut(f *testing.F) {
	f.Add("Use ", " for the deploy.", uint8(3), uint8(9), uint8(2), false)
	f.Add("", "", uint8(0), uint8(0), uint8(0), true)
	f.Add("a\n\"quoted\"\\", " é ✓", uint8(200), uint8(1), uint8(17), true)
	f.Fuzz(func(t *testing.T, before, after string, cut1, cut2, readSize uint8, twice bool) {
		// Text that itself names a placeholder is another case: the model
		// repeating one Janus never issued is meant to stop the stream.
		if strings.Contains(strings.ToUpper(before+after), placeholderPrefix[:6]) {
			return
		}
		// A stream carries text as JSON strings, which cannot hold invalid
		// UTF-8; the test's own encoding would change such text before the
		// restorer saw it.
		if !utf8.ValidString(before) || !utf8.ValidString(after) {
			return
		}
		r := NewRedactor(&Detector{})
		key := positives()[3]
		rd, err := r.Redact(body(t, "sys", user(textBlock(key.text))))
		if err != nil {
			t.Fatal(err)
		}
		token := r.placeholder(key.want)
		full := before + token + after
		if twice {
			full += token
		}
		want := strings.ReplaceAll(full, token, key.want)

		a, b := int(cut1)%(len(full)+1), int(cut2)%(len(full)+1)
		if a > b {
			a, b = b, a
		}
		// Each piece of a stream is a JSON string of whole characters, so a
		// cut falls between characters, never inside one.
		for a > 0 && a < len(full) && !utf8.RuneStart(full[a]) {
			a--
		}
		for b > 0 && b < len(full) && !utf8.RuneStart(full[b]) {
			b--
		}
		var src io.Reader = strings.NewReader(sse("text_delta", "text", full[:a], full[a:b], full[b:]))
		if readSize%4 == 0 {
			src = iotest.OneByteReader(src)
		} else {
			src = iotest.HalfReader(src)
		}
		restorer := rd.Restore(io.NopCloser(src))
		out, err := io.ReadAll(restorer)
		if err != nil {
			t.Fatal(err)
		}
		got, sawError := joined(t, string(out))
		if got != want || sawError || restorer.Err != nil {
			t.Fatalf("cuts at %d and %d of %q: got %q, error event %v, err %v", a, b, full, got, sawError, restorer.Err)
		}
		if strings.Contains(string(out), placeholderPrefix) {
			t.Fatalf("a placeholder reached the client: %s", out)
		}
	})
}

// However a Responses answer's text and a call's arguments are cut into
// deltas, and however the stream is read, the Codex CLI gets the secret
// back whole in both, in the deltas and in the done events alike.
func FuzzRestoreResponsesAnyCut(f *testing.F) {
	f.Add("Use ", " for the deploy.", uint8(3), uint8(9), uint8(2), false)
	f.Add("", "", uint8(0), uint8(0), uint8(0), true)
	f.Add("a\n\"quoted\"\\", " é ✓", uint8(200), uint8(1), uint8(17), true)
	f.Fuzz(func(t *testing.T, before, after string, cut1, cut2, readSize uint8, twice bool) {
		if strings.Contains(strings.ToUpper(before+after), placeholderPrefix[:6]) || !utf8.ValidString(before) || !utf8.ValidString(after) {
			return // as in FuzzRestoreAnyCut
		}
		secret := `Zq"8\Lp` + "q7Rz2Lp9XvB4"
		rd, token := codexRedaction(t, secret)
		full := before + token + after
		if twice {
			full += token
		}
		want := strings.ReplaceAll(full, token, secret)
		args := string(encodeString(full))
		wantArgs := string(encodeString(want))

		cutAt := func(s string, c uint8) int {
			at := int(c) % (len(s) + 1)
			for at > 0 && at < len(s) && !utf8.RuneStart(s[at]) {
				at--
			}
			return at
		}
		a, b := cutAt(full, cut1), cutAt(args, cut2)
		var src io.Reader = strings.NewReader(responsesStream([]string{full[:a], full[a:]}, []string{args[:b], args[b:]}))
		if readSize%4 == 0 {
			src = iotest.OneByteReader(src)
		} else {
			src = iotest.HalfReader(src)
		}
		out, err := io.ReadAll(rd.RestoreResponses(io.NopCloser(src)))
		if err != nil {
			t.Fatal(err)
		}
		got := readResponses(t, string(out))
		if got.failed || got.deltaText != want || got.doneText != want || got.deltaArgs != wantArgs || got.doneArgs != wantArgs {
			t.Fatalf("text %q / %q, arguments %q / %q, failed %v; want %q and %q", got.deltaText, got.doneText, got.deltaArgs, got.doneArgs, got.failed, want, wantArgs)
		}
	})
}

// Whatever the Codex CLI sends, the guard either refuses it or sends it
// with no known secret left in any text it carries.
func FuzzRedactResponses(f *testing.F) {
	secret := "Zq8Lp" + "q7Rz2Lp9XvB4"
	for _, seed := range []string{
		`{"input":"the key: ` + secret + `"}`,
		`{"instructions":"x","input":[{"type":"function_call","arguments":"{\"t\":\"` + secret + `\"}"}]}`,
		`{"input":[{"type":"message","content":[{"type":"input_text","text":"` + secret + `"}]}],"client_metadata":{"k":"` + secret + `"}}`,
		`{"input":"Z` + secret[1:] + `"}`,
		`[]`, `{}`, ``, `{"a":`,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		r := NewRedactor(&Detector{})
		r.known[secret] = "test"
		rd, err := r.RedactResponses(body)
		if err != nil {
			return
		}
		var all strings.Builder
		if err := responsesTexts(rd.Body, func(_, text string) { all.WriteString(text) }); err != nil && len(bytes.TrimSpace(rd.Body)) > 0 {
			t.Fatalf("what is sent does not read: %v", err)
		}
		if strings.Contains(all.String(), secret) {
			t.Fatalf("the secret is still in the text of %q", rd.Body)
		}
	})
}

// FuzzWithholdResponses holds the local-only policy for the Codex CLI's
// requests (#485) to its promises on any body: what it sends is JSON,
// withholding again changes nothing, the same request always comes out
// the same, and a request with nothing to withhold goes as it came.
func FuzzWithholdResponses(f *testing.F) {
	for _, seed := range []string{
		`{"input":"COMPANY CONFIDENTIAL"}`,
		`{"input":[{"type":"function_call","call_id":"c","name":"exec_command","arguments":"{\"cmd\":\"cat secrets/x\"}"},{"type":"function_call_output","call_id":"c","output":"Process running with session ID 3"},{"type":"function_call","call_id":"d","name":"write_stdin","arguments":"{\"session_id\":3}"},{"type":"function_call_output","call_id":"d","output":[{"type":"input_text","text":"x"}]}]}`,
		`{"input":[{"type":"custom_tool_call","call_id":"p","name":"apply_patch","input":"*** Begin Patch\n*** Update File: .env\n+A=1\n*** End Patch"},{"type":"custom_tool_call_output","call_id":"p","output":"ok"}]}`,
		`{"input":[{"role":"user","content":"<user_shell_command>\n<command>\nrg x\n</command>\nsecrets/a:1:x\n"}]}`,
		`{"input":[{"type":"reasoning","summary":[{"type":"summary_text","text":"COMPANY CONFIDENTIAL"}]}]}`,
		`{"input":[{"type":"function_call_output","call_id":"q","output":"secrets/a.md:2:quoted\nsrc/b:1:kept"}]}`,
		`[]`, `{}`, ``, `{"input":[`, `{"input":null}`,
	} {
		f.Add([]byte(seed))
	}
	p, err := NewPolicy([]string{"secrets/**", ".env*"}, []string{"COMPANY CONFIDENTIAL"})
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		out, withheld, err := p.WithholdResponses(body)
		if err != nil {
			return
		}
		if withheld == 0 && !bytes.Equal(out, body) {
			t.Fatalf("nothing was withheld, but the body changed:\n%q\n%q", body, out)
		}
		if len(bytes.TrimSpace(out)) > 0 && !json.Valid(out) {
			t.Fatalf("what would be sent is not JSON: %q", out)
		}
		again, n, err := p.WithholdResponses(out)
		if err != nil || n != 0 || !bytes.Equal(again, out) {
			t.Fatalf("withholding again: %d, %v:\n%q\n%q", n, err, out, again)
		}
		if next, _, _ := p.WithholdResponses(body); !bytes.Equal(next, out) {
			t.Fatalf("the same request came out differently:\n%q\n%q", out, next)
		}
	})
}
