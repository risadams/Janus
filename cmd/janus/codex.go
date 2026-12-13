// codex.go is `janus codex`: it runs OpenAI's Codex CLI through Janus when
// Janus is up, as `janus claude` does Claude Code, and decides what to do
// when it is not (#393). The CLI is pointed at Janus on its command line,
// with -c settings, so its own config.toml is never changed and a stopped
// Janus never strands it.

package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"github.com/risadams/janus/internal/config"
	"github.com/risadams/janus/internal/route"
	"github.com/risadams/janus/internal/update"
)

// codexProgram is the command janus codex runs, with any arguments that
// come before the user's. Tests replace it with a stand-in.
var codexProgram = []string{"codex"}

// loginStatusTimeout is how long janus codex waits for
// `codex login status`, which reads the CLI's stored login and sends
// nothing anywhere.
const loginStatusTimeout = 15 * time.Second

// codexLogin is the kind of login the Codex CLI has, as
// `codex login status` reports it.
type codexLogin int

const (
	// loginUnknown is a report janus codex does not recognise.
	loginUnknown codexLogin = iota
	// loginNone is no login at all.
	loginNone
	// loginAPIKey is an OpenAI API key.
	loginAPIKey
	// loginChatGPT is a ChatGPT sign-in.
	loginChatGPT
	// loginOther is a login Janus has no path for, such as an access
	// token or Amazon Bedrock.
	loginOther
)

// codexPassThrough are the Codex CLI's first arguments that send no model
// turns, run as they are without asking which login is in use: signing in
// must work before there is a login to ask about.
var codexPassThrough = map[string]bool{
	"login": true, "logout": true, "help": true, "completion": true,
	"-h": true, "--help": true, "-V": true, "--version": true,
}

func runCodex(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	const name = "janus codex"
	ours, theirs := splitArgs(args, []string{"config"}, []string{"require"})
	fs := newFlagSet(name, stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: %s [-config file] [-require] [--] [codex arguments]\n\n", name)
		fmt.Fprintf(stderr, ""+
			"Runs OpenAI's Codex CLI through Janus if Janus is answering on its listen\n"+
			"address, on the path for the CLI's login: an API key, or a ChatGPT sign-in\n"+
			"when codex.chatgpt is on. If Janus is not answering, runs the Codex CLI\n"+
			"directly, unless the guard is on or -require is given. Arguments after\n"+
			"janus's own go to codex unchanged; for the Codex CLI's help, run\n"+
			"janus codex -- --help.\n\n")
		fs.PrintDefaults()
	}
	configPath := fs.String("config", config.DefaultPath, "path to the config file")
	require := fs.Bool("require", false, "refuse to run the Codex CLI when Janus is not answering")
	if err := fs.Parse(ours); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	// Read, not Load: starting the Codex CLI must not write a config file.
	cfg, err := config.Read(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, name+": %v\n", err)
		return 1
	}
	cfg = config.Apply(cfg, config.Overrides{}, os.Getenv)
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(stderr, name+": %s has problems:\n%v\n", *configPath, err)
		return 1
	}

	path, err := exec.LookPath(codexProgram[0])
	if err != nil {
		fmt.Fprintf(stderr, name+": cannot find the Codex CLI (%q) on the PATH: %v\n", codexProgram[0], err)
		return 1
	}

	var settings []string
	switch {
	case len(theirs) > 0 && codexPassThrough[theirs[0]]:
	case up(cfg.Listen):
		login := codexLoginOf(path)
		var prefix string
		switch login {
		case loginAPIKey:
			prefix = route.CodexOpenAIPath
		case loginChatGPT:
			if !cfg.Codex.ChatGPT {
				fmt.Fprintf(stderr, name+": the Codex CLI is signed in with ChatGPT, and codex.chatgpt is off in %s,\n"+
					"so janus would refuse its requests. Sign in with an API key\n"+
					"(codex login --with-api-key), or turn codex.chatgpt on; whether OpenAI's terms\n"+
					"allow a ChatGPT plan's traffic through a local proxy is not settled.\n", *configPath)
				return 1
			}
			prefix = route.CodexChatGPTPath
		case loginNone:
			fmt.Fprintf(stderr, name+": the Codex CLI is not signed in. Run codex login, then this again.\n")
			return 1
		case loginOther:
			fmt.Fprintf(stderr, name+": the Codex CLI is signed in some way other than an API key or ChatGPT,\n"+
				"and janus passes through only those two. Run codex login status to see which,\n"+
				"and sign in with an API key (codex login --with-api-key) to go through janus.\n")
			return 1
		default:
			// The report is never shown: for an API key it holds part of
			// the key.
			fmt.Fprintf(stderr, name+": codex login status did not say whether the Codex CLI uses an API key\n"+
				"or ChatGPT, so janus does not know which path to give it. Run codex login status\n"+
				"to see why. This Codex CLI may be newer than janus knows; see janus doctor.\n")
			return 1
		}
		settings = []string{
			"-c", fmt.Sprintf("openai_base_url=%q", clientURL(cfg.Listen)+prefix),
			// The guard cannot read zstd, which the CLI compresses a
			// ChatGPT sign-in's requests with (docs/research/codex-cli.md).
			"-c", "features.enable_request_compression=false",
		}
	default:
		switch {
		case cfg.Features.Guard:
			fmt.Fprintf(stderr, name+": janus is not answering on %s, and the guard is on in %s.\n"+
				"Going straight to OpenAI would send what the guard keeps back, so the Codex CLI\n"+
				"was not started. Start janus, then run this again.\n", cfg.Listen, *configPath)
			return 1
		case *require:
			fmt.Fprintf(stderr, name+": janus is not answering on %s, and -require was given.\n"+
				"Start janus, then run this again.\n", cfg.Listen)
			return 1
		}
		fmt.Fprintf(stderr, name+": janus is not answering on %s, so the Codex CLI is going straight\n"+
			"to OpenAI and this session will not be in the ledger. Start janus to change that.\n", cfg.Listen)
	}

	argv := append(append(append([]string(nil), codexProgram[1:]...), settings...), theirs...)
	cmd := exec.Command(path, argv...) // #nosec G204 G702 -- running the Codex CLI the user asked for, with their arguments, is what janus codex is for
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr

	// Ctrl-C reaches the Codex CLI directly, from the terminal. Janus
	// waits for it to decide what to do rather than dying underneath it.
	signal.Ignore(os.Interrupt)
	defer signal.Reset(os.Interrupt)
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		return exit.ExitCode()
	case err != nil:
		fmt.Fprintf(stderr, name+": %v\n", err)
		return 1
	}
	return 0
}

