package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/risadams/janus/internal/anthropic"
)

// Local is LM Studio. It speaks the Messages API natively at /v1/messages
// (docs/research/lmstudio.md), so requests need adapting, not translating.
type Local struct {
	base   *url.URL
	client *http.Client

	mu      sync.Mutex
	models  []Model
	fetched time.Time
	// loading holds the load in progress for each model, so that requests
	// arriving together share one load rather than each starting another
	// instance of the model.
	loading map[string]*load
}

// load is one load in progress; done is closed when it has finished.
type load struct {
	done  chan struct{}
	model Model
	err   error
}

// Model is one model LM Studio knows about.
type Model struct {
	ID     string
	Loaded bool
	// LoadedContext is the context window the model is loaded with, which
	// is the real limit and often far below MaxContext. Zero if not loaded.
	LoadedContext int
	MaxContext    int
}

// modelsFresh is how long a model list is reused. Short, because models
// are loaded and unloaded by hand while janus runs.
const modelsFresh = 10 * time.Second

// NewLocal returns the LM Studio backend at base. client is used for
// Health and Models; pass nil for one with a short timeout.
func NewLocal(base *url.URL, client *http.Client) *Local {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &Local{base: base, client: client}
}

func (l *Local) Name() string  { return "local" }
func (l *Local) URL() *url.URL { return l.base }

// credentialHeaders must never reach the local server. They are the user's
// Anthropic credentials; LM Studio has no use for them, and local.baseUrl
// may name another machine.
var credentialHeaders = []string{"Authorization", "Proxy-Authorization", "X-Api-Key", "Api-Key", "Cookie"}

// Prepare strips credentials and asks for an uncompressed response, since
// janus rewrites part of it on the way back.
func (l *Local) Prepare(out *http.Request, messages bool) {
	for _, h := range credentialHeaders {
		out.Header.Del(h)
	}
	out.Header.Del(RouteHeader)
	out.Header.Set("Accept-Encoding", "identity")
}

func (l *Local) Health(ctx context.Context) error {
	_, err := l.fetchModels(ctx)
	return err
}

// Models lists what LM Studio has, reusing a recent answer.
func (l *Local) Models(ctx context.Context) ([]Model, error) {
	l.mu.Lock()
	if l.models != nil && time.Since(l.fetched) < modelsFresh {
		models := l.models
		l.mu.Unlock()
		return models, nil
	}
	l.mu.Unlock()

	models, err := l.fetchModels(ctx)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.models, l.fetched = models, time.Now()
	l.mu.Unlock()
	return models, nil
}

// Model looks up one model by id.
func (l *Local) Model(ctx context.Context, id string) (Model, bool, error) {
	models, err := l.Models(ctx)
	if err != nil {
		return Model{}, false, err
	}
	for _, m := range models {
		if m.ID == id {
			return m, true, nil
		}
	}
	return Model{}, false, nil
}

// loadTimeout bounds one load. A 27B model took about 11 s to load
// (docs/research/lmstudio.md); a cold disk or a large context takes longer.
const loadTimeout = 5 * time.Minute

// Load has LM Studio load model id with a context of contextTokens, and
// returns the model as loaded. LM Studio would otherwise load it on the
// first request at a context Janus cannot see (#170). Callers asking for
// the same model while a load is under way wait for that load rather than
// starting another, and a caller that gives up does not stop it for the
// rest. Load is for a model that is not loaded: asking LM Studio to load
// one that is would start a second instance in the same memory.
func (l *Local) Load(ctx context.Context, id string, contextTokens int) (Model, error) {
	l.mu.Lock()
	if l.loading == nil {
		l.loading = map[string]*load{}
	}
	current, under := l.loading[id]
	if !under {
		current = &load{done: make(chan struct{})}
		l.loading[id] = current
		go func() {
			current.model, current.err = l.load(id, contextTokens)
			l.mu.Lock()
			delete(l.loading, id)
			l.fetched = time.Time{} // the model list is out of date
			l.mu.Unlock()
			close(current.done)
		}()
	}
	l.mu.Unlock()

	select {
	case <-current.done:
		return current.model, current.err
	case <-ctx.Done():
		return Model{}, ctx.Err()
	}
}

