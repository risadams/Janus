# Spike: can a local model choose a conversation's provider well enough?

Issue: #395 · Date: 2026-12-13 · Status: complete

## Question

#32 closed because rules were enough to choose between Claude and the
local model. With three providers, Claude, a Codex model through OpenAI,
and LM Studio, a conversation could go to the one that suits it from its
first turn, before a limit forces a move. Can the local model read a first
turn and sort it well enough, quickly enough? And would doing so beat the
provider list alone, which moves only when a provider cannot answer?
Everything here ran on LM Studio; nothing went upstream.

## Decision

- **Build #396 with these settings, and ship it off by default.** The
  local model sorts first turns well and fast. But on the owner's traffic
  it would not beat the provider list alone: Claude's limits bound once
  in nine days, and moving work to OpenAI before then trades prepaid
  subscription usage for API spend at half Claude's list price. It is for
  users whose limits bind often.
- **Four categories**, by the work a first turn asks for:
  - `lookup`: read, find, explain, summarise, or report; nothing changes;
  - `chore`: a small, clearly specified change or routine operation;
  - `build`: write or fix code with a clear goal;
  - `open`: needs judgement, has no clear end, or is too vague to tell.

  A rule maps each category to one of its providers. `open` is always the
  rule's first provider, and so is a timeout or an answer that is not one
  of the four words.
- **The prompt is the system prompt below, with the answer as one word.**
  It agreed with the hand labels on 56 of 60 turns (93%), and on 10 of
  the 11 real ones. Constraining the answer to a JSON schema did worse
  (88%), and adding examples worse again (83%): both pushed long fetched
  pages to `open`.
- **Thinking off, with `reasoning_effort: "none"`.** `qwen/qwen3.8-27b`
  thinks by default, and spent 400 tokens over 17 s on a yes-or-no
  question without answering it. `chat_template_kwargs` did not turn
  thinking off in LM Studio, and `/no_think` only shortened it.
- **The model is `qwen/qwen3.8-27b`**, the only one on this Mac. A
  smaller model would do, but none was measured.
- **A latency budget of 2 seconds.** A triage took 0.30 s at the median
  and 0.83 s at worst, with the model loaded. Triage runs once per
  conversation, which was once or twice a day here, so even a cold load
  of the model would be a rare cost. Over budget means the rule's first
  provider.
- **The first 1,500 characters of the first turn are enough.** No
  request in the sample came to more than 527 prompt tokens.
