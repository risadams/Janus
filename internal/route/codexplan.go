package route

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/risadams/janus/internal/backend"
	"github.com/risadams/janus/internal/proxy"
)

// LM Studio stands in for the Codex CLI's upstream as it does for Claude
// (#392): a rule for the Codex CLI lists local models after "upstream" in
// its fallback, and when the CLI's upstream cannot answer, the first of
// them that can take the request answers instead. Leaving the upstream is
// decided by the same rules as leaving Claude (#150), and a limit with a
// reset time keeps every session on the local model until it resets
// (#378), in the same state, kept across restarts.
//
// The Codex CLI's upstream is its own account, OpenAI's API or a ChatGPT
// plan, which need not be the account behind openai.key. So its limits
// and outages are kept under keys of their own (codexKey), and nothing it
// reports moves Claude Code's requests.

// CodexTurn is one of the Codex CLI's requests, for PlanCodex.
type CodexTurn struct {
	Header http.Header
	Class  Class
	// Model is the model the CLI asked for, and Tokens an estimate of the
	// request's size.
	Model  string
	Tokens int
	Tools  bool
	// Upstream is the CLI's own upstream: OpenAI's API for an API key, or
	// ChatGPT's Codex backend for a ChatGPT sign-in.
	Upstream backend.Backend
	// Local adapts the request for a local model: the plan that sends it
	// there, its backend and translation set, or an error saying why it
	// cannot be sent there. Nil means it cannot go to a local model.
	Local func(model LocalModel) (proxy.Plan, error)
}

// codexKey is what the limits and outages of the Codex CLI's upstream,
// "openai" or "chatgpt", are kept under: apart from Claude Code's
// providers, since they are another account's.
func codexKey(upstream string) string { return "codex/" + upstream }

// codexName is how the console and the ledger's reasons name the Codex
// CLI's upstream.
func codexName(upstream string) string {
	if upstream == "chatgpt" {
		return "ChatGPT"
	}
	return "OpenAI"
}

// PlanCodex plans one of the Codex CLI's requests by the first rule for
// the Codex CLI that it matches. With no such rule, or one with no
// fallback, it goes to the CLI's upstream, as it would with no rules.
//
// While the upstream is waiting out a limit or an outage's backoff, the
// request goes straight to the first local model on the list that can
// take it, and to the upstream only if none can.
func (r *Router) PlanCodex(ctx context.Context, t CodexTurn) proxy.Plan {
	up := proxy.Plan{Backend: t.Upstream, Route: RouteUpstream, Reason: "passthrough"}
	facts := Facts{Client: ClientCodex, Class: t.Class, Model: t.Model, Tokens: t.Tokens, Tools: t.Tools}
	for i, rule := range r.Rules {
		// Every class is open to a rule for the Codex CLI: it has no
		// safety check that must stay with Claude.
		if rule.mismatch(facts, true) != "" {
			continue
		}
		label := rule.label(i)
		up.Reason = label
		if len(rule.Fallback) < 2 || t.Local == nil {
			return up
		}
		key := codexKey(t.Upstream.Name())
		up.FallBackOn = func(status int, header http.Header) bool { return r.leaveCodex(key, status, header) }
		// Validate has established that the list starts with upstream
		// and that the rest are local models.
		standIns := r.codexAlong(t, rule.Fallback, 1, label)
		why := r.resets.out(key)
		if why == "" {
			up.Fallback = standIns
			return up
		}
		passed := proxy.Step{Backend: t.Upstream.Name(), Why: codexName(t.Upstream.Name()) + " is out: " + why}
		next, ok := standIns(ctx)
		if !ok {
			up.Reason = fmt.Sprintf("%s: %s; sent %s anyway, since %s", label, passed.Why, t.Upstream.Name(), firstOf(next.Reason, "nothing else could take it"))
			up.PassedOver = next.PassedOver
			return up
		}
		next.Reason = strings.TrimRight(fmt.Sprintf("%s: %s; sent local; %s", label, passed.Why, next.Reason), "; ")
		next.PassedOver = append([]proxy.Step{passed}, next.PassedOver...)
		return next
	}
	return up
}

// codexAlong is the fallback along list[from:], a rule's local models:
// each is planned only when the one before it has failed, and one that
// cannot take the request is passed over, saying why. The last on the
// list waits its turn for the model rather than giving way.
func (r *Router) codexAlong(t CodexTurn, list []Provider, from int, label string) func(context.Context) (proxy.Plan, bool) {
	return func(ctx context.Context) (proxy.Plan, bool) {
		var notes []string
		var cause string
		var passed []proxy.Step
		for i := from; i < len(list); i++ {
			p := list[i]
			if p.Local == nil {
				continue // Validate allows only local models here
			}
			next, why := r.codexLocal(ctx, t, *p.Local, label, i == len(list)-1)
			if why != nil {
				notes = append(notes, why.passedOver(p))
				cause = firstOf(cause, why.cause)
				passed = append(passed, why.step(p))
				continue
			}
			// The proxy puts the rule and the failure before the reason,
			// so the reason keeps only what it adds.
			added := append(notes, strings.TrimLeft(strings.TrimPrefix(next.Reason, label), ";, "))
			next.Reason = strings.Trim(strings.Join(added, "; "), "; ")
			next.LocalCause = firstOf(next.LocalCause, cause)
			next.PassedOver = passed
			if i+1 < len(list) {
				next.Fallback = r.codexAlong(t, list, i+1, label)
			}
			return next, true
		}
		return proxy.Plan{Reason: strings.Join(notes, "; "), LocalCause: cause, PassedOver: passed}, false
	}
}