func (l *Local) load(id string, contextTokens int) (Model, error) {
	ctx, cancel := context.WithTimeout(context.Background(), loadTimeout)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"model": id, "context_length": contextTokens, "echo_load_config": true})
	endpoint := strings.TrimRight(l.base.String(), "/") + "/api/v1/models/load"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return Model{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	// The client given to NewLocal has a short timeout, meant for listing
	// models; a load takes longer, and is bounded by ctx instead.
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Model{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var loaded struct {
		Status     string `json:"status"`
		LoadConfig struct {
			ContextLength int `json:"context_length"`
		} `json:"load_config"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &loaded) != nil || resp.StatusCode != http.StatusOK || loaded.Status != "loaded" {
		why := strings.TrimSpace(string(raw))
		if len(why) > 300 {
			why = why[:300] + "..."
		}
		return Model{}, fmt.Errorf("LM Studio answered HTTP %d: %s", resp.StatusCode, why)
	}
	got := Model{ID: id, Loaded: true, LoadedContext: loaded.LoadConfig.ContextLength}
	if got.LoadedContext == 0 {
		got.LoadedContext = contextTokens
	}
	return got, nil
}

// ErrNotLMStudio means the server answered, but not the way LM Studio does.
var ErrNotLMStudio = errors.New("the server answered but not like LM Studio")

func (l *Local) fetchModels(ctx context.Context) ([]Model, error) {
	endpoint := strings.TrimRight(l.base.String(), "/") + "/api/v0/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// LM Studio answers 200 even for paths it does not know, with an error
	// in the body, so the body is what has to be checked.
	var list struct {
		Data []struct {
			ID            string `json:"id"`
			State         string `json:"state"`
			LoadedContext int    `json:"loaded_context_length"`
			MaxContext    int    `json:"max_context_length"`
		} `json:"data"`
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if json.Unmarshal(body, &list) != nil || list.Data == nil {
		return nil, fmt.Errorf("%w (HTTP %d)", ErrNotLMStudio, resp.StatusCode)
	}
	models := make([]Model, len(list.Data))
	for i, m := range list.Data {
		models[i] = Model{ID: m.ID, Loaded: m.State == "loaded", LoadedContext: m.LoadedContext, MaxContext: m.MaxContext}
	}
	return models, nil
}

// Stages a request can go through on its way to the local model, as
// recorded in the ledger.
const (
	StageModel        = "set_model"
	StageLiftTools    = "lift_tool_additions"
	StageDropDeferred = "drop_deferred_tools"
	StageFoldSystem   = "fold_system_messages"
	StageToolRefs     = "tool_references_as_text"
	// StageLoad records that Janus had LM Studio load the model first.
	StageLoad = "load_model"
	// StageDropThinking is applied on the way upstream, not to the local
	// model; see RepairForUpstream.
	StageDropThinking = "drop_unsigned_thinking"
	// StageDropReasoning is set when a request to a local model leaves out
	// the thinking blocks carrying OpenAI's reasoning (#410), which only
	// OpenAI can read.
	StageDropReasoning = "drop_openai_reasoning"
)

// Normalize rewrites a Claude Code request into one LM Studio accepts, and
// returns the stages it applied.
//
// Five things change (docs/research/traffic.md, "Replay"):
//   - model becomes the local model's id; LM Studio would otherwise answer
//     with whatever happens to be loaded
//   - tool_addition blocks, which carry tool definitions inside messages
//     and which LM Studio rejects, are lifted into the tools array
//   - tools marked defer_loading, placeholders for the above, are dropped
//   - system messages in the middle of the conversation are folded into
//     the user message before them, since many models' chat templates
//     refuse a system message anywhere but first (docs/research/models.md)
//   - tool_reference blocks in tool results, which the Anthropic API
//     expands after a tool search and LM Studio rejects, become text
//     naming the tool (#169)
//   - thinking blocks carrying OpenAI's reasoning in Janus's envelope,
//     encrypted for OpenAI and of no use to any other model, are left out
//     (#410)
//
// Everything else LM Studio tolerates and is left alone.
func Normalize(req *anthropic.Request, localModel string) (stages []string, err error) {
	req.SetModel(localModel)
	stages = append(stages, StageModel)

	tools := make([]anthropic.Tool, 0, len(req.Tools()))
	known := map[string]bool{}
	dropped := false
	for _, t := range req.Tools() {
		if v, ok := t.Field("defer_loading"); ok && string(v) == "true" {
			dropped = true
			continue
		}
		tools = append(tools, t)
		known[t.Name] = true
	}

	messages := req.Messages()
	lifted := false
	for i, m := range messages {
		var kept []anthropic.Block
		changed := false
		for _, b := range m.Blocks() {
			if b.Type != "tool_addition" {
				kept = append(kept, b)
				continue
			}
			changed = true
			var added struct {
				Tool struct {
					Definition json.RawMessage `json:"definition"`
				} `json:"tool"`
			}
			if err := b.Decode(&added); err != nil || len(added.Tool.Definition) == 0 {
				return nil, fmt.Errorf("messages[%d]: a tool_addition block has no tool definition", i)
			}
			tool, err := anthropic.NewTool(added.Tool.Definition)
			if err != nil {
				return nil, fmt.Errorf("messages[%d]: tool_addition: %w", i, err)
			}
			if !known[tool.Name] {
				tools = append(tools, tool)
				known[tool.Name] = true
			}
		}
		if changed {
			lifted = true
			if len(kept) == 0 {
				// A message cannot be empty; say what used to be there.
				kept = []anthropic.Block{anthropic.NewTextBlock("(tool definitions were added here)")}
			}
			messages[i] = m.WithBlocks(kept)
		}
	}

	messages, folded := foldSystem(messages)
	messages, referenced, err := toolReferencesAsText(messages, known)
	if err != nil {
		return nil, err
	}
	carried := dropThinking(messages, janusSignature)
	if lifted || folded || referenced || carried {
		req.SetMessages(messages)
	}
	if lifted {
		stages = append(stages, StageLiftTools)
	}
	if folded {
		stages = append(stages, StageFoldSystem)
	}
	if referenced {
		stages = append(stages, StageToolRefs)
	}
	if dropped {
		stages = append(stages, StageDropDeferred)
	}
	if carried {
		stages = append(stages, StageDropReasoning)
	}
	if lifted || dropped {
		req.SetTools(tools)
	}
	return stages, nil
}

// toolReferencesAsText replaces each tool_reference block inside a tool
// result with a text block naming the tool. Claude Code's tool search
// answers with such blocks, and the Anthropic API expands them; LM Studio
// accepts only text and images there, and refuses the whole request. The
// text says whether the tool is among those the model can call, since a
// reference can name a tool that is no longer offered.
func toolReferencesAsText(messages []anthropic.Message, known map[string]bool) ([]anthropic.Message, bool, error) {
	changed := false
	for i, m := range messages {
		blocks := m.Blocks()
		var out []anthropic.Block
		for j, b := range blocks {
			if b.Type != "tool_result" {
				continue
			}
			raw, ok := b.Field("content")
			if !ok {
				continue
			}
			content, err := anthropic.ParseContent(raw)
			if err != nil {
				return nil, false, fmt.Errorf("messages[%d]: tool_result: %w", i, err)
			}
			replaced := false
			for k, c := range content {
				if c.Type != "tool_reference" {
					continue
				}
				var ref struct {
					ToolName string `json:"tool_name"`
				}
				// A reference that does not decode names no tool, and is
				// answered as one that cannot be called here.
				_ = c.Decode(&ref)
				text := fmt.Sprintf("Tool %s is loaded and can be called.", ref.ToolName)
				if !known[ref.ToolName] {
					text = fmt.Sprintf("Tool %s was found, but it cannot be called here.", ref.ToolName)
				}
				content[k] = anthropic.NewTextBlock(text)
				replaced = true
			}
			if !replaced {
				continue
			}
			if out == nil {
				out = append([]anthropic.Block(nil), blocks...)
			}
			items := make([]json.RawMessage, len(content))
			for k, c := range content {
				items[k] = c.Raw()
			}
			array, _ := json.Marshal(items)
			out[j] = b.With("content", array)
		}
		if out != nil {
			messages[i] = m.WithBlocks(out)
			changed = true
		}
	}
	return messages, changed, nil
}

// foldSystem moves each system message into the user message before it,
// as text marked the way Claude Code marks its own reminders. Claude Code
// always puts a system message straight after a user message, and the two
// arrive together, so a conversation folds to the same bytes on every turn
// and the local model's prompt cache keeps working. A system message with
// no user message before it becomes a user message itself.
func foldSystem(messages []anthropic.Message) ([]anthropic.Message, bool) {
	out := make([]anthropic.Message, 0, len(messages))
	folded := false
	for _, m := range messages {
		if m.Role != "system" {
			out = append(out, m)
			continue
		}
		folded = true
		var blocks []anthropic.Block
		for _, b := range m.Blocks() {
			if b.Type == "text" {
				b = anthropic.NewTextBlock("<system-reminder>\n" + b.Text() + "\n</system-reminder>")
			}
			blocks = append(blocks, b)
		}
		if n := len(out); n > 0 && out[n-1].Role == "user" {
			out[n-1] = out[n-1].WithBlocks(append(append([]anthropic.Block{}, out[n-1].Blocks()...), blocks...))
			continue
		}
		if len(blocks) == 0 {
			continue // nothing to keep, and a message cannot be empty
		}
		out = append(out, m.WithRole("user").WithBlocks(blocks))
	}
	return out, folded
}

// RepairForUpstream removes from a request's history the thinking blocks a
// local model or OpenAI produced, and reports whether it removed any.
//
// The Anthropic API signs the thinking blocks it returns and rejects a
// request that sends one back with a missing or invalid signature
// ("Invalid `signature` in `thinking` block"). A local model's thinking
// blocks have no signature, so a conversation that was answered locally
// for a turn and then goes upstream would fail on them. Thinking is the
// model's scratch work, not part of what it said or did, and dropping an
// earlier turn's is something the API allows. OpenAI's reasoning comes back
// in a thinking block whose signature is Janus's envelope, which starts
// with "janus-" (openai.reasoningPrefix, #410); Claude would refuse it too.
//
// Blocks the API signed itself are never touched: their signature is not
// empty, including when the thinking text is, and it is base64, which
// never starts with "janus-".
func RepairForUpstream(req *anthropic.Request) (repaired bool) {
	messages := req.Messages()
	repaired = dropThinking(messages, func(signature string) bool {
		return signature == "" || janusSignature(signature)
	})
	if repaired {
		req.SetMessages(messages)
	}
	return repaired
}

// janusSignature reports whether a thinking block's signature is one Janus
// made to carry OpenAI's reasoning (openai.reasoningPrefix, #410).
func janusSignature(signature string) bool {
	return strings.HasPrefix(signature, "janus-")
}

// dropThinking removes, in place, the thinking blocks in assistant messages
// whose signature drop picks, and reports whether it removed any. A message
// left with nothing says so, since a message cannot be empty.
func dropThinking(messages []anthropic.Message, drop func(signature string) bool) (dropped bool) {
	for i, m := range messages {
		if m.Role != "assistant" {
			continue
		}
		var kept []anthropic.Block
		changed := false
		for _, b := range m.Blocks() {
			if b.Type == "thinking" {
				var t anthropic.ThinkingBlock
				if b.Decode(&t) == nil && drop(t.Signature) {
					changed = true
					continue
				}
			}
			kept = append(kept, b)
		}
		if !changed {
			continue
		}
		if len(kept) == 0 {
			kept = []anthropic.Block{anthropic.NewTextBlock("(no reply)")}
		}
		messages[i] = m.WithBlocks(kept)
		dropped = true
	}
	return dropped
}
