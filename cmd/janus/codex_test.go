package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestFakeCodex is not a test: it is the stand-in for the Codex CLI that
// janus codex and doctor run in the tests below. Asked for its login
// status or its version, it answers from JANUS_FAKE_CODEX_LOGIN and
// JANUS_FAKE_CODEX_VERSION as the real CLI does, on stderr and stdout;
// otherwise it reports its arguments and exits with JANUS_FAKE_EXIT.
func TestFakeCodex(t *testing.T) {
	if os.Getenv("JANUS_FAKE_CODEX") == "" {
		t.Skip("run by the janus codex tests")
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	switch {
	case slices.Equal(args, []string{"login", "status"}):
		report := os.Getenv("JANUS_FAKE_CODEX_LOGIN")
		fmt.Fprintln(os.Stderr, report)
		if report == "Not logged in" {
			os.Exit(1)
		}
		os.Exit(0)
	case slices.Equal(args, []string{"--version"}):
		fmt.Println("codex-cli " + os.Getenv("JANUS_FAKE_CODEX_VERSION"))
		os.Exit(0)
	}
	fmt.Printf("args=%q\n", args)
	code, _ := strconv.Atoi(os.Getenv("JANUS_FAKE_EXIT"))
	os.Exit(code)
}

// fakeCodex makes codexProgram the stand-in, with the login it reports.
func fakeCodex(t *testing.T, login string) {
	t.Helper()
	saved := codexProgram
	codexProgram = []string{os.Args[0], "-test.run=^TestFakeCodex$", "--"}
	t.Cleanup(func() { codexProgram = saved })
	t.Setenv("JANUS_FAKE_CODEX", "1")
	t.Setenv("JANUS_FAKE_CODEX_LOGIN", login)
}

// launchCodex runs janus codex with the stand-in Codex CLI signed in as
// login, and a config listening on listen with the guard and the ChatGPT
// path on or off.
func launchCodex(t *testing.T, login, listen string, guard, chatgpt bool, args ...string) (out string, code int, ran bool) {
	t.Helper()
	fakeCodex(t, login)
	dir := t.TempDir()
	cfg := map[string]any{"listen": listen, "logging": map[string]any{"dir": filepath.Join(dir, "logs")},
		"features": map[string]any{"guard": guard}, "codex": map[string]any{"chatgpt": chatgpt}}
	data, _ := json.Marshal(cfg)
	path := filepath.Join(dir, "janus.config.json")
	os.WriteFile(path, data, 0o600)

	var stdout, stderr bytes.Buffer
	code = run(append([]string{"codex", "-config", path}, args...), &stdout, &stderr)
	return stdout.String() + stderr.String(), code, strings.Contains(stdout.String(), "args=")
}

func TestJanusCodexPointsAnAPIKeyAtTheOpenAIPath(t *testing.T) {
	addr := listening(t)
	t.Setenv("JANUS_FAKE_EXIT", "3")
	out, code, ran := launchCodex(t, "Logged in using an API key - sk-proj-***ABCDE", addr, true, false, "exec", "fix it")
	if !ran || code != 3 {
		t.Fatalf("exit %d, ran %v; want the Codex CLI run and its exit code 3 passed on:\n%s", code, ran, out)
	}
	want := fmt.Sprintf(`args=["-c" "openai_base_url=\"http://%s/openai/v1\"" "-c" "features.enable_request_compression=false" "exec" "fix it"]`, addr)
	if !strings.Contains(out, want) {
		t.Errorf("got %s\nwant %s", out, want)
	}
	if strings.Contains(out, "ABCDE") {
		t.Errorf("janus codex repeated the login report, which holds part of the key:\n%s", out)
	}
}

func TestJanusCodexPointsAChatGPTSignInAtTheChatGPTPathOnlyWhenAllowed(t *testing.T) {
	addr := listening(t)
	out, code, ran := launchCodex(t, "Logged in using ChatGPT", addr, false, true)
	want := fmt.Sprintf(`"openai_base_url=\"http://%s/chatgpt/backend-api/codex\""`, addr)
	if !ran || code != 0 || !strings.Contains(out, want) {
		t.Errorf("with codex.chatgpt on: exit %d, ran %v; want %s in:\n%s", code, ran, want, out)
	}

	out, code, ran = launchCodex(t, "Logged in using ChatGPT", addr, false, false)
	if ran || code != 1 || !strings.Contains(out, "codex.chatgpt is off") {
		t.Errorf("with codex.chatgpt off: exit %d, ran %v; want a refusal naming codex.chatgpt:\n%s", code, ran, out)
	}
}

func TestJanusCodexRefusesLoginsItHasNoPathFor(t *testing.T) {
	addr := listening(t)
	for report, says := range map[string]string{
		"Not logged in":                                  "Run codex login",
		"Logged in using Amazon Bedrock API key":         "other than an API key or ChatGPT",
		"Logged in using access token":                   "other than an API key or ChatGPT",
		"Something a newer Codex CLI says - sk-abc12345": "did not say",
	} {
		out, code, ran := launchCodex(t, report, addr, false, true)
		if ran || code != 1 || !strings.Contains(out, says) {
			t.Errorf("%q: exit %d, ran %v; want a refusal saying %q:\n%s", report, code, ran, says, out)
		}
		if strings.Contains(out, "abc12345") {
			t.Errorf("%q: janus codex repeated a report it did not recognise:\n%s", report, out)
		}
	}
}

func TestJanusCodexRunsSigningInAsItIs(t *testing.T) {
	// Signing in has to work before there is a login to ask about, and
	// does not need janus.
	out, code, ran := launchCodex(t, "Not logged in", listening(t), true, false, "login", "--with-api-key")
	if !ran || code != 0 || !strings.Contains(out, `args=["login" "--with-api-key"]`) {
		t.Errorf("exit %d, ran %v; want codex login run unchanged:\n%s", code, ran, out)
	}
}

func TestJanusCodexGoesDirectWhenJanusIsDown(t *testing.T) {
	out, code, ran := launchCodex(t, "Logged in using ChatGPT", refused(), false, false, "exec", "hi")
	if !ran || code != 0 {
		t.Fatalf("exit %d, ran %v:\n%s", code, ran, out)
	}
	for _, want := range []string{`args=["exec" "hi"]`, "going straight\nto OpenAI"} {
		if !strings.Contains(out, want) {
			t.Errorf("output is missing %q:\n%s", want, out)
		}
	}
}

func TestJanusCodexRefusesWhenJanusIsDownAndTheGuardIsOn(t *testing.T) {
	out, code, ran := launchCodex(t, "Logged in using an API key - sk-***", refused(), true, false)
	if ran || code != 1 || !strings.Contains(out, "the guard is on") {
		t.Errorf("exit %d, ran %v; want a refusal naming the guard:\n%s", code, ran, out)
	}
}

func TestJanusCodexRequireRefusesWhenJanusIsDown(t *testing.T) {
	out, code, ran := launchCodex(t, "Logged in using an API key - sk-***", refused(), false, false, "-require")
	if ran || code != 1 || !strings.Contains(out, "-require was given") {
		t.Errorf("exit %d, ran %v:\n%s", code, ran, out)
	}
	if _, code, ran := launchCodex(t, "Logged in using an API key - sk-***", listening(t), false, false, "-require"); !ran || code != 0 {
		t.Errorf("with janus up, -require: exit %d, ran %v", code, ran)
	}
}

func TestDoctorSaysWhetherTheCodexCLIWasTested(t *testing.T) {
	fakeCodex(t, "")
	for version, want := range map[string]string{
		"0.163.0": "ok",
		"0.999.0": "warn",
		"0.1.0":   "warn",
		"":        "warn",
	} {
		t.Setenv("JANUS_FAKE_CODEX_VERSION", version)
		if f := checkCodex(); f.level != want {
			t.Errorf("Codex CLI %q: %s %q, want %s", version, f.level, f.detail, want)
		}
	}

	codexProgram = []string{filepath.Join(t.TempDir(), "no-codex-here")}
	if f := checkCodex(); f.level != "ok" || !strings.Contains(f.detail, "not on the PATH") {
		t.Errorf("no Codex CLI: %s %q; want ok, saying it is not installed", f.level, f.detail)
	}
}