// codexLocal plans one of the Codex CLI's requests for a local model, or
// says why the model cannot take it. Unlike a Messages request, a
// Responses request is not cut to fit a small context: one too large for
// the model is passed over.
func (r *Router) codexLocal(ctx context.Context, t CodexTurn, local LocalModel, reason string, last bool) (proxy.Plan, *problem) {
	if skip, failures, until := r.health.open(); skip {
		return proxy.Plan{}, &problem{http.StatusBadGateway, "api_error",
			fmt.Sprintf("the local backend has failed %d times in a row and is being skipped until %s", failures, until.Format("15:04:05")), proxy.CauseSkipped}
	}
	plan, err := t.Local(local)
	if err != nil {
		return proxy.Plan{}, &problem{http.StatusBadRequest, "invalid_request_error", "cannot adapt this request for the local model: " + err.Error(), proxy.CauseUnsupported}
	}
	var release func()
	var ok bool
	var waited time.Duration
	if last {
		release, ok, waited = r.busy.wait(ctx, local, local.Timeout)
	} else {
		release, ok = r.busy.take(local)
	}
	if !ok {
		return proxy.Plan{}, &problem{529, "overloaded_error",
			fmt.Sprintf("%s had %d requests in flight, its limit, for %s", local.ID, local.MaxConcurrent, waited.Round(100*time.Millisecond)), proxy.CauseBusy}
	}
	if waited >= time.Second {
		reason = fmt.Sprintf("%s, after waiting %s for the local model", reason, waited.Round(time.Second))
	}
	info, found, err := r.Local.Model(ctx, local.ID)
	var why *problem
	var loaded []string
	switch {
	case err != nil:
		why = &problem{http.StatusBadGateway, "api_error", fmt.Sprintf("could not reach LM Studio at %s: %v", r.Local.URL(), err), proxy.CauseUnreachable}
	case !found:
		why = &problem{http.StatusBadRequest, "invalid_request_error", fmt.Sprintf("LM Studio does not have local model %q", local.ID), proxy.CauseModelMissing}
	default:
		limit := local.ContextTokens
		if info.Loaded && limit == 0 {
			limit = info.LoadedContext
		}
		loaded, why = r.ready(ctx, local, info, limit, t.Tokens)
	}
	if why != nil {
		release()
		if why.status == http.StatusBadGateway {
			r.health.record(false) // LM Studio could not be reached
		}
		return proxy.Plan{}, why
	}
	plan.Route, plan.Reason, plan.BackendModel, plan.Timeout, plan.Release = RouteLocal, reason, local.ID, local.Timeout, release
	plan.Stages = append(loaded, plan.Stages...)
	return plan, nil
}

// leaveCodex is the FallBackOn of a plan for the Codex CLI's upstream,
// kept under key: whether its failure means a local model should answer.
// A limit whose reset is a minute or more away is left at once, and
// remembered until it resets; anything else is judged as Claude's
// failures are (#150), the CLI retrying the ones before.
func (r *Router) leaveCodex(key string, status int, header http.Header) bool {
	down := r.codexDown.of(key).standIn(status, header)
	now := r.resets.clock()
	switch wait := codexWait(header, now); {
	case status == http.StatusTooManyRequests && wait >= longWait:
		r.resets.limit(key, now.Add(wait), codexName(strings.TrimPrefix(key, "codex/"))+"'s limit for the Codex CLI was reached")
		return true
	case down:
		r.resets.outage(key)
	}
	return down
}

// codexWait is how long a refusal from the Codex CLI's upstream says to
// wait: the longest of Retry-After, OpenAI's x-ratelimit-reset-* for a
// limit used up (openaiWait), and the reset of each ChatGPT plan limit
// used up, from x-codex-primary-reset-at and x-codex-secondary-reset-at,
// Unix times (docs/research/codex-cli.md, Headers).
func codexWait(h http.Header, now time.Time) time.Duration {
	if h == nil {
		return 0
	}
	wait := max(retryWait(h, now), openaiWait(h))
	for _, which := range []string{"Primary", "Secondary"} {
		used, err := strconv.ParseFloat(h.Get("X-Codex-"+which+"-Used-Percent"), 64)
		if err != nil || used < 100 {
			continue
		}
		if at, err := strconv.ParseInt(h.Get("X-Codex-"+which+"-Reset-At"), 10, 64); err == nil {
			wait = max(wait, time.Unix(at, 0).Sub(now))
		}
	}
	return wait
}

// reportCodex is Report for one of the Codex CLI's requests: the upstream
// answering ends what kept it away, and the local model's answers count
// toward its health as they do for Claude Code.
func (r *Router) reportCodex(ex proxy.Exchange) {
	switch ex.Backend {
	case "openai", "chatgpt":
		if ex.Status > 0 && ex.Status < 400 {
			key := codexKey(ex.Backend)
			r.codexDown.of(key).recovered()
			r.resets.answered(key)
		}
	case "local":
		r.health.record(!ex.BackendFault && ex.Status < 500)
	}
}

// StandsInForCodex reports whether a rule for the Codex CLI names a local
// model to stand in for its upstream.
func (r *Router) StandsInForCodex() bool {
	for _, rule := range r.Rules {
		if clientOrDefault(rule.Client) != ClientCodex {
			continue
		}
		for _, p := range rule.Fallback {
			if p.Local != nil {
				return true
			}
		}
	}
	return false
}