- **Claude Code's WebFetch page reads are classed as `main`.** They
  should have their own class, so a rule can send them local without
  triage (#491). They were 0.3% of the main conversation's cost.

## Method

**The sample** is 60 first turns, each labelled by hand:

- **11 real.** Seven are every first turn in the captures of 2026-10-22:
  all were Claude Code's WebFetch tool asking a model to read a page.
  Four are the opening requests of sessions in this project's Claude
  Code transcripts. Captures older than that day had expired, and the
  ledger keeps no content. Only labels and kinds from these leave the
  owner's machine; this note quotes none of them.
- **49 built by hand** in the shape of the real ones: short directives
  that name an issue, a file, or a URL, and one pasted issue body. They
  are in the appendix, with their labels.

**The labels are Claude's**, written with the hand-built turns and
before any run, not the owner's. A turn that could fairly go two ways
was given the label a careful reader would most likely pick, and is in
the sample on purpose: "look at issue 453 and do it", "make janus
faster", "next".

**The runs** used `qwen/qwen3.8-27b` (MLX 4-bit) loaded with 8,192 tokens
of context on the owner's M5 Max. Wired memory rose from 2.3 to 18.1 GB,
so it ran on this Mac ([models](models.md)). The requests went to
`/v1/chat/completions` at temperature 0, with up to 20 output tokens. A
second run of the one-word variant gave the same 60 answers.

The system prompt:

```text
You sort the first message of a coding-agent session into one category, by the work it asks for:
lookup: read, find, explain, summarise, or report on something; nothing is changed.
chore: a small, clearly specified change or routine operation, such as a bump, rename, format fix, label, rebase, merge, regenerated file, or updated manifest.
build: write or fix code with a clear goal: a feature, a bug fix, a test, a flag.
open: needs judgement or has no clear end: design, planning, review, advice, writing for people, or too vague to tell.
Answer with the category only.
```

## Results

| Variant | Agreement | Real turns | Invalid | Median | 95th percentile | Worst |
| --- | --- | --- | --- | --- | --- | --- |
| One word | **56/60 (93%)** | 10/11 | 0 | 0.30 s | 0.65 s | 0.83 s |
| JSON schema (`enum`) | 53/60 (88%) | 7/11 | 0 | 0.49 s | 0.58 s | 1.19 s |
| JSON schema and eight examples | 50/60 (83%) | 5/11 | 0 | 0.51 s | 1.11 s | 1.19 s |

The one-word variant's four misses:

- **A chore read as `open`:** the real "evaluate and merge the open pull
  requests" request.
- **A chore read as `build`:** fixing a broken docs link.
- **Two `build` turns read as `open`:** "something is wrong with routing
  since yesterday" and "look at issue 453 and do it".

Every miss either went to `open`, the rule's first provider, or stayed
off it. None sent an `open` turn away from it, which is the costly
mistake: judgement work on a weaker provider.

The schema variants missed the WebFetch pages: with the answer held to
JSON, a page with no question in its first 1,500 characters became
`open`. The question comes after the page, so it was cut off. With one
word, the model read the page as `lookup` all the same.

## Cost and limits against the provider list alone

From the ledger of 2026-10-12 to 2026-10-22, at list prices:

- **The main conversation is the cost.** It came to $405, against $19
  for subagents and $15 for safety checks. There were 13 sessions with
  main turns, a median of $15 each. The five largest were 85% of the
  cost, so triage matters only if it gets the few long conversations
  right.
- **Limits bound once.** The five-hour window peaked at 35% to 81% on
  five of the six days with quota readings, and reached 100% once, on
  2026-10-22, with one request refused. The seven-day window peaked at
  61%. The provider list moves at a limit, so it moved once.
- **Moving work to OpenAI costs money that Claude's usage does not.**
  `gpt-6.1-sol`'s list price is half `claude-opus-5-5`'s per token, but
  a subscription is prepaid and the API is not. Moving a share *f* of the
  main conversation's cost would have cost about *f* × $200 over these
  nine days, about *f* × $675 a month, to free usage that mostly went
  unused. A quarter, for instance, is about $170 a month.
- **A move on the first turn saves little against a move at the limit.**
  Moving mid-conversation costs one full cache write on the new side
  ([charter R9](../CHARTER.md)): about $0.25 to $0.50 for a 100,000 to
  200,000-token context at `gpt-6.1-sol`'s write price. That is small
  beside a median session.
- **Local suits only `lookup`.** Main-loop turns stay off the local model
  ([models](models.md)). Lookups are short and a small share of the cost.

So for this owner, triage would move work early that the list would
otherwise have kept on Claude until a limit that rarely came. It pays for
a user whose limits bind most days: each conversation then starts where
it can finish, rather than moving at the limit.

## What this does not show

- **Agreement with the owner's judgement.** The labels and 49 of the 60
  turns are Claude's own, written together, which flatters the model:
  turns written to fit a category are easier than real ones. The real
  turns were 11, seven of them WebFetch pages, which are not
  conversation starts at all.
- **Whether the first turn predicts the conversation.** It may not. The
  owner's sessions are long and change course. The session this spike
  ran in opened with a request to merge pull requests, a `chore`, and
  became a day of building and design. Triage would have kept all of it
  wherever that first word sent it, unless a limit or `janus use` moved
  it. #396 should let a rule leave `open`-heavy work on its first
  provider, and the ledger should show how often a triaged conversation
  was moved by hand later (#397).
- **Subagents.** None of the captures were a subagent's first turn. Their
  task prompts are usually specific, so they may sort better than
  conversation starts, but that was not measured.
- **Any other model**, or this one with a different quantisation or a
  cold load. A cold load of a 27B model takes about 11 s on this Mac.
- **Whether a Codex model does `chore` and `build` work as well as
  Claude does**, which decides whether the mapping is worth having. There
  is no OpenAI account.
- **The cost estimate's tokens.** It assumes OpenAI counts tokens as
  Anthropic does, which it does not exactly.

## Appendix: the hand-built turns and their labels

| Label | Turns |
| --- | --- |
| `lookup` | what does internal/route/codexplan.go do? walk me through PlanCodex · why is the ledger test flaky on windows? just look, don't change anything · summarize the last 20 commits on main · where do we read OPENAI_API_KEY? · explain the difference between withhold and local in guard.localOnly · check the status of the release workflow run for v0.9.2 · how many requests did janus send to openai yesterday · list the open issues in M12 and what they depend on · read docs/research/standin.md and tell me what the latency numbers were · is there anything in the codebase that still uses ifDown? |
| `chore` | bump the go version in go.mod and the workflows to 1.27.2 · rename TestFoo to say what it checks, in cmd/janus/stats_test.go · fix the gofmt failure on main · update the homebrew formula for v0.9.3 · delete the stale branches that were already merged · add the area:providers label to issues 451 to 455 · regenerate the console screenshot · rebase my branch on main and push · the docs site build is failing on a broken link, fix it · move issue 400 to In Progress on the board |
| `build` | add a -since flag to janus audit that works like the one in stats · implement #396 (with the issue's Goal and Done when pasted) · the guard misses AWS keys split across two lines in a heredoc. fix it with a test · add support for the x-ratelimit-reset-requests header in openaiWait, there's a TODO · write a fuzz target for the SSE line reader in internal/responses · janus doctor should warn when the redact key file is world-readable. add that with a test · port the stats table to print markdown with -md · when LM Studio returns 503 during model load we currently fail the turn; retry once after the load finishes · add an Anthropic-compatible provider section to the config: base URL and key source, validated like openai · fix: janus claude passes -provider twice when given --provider=local · make the ledger reader skip a truncated last line instead of failing · add a codex class for the /responses/compact endpoint · something is wrong with routing since yesterday, sessions keep going local · look at issue 453 and do it |
| `open` | I want janus to be usable by a team. what would have to change? · should we drop compression entirely? look at the numbers and tell me · review the codex stand-in PR for anything that breaks the cache rule · write the release notes for v0.10.0 · plan M13. what's worth doing next given the results so far? · draft an ADR for holding a second credential (OpenRouter key) · the console feels noisy. how could it be better? · compare OpenRouter's auto router with our triage idea and recommend one · go through the charter and requirements and tell me what's stale · help me think through pricing if this became a paid product · design a way to share a ledger between two machines · write a blog post about what we learned building janus · clean up internal/proxy/proxy.go, it's too long · make janus faster · next |

The eight examples the third variant was given, none of them in the
sample: "how does the retry loop in client.go decide when to stop?" and
"summarise this page for me: https://example.com/changelog" (`lookup`);
"bump the version to 2.3.1 everywhere" and "run the formatter and
commit" (`chore`); "add a --dry-run flag to the deploy command, with a
test" and "uploads over 2 GB fail with a 500; find out why and fix it"
(`build`); "what should our caching strategy be for the new API?" and
"continue" (`open`).