// codexLoginOf asks the Codex CLI at path which login it has, with
// `codex login status`, which reads the stored login and sends nothing.
func codexLoginOf(path string) codexLogin {
	ctx, cancel := context.WithTimeout(context.Background(), loginStatusTimeout)
	defer cancel()
	argv := append(append([]string(nil), codexProgram[1:]...), "login", "status")
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, path, argv...) // #nosec G204 -- the Codex CLI janus codex is about to run, asked a fixed question
	cmd.Stdout, cmd.Stderr = &out, &out
	_ = cmd.Run() // "Not logged in" exits 1; the report says what is needed
	return parseCodexLogin(out.String())
}

// parseCodexLogin reads `codex login status`'s report, in the words the
// Codex CLI 0.163.0 uses (codex-rs/cli/src/login.rs, run_login_status).
func parseCodexLogin(report string) codexLogin {
	for line := range strings.Lines(report) {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Logged in using an API key"):
			return loginAPIKey
		case line == "Logged in using ChatGPT":
			return loginChatGPT
		case strings.HasPrefix(line, "Logged in using "):
			return loginOther
		case line == "Not logged in":
			return loginNone
		}
	}
	return loginUnknown
}

// checkCodex is doctor's word on the Codex CLI: whether it is on the PATH
// for janus codex to run, and whether its release is one janus was tested
// with. A newer one may send requests janus classifies or guards wrongly
// without anything failing, so it is a warning, never a failure; and a
// missing one is fine for anyone who does not use it.
func checkCodex() finding {
	path, err := exec.LookPath(codexProgram[0])
	if err != nil {
		return finding{"ok", "codex", "the Codex CLI is not on the PATH; janus codex needs it to run it"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), loginStatusTimeout)
	defer cancel()
	argv := append(append([]string(nil), codexProgram[1:]...), "--version")
	out, err := exec.CommandContext(ctx, path, argv...).Output() // #nosec G204 -- the Codex CLI on the PATH, asked its version
	fields := strings.Fields(string(out))
	var used string
	if len(fields) > 0 {
		used = fields[len(fields)-1]
	}
	v, ok := update.Parse(used)
	if err != nil || !ok {
		return finding{"warn", "codex", fmt.Sprintf("%s did not say which release it is, so whether janus was tested with it is unknown", path)}
	}
	tested := route.TestedCodex
	oldest, _ := update.Parse(tested.Oldest)
	newest, _ := update.Parse(tested.Newest)
	switch {
	case v.Compare(newest) > 0:
		return finding{"warn", "codex", fmt.Sprintf("Codex CLI %s is newer than any this janus was tested with (up to %s).\n"+
			"It will most likely work. If janus stats counts its requests as unknown, or the guard\n"+
			"misbehaves, run janus update; if the newest janus is no newer, report it at\n"+
			"https://github.com/risadams/Janus/issues.", used, tested.Newest)}
	case v.Compare(oldest) < 0:
		return finding{"warn", "codex", fmt.Sprintf("Codex CLI %s is older than any this janus was tested with (from %s).\n"+
			"Update the Codex CLI.", used, tested.Oldest)}
	}
	return finding{"ok", "codex", fmt.Sprintf("Codex CLI %s, which janus was tested with (%s to %s)", used, tested.Oldest, tested.Newest)}
}
