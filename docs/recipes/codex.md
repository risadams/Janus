# Recipe: the Codex CLI through Janus

Janus can sit in front of OpenAI's Codex CLI as it does Claude Code. The
CLI keeps its own login and its own upstream, OpenAI's API or ChatGPT's
Codex backend, and Janus passes its traffic through. What you get:

- its turns in the ledger, `janus stats`, and the console, beside Claude
  Code's;
- the guard's secret replacement on what it sends;
- a local model in LM Studio to answer when its upstream cannot.

The CLI's support is built from the open-source Codex CLI 0.163.0 and
OpenAI's published API reference, and has not yet been run against the
real service.

## What you need

- The [Codex CLI](https://github.com/openai/codex), signed in. Janus
  supports two logins:
  - **An OpenAI API key**: `codex login --with-api-key`. This works with
    no further setting.
  - **A ChatGPT sign-in**: `codex login`. Janus refuses this traffic
    until you turn on `codex.chatgpt`, below.
- Janus running, as in the [quickstart](../QUICKSTART.md).

`janus doctor` says whether the Codex CLI is installed, and warns when
its release is newer or older than the ones Janus was tested with.

## 1. Run it through Janus

```bash
janus codex
```

Use the CLI as usual. Its own arguments go after it, unchanged:
`janus codex exec "fix the failing test"`, `janus codex resume`. Janus
prints a line for each turn, with the model marked `(codex)`.

`janus codex` asks `codex login status` which login the CLI has, then
starts it pointed at Janus's path for that login, with request
compression off so the guard can read what a ChatGPT sign-in sends. Both
settings go on the command line, so the CLI's `config.toml` is never
changed, and a plain `codex` still goes straight to OpenAI. The details,
and how to give the settings yourself, are in
[the configuration](../CONFIG.md#the-codex-cli).

If Janus is not running, `janus codex` starts the CLI straight to OpenAI
and says that session will not be in the ledger. With the guard on, or
with `janus codex -require`, it does not start it at all.

## 2. A ChatGPT sign-in

```json
"codex": { "chatgpt": true }
```

**Whether OpenAI's terms allow a ChatGPT plan's traffic through a local
proxy is not settled.** Janus leaves that choice to you, and leaves the
setting off until you make it. It never changes the CLI's requests to
look like the official client. If ChatGPT refuses relayed requests, use
an API key.

Restart Janus after changing it. The console then says where the plan's
limits stand, such as its five-hour and weekly windows, as the Codex
backend reports them, and the ledger keeps them
([the ledger](../LEDGER.md)).

## 3. Watch it

```bash
janus stats -since 24h
```

Once the Codex CLI has used Janus, `stats` adds a breakdown by client and
lists the CLI's own kinds of request apart from Claude Code's: `codex
main`, `codex review`, `codex compaction`, and so on.

## 4. Guard its secrets

The guard works on the Codex CLI's traffic with the same settings as on
Claude Code's:

```json
"features": { "guard": true },
"guard": { "redact": true }
```

Secrets in what the CLI sends are replaced with placeholders, and put
back in what OpenAI answers, including the commands and patches it asks
the CLI to run. [The guard](../GUARD.md#the-codex-cli) says how.

`guard.localOnly` covers the CLI too:

```json
"guard": { "redact": true, "localOnly": { "paths": [".env*", "secrets/**"], "markers": ["COMPANY CONFIDENTIAL"] } }
```

What a command read from a protected file, a patch to one, and anything
carrying a marker are replaced with a notice before a request leaves.
The model is told it was withheld, and the rest of the conversation goes
on. The CLI has no local-only route, so this is so whatever the policy's
`action`. While it is set, the CLI's memory summaries are refused, since
Janus cannot tell what in them came from where.
[The guard](../GUARD.md#local-only-content-in-the-codex-clis-traffic)
says exactly what is withheld.

## 5. A local model when the upstream can't answer

With routing on and a local model configured, as in the
[outage recipe](outage.md), add a rule for the Codex CLI:

```json
"routing": [
  {"client": "codex", "route": "upstream", "fallback": ["upstream", "qwen"]}
],
"features": { "route": true }
```

The upstream answers while it can. When it is out of usage until a reset
a minute or more away, or fails three times in two minutes, LM Studio
answers instead, at its own `/v1/responses`. A usage limit is remembered
until it resets, so later sessions go straight to the local model.

What LM Studio is sent is changed to fit it: its own model name, the
`apply_patch` tool and other free-text tools as ordinary function tools,
and no web search or other tools it does not support. The ledger names
anything left out. [What Janus changes](../WHAT-JANUS-CHANGES.md#when-lm-studio-stands-in)
has the list. A conversation too long for the local model is not cut to
fit, as Claude Code's is: the model is passed over, and the CLI gets the
upstream's own answer, as it would without the rule.

The Codex CLI's limits are kept apart from Claude Code's, because its
account need not be the one Janus uses for OpenAI.

## What Janus does not do

- **A conversation does not move between Claude Code and the Codex CLI.**
  Each client keeps its own conversations, in its own format, with its
  own tools. Janus passes each one's traffic to its own upstream; it does
  not hand a Claude Code session to the Codex CLI, or the other way
  round. To run Claude Code on a Codex model, use OpenAI as a provider
  for Claude Code ([providers](providers.md)); that is a different thing,
  and needs an OpenAI API key in Janus's own config.
- **Rules for Claude Code do not apply to the Codex CLI**, and the other
  way round. A rule without `"client": "codex"` is Claude Code's.
- **Its WebSocket is not used.** The CLI prefers a WebSocket; Janus
  answers it with `426 Upgrade Required`, and the CLI uses HTTP for the
  rest of the session. That is the one change Janus makes to how the CLI
  talks to OpenAI ([what Janus changes](../WHAT-JANUS-CHANGES.md#the-codex-clis-traffic)).
- **Other logins**, such as Amazon Bedrock or an access token, are not
  supported: `janus codex` says so and does not start the CLI.
- **Sign-in and token refresh** go from the CLI to OpenAI directly, not
  through Janus. They carry no prompts.

## When something goes wrong

| You see | Why, and what to do |
| --- | --- |
| `janus codex: the Codex CLI is signed in with ChatGPT, and codex.chatgpt is off` | Turn on `codex.chatgpt` (step 2), or sign in with an API key. |
| `janus codex: the Codex CLI is not signed in` | Run `codex login`, or `janus codex login`, then `janus codex` again. |
| `janus codex: codex login status did not say whether ...` | This Codex CLI reports its login in words Janus does not know. Run `codex login status` yourself, and `janus doctor` to compare its release with the tested one. |
| A `400` saying the request's body is compressed (zstd) | The CLI was started without `janus codex`. Start it with `janus codex`, or add `-c features.enable_request_compression=false`. |
| A `500` saying `guard.localOnly cannot be checked in this request` | The policy could not read it: a memory summary, or a marker in the CLI's instructions (step 4). |
| A `500` saying `guard.keepFrom.openai keeps this from it` | The request holds something `guard.keepFrom.openai` names; it goes to neither OpenAI nor ChatGPT. |
| Turns counted as `codex unknown` in `janus stats` | A newer Codex CLI may send requests Janus does not recognise; see `janus doctor`. |

[Troubleshooting](../TROUBLESHOOTING.md) has more.
