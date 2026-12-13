# Privacy

Janus is a program that runs on your own computer, between Claude Code and
the AI providers you use. This page says what it reads, where it sends
it, what it keeps on your disk, for how long, and how to delete it.

The short version: **Janus has no servers, no accounts, no telemetry, no
analytics, and no crash reporting.** Nothing Janus reads is sent to its
author or to anyone else, other than the providers you point it at. Its
records stay on your machine, in files only your user account can read.

This policy covers Janus from v0.9.0 on. Where something applies only to
a later version, it says so.

## What Janus reads

Janus sees everything Claude Code sends through it and everything that
comes back. That includes:

- your prompts, the code and files Claude Code reads, tool output, and the
  model's replies;
- the credential Claude Code sends, such as your Anthropic API key or
  sign-in token;
- identifiers Claude Code attaches to each request: a session id and an
  agent id in headers, its version number, and a `metadata.user_id` field
  in the body that holds account and device identifiers.

If you configure Janus to use OpenAI (v0.10 and later), it reads your
OpenAI API key, from an environment variable or your operating system's
credential store, whichever you name in the config. It never asks for the
key to be written into its config file, and refuses one that is.

## Where Janus sends it

With its default settings, Janus sends each request to the Anthropic API
just as Claude Code sent it, and nowhere else. Everything below is off
until you turn it on in the config.

| Destination | When | What is sent |
| --- | --- | --- |
| **Anthropic** (`api.anthropic.com`, or the `upstream.baseUrl` you set) | Every request, unless you route it elsewhere or switch the upstream off | The request as Claude Code sent it, with its credential. With the guard or compression on, secrets you chose to protect are replaced with placeholders and long tool output with a summary before it goes. |
| **Your local model in LM Studio** (`local.baseUrl`) | Only when you turn on routing, compression, the guard's `local` action, shadow comparisons, or run `janus mcp`, `janus replay`, or `janus doctor` | The requests and tool output those features send there. LM Studio usually runs on the same machine. If you point Janus at another computer, the traffic crosses your network unencrypted. |
| **OpenAI** (`api.openai.com`, or the `openai.baseUrl` you set; v0.10 and later) | Only when a routing rule, `janus use`, or a launcher option sends a request there | A translated copy of the request, with your OpenAI key, asking OpenAI not to store it (`store: false`). The Anthropic credential and `metadata.user_id` are not sent. A one-way hash of the session id is sent as a cache key. |
| **OpenAI or ChatGPT, for the Codex CLI** (`api.openai.com/v1`, `chatgpt.com/backend-api/codex`, or the `codex` addresses you set; v0.10 and later) | Only when you point the Codex CLI at Janus | What the Codex CLI sends, unchanged, with its own key or ChatGPT token. A ChatGPT sign-in's traffic is passed only if you turn on `codex.chatgpt`. |
| **Another provider or gateway** you name in `upstream.baseUrl` or `openai.baseUrl`, such as OpenRouter | Only if you configure it | The same as the provider it stands in for. |
| **GitHub** (`api.github.com`) | Only if you set `update.check`, which is off by default, and then at most once a day; or when you run `janus version -check`, `janus doctor`, or `janus update` | A request for the list of Janus releases, carrying only `User-Agent: janus/<version>`. `janus update` also downloads the release files. Nothing about you or your work is sent. |

Each provider handles what it receives under its own policy:
[Anthropic](https://www.anthropic.com/legal/privacy),
[OpenAI](https://openai.com/policies/privacy-policy), and
[GitHub](https://docs.github.com/site-policy/privacy-policies/github-general-privacy-statement).
LM Studio runs on hardware you control.

Janus listens only on your own machine (`127.0.0.1:8787`) unless you
allow other addresses with `allowRemote`, and it refuses requests from
web pages.

## What Janus keeps on your disk

Janus keeps its records in one folder, `logging.dir`. By default it is:

- macOS: `~/Library/Application Support/janus`
- Linux: `$XDG_STATE_HOME/janus`, or `~/.local/state/janus`
- Windows: `%LocalAppData%\janus`

`janus doctor` prints the folder in use. On macOS and Linux, every file
is readable by your user only (mode 0600, in 0700 folders). Windows has
no such modes, so there the files get whatever access their folder
allows. Under your user profile, that is you.

| File | What it holds | Kept for |
| --- | --- | --- |
| `ledger/<day>.jsonl` | One line per request: when it ran, the model, token counts and cost, where Janus sent it and why, timings, rate-limit headers, Claude Code's session and agent ids and version, and what the guard found (kinds and counts, never values). It holds no prompt text and no credentials, but it can name files, such as one the guard kept local. Always on. | Until you delete it. Janus never prunes it. |
| `captures/<day>/…` | The full request and response bodies, and a readable copy with their headers. Credential headers are replaced by `[redacted]`. Bodies are kept exactly as sent, so they can contain your code, secrets the guard protected, and `metadata.user_id`. **On by default**; turn off with `"logging": {"capture": false}`. | 7 days, and at most 1024 MB in total, by default (`logging.retainDays`, `logging.maxMegabytes`). `0` removes the limit. |
| `originals/…` | Full tool output that compression replaced with a summary. Only with `features.compress`. | `logging.retainDays`. |
| `redact.key` | A random key used to make the guard's placeholders. Only with `guard.redact`. | Until you delete it. |
| `update-check.json` | When Janus last checked for a release, and what it found. Only with `update.check`. | Replaced at each check. |
| `limits.json` | When each provider's rate limit resets (v0.10 and later, with routing on). | Each entry until its reset time. |
| `janus.lock` | The running process's id and address. | Replaced at each start. |
| `janus.log` | On macOS, when installed as a service, Janus's own console output: one line per request with the model, tokens, and cost, never bodies or credentials. | Until you delete it. |

Janus also writes `janus.config.json`, its settings, into the folder you
first run it from, and `janus service install` writes a service file
holding the program and config paths. Neither holds credentials.

**Credentials are never stored.** Your Anthropic credential is passed to
the provider unchanged, never written to the ledger, captures, logs, or
console, and never sent to LM Studio or OpenAI. Your OpenAI key is read
when Janus starts, sent only to OpenAI, and never written anywhere.
Secrets the guard replaces with placeholders are held in memory only,
while Janus runs.

## Deleting your data

To delete what Janus keeps, delete the `logging.dir` folder named above.
Delete `janus.config.json` (and `janus.config.json.bak`, if there is one)
too, if you want its settings gone. Uninstalling Janus, with winget or any
other way, does not delete these files. To remove Janus entirely:

1. Run `janus service uninstall`, if you installed it as a service.
2. Remove `ANTHROPIC_BASE_URL` from `~/.claude/settings.json`, and run
   `claude mcp remove janus` if you added its worker tools.
3. Uninstall the program, and delete the folders and files above.
4. Delete the OpenAI key from your environment or credential store, if
   you put one there for Janus.

To keep less while you use it, turn captures off, or shorten
`logging.retainDays`. [docs/CONFIG.md](docs/CONFIG.md) describes each
setting, [docs/LEDGER.md](docs/LEDGER.md) each ledger field,
[docs/GUARD.md](docs/GUARD.md) what the guard does, and
[docs/WHAT-JANUS-CHANGES.md](docs/WHAT-JANUS-CHANGES.md) every way Janus
can change a request.

## Changes and questions

Changes to this policy are made in this file, and its history is the
[record of them](https://github.com/risadams/Janus/commits/main/PRIVACY.md).
Ask questions in the
[issue tracker](https://github.com/risadams/Janus/issues). Report a
security problem privately, as [SECURITY.md](SECURITY.md) describes.
