// Package agent is BLAVINGAD's harness: prompt assembly, the tool-calling
// loop, approvals, parallel tool execution, context compaction, run tracing,
// sub-agents and post-run reflection.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"blavingad/internal/config"
	"blavingad/internal/core"
	"blavingad/internal/llm"
	"blavingad/internal/memory"
	"blavingad/internal/store"
	"blavingad/internal/textutil"
)

type Runner struct {
	cfg       *config.Config
	st        *store.Store
	mem       *memory.Service
	llm       *llm.Client
	reg       *core.Registry
	bus       *core.Bus
	approvals *core.Approvals
	access    *core.Access

	// model router (router.go)
	fastOnce   sync.Once
	fast       *llm.Client
	fastMu     sync.Mutex
	fastKey    string
	fastKeyRef string
	fastKeyAt  time.Time
	resolveKey func(ctx context.Context, ref string) (string, error)

	mu     sync.Mutex
	active map[string]*activeRun
	wg     sync.WaitGroup

	// interrupted lists the runs a restart cut off (filled at startup).
	interrupted []InterruptedRun
}

// InterruptedRun is a run that was still going when the process restarted.
type InterruptedRun struct {
	ID, Source, Channel, ThreadTS, MessageTS, UserID, Input string
	StartedAt                                               time.Time
	Tools                                                   []string // tools it already ran
}

// Interrupted returns (once) the runs cut off by the last restart.
func (r *Runner) Interrupted() []InterruptedRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.interrupted
	r.interrupted = nil
	return out
}

type activeRun struct {
	cancel   context.CancelFunc
	channel  string
	threadTS string
}

type Progress struct {
	// thinking | thought | recall | tool_start | tool_end | note | draft
	// (draft: Text is the reply streamed so far, already redacted; only sent
	// to OnProgress, not to the bus)
	Kind       string `json:"kind"`
	Tool       string `json:"tool,omitempty"`
	Emoji      string `json:"emoji,omitempty"`
	Label      string `json:"label,omitempty"`
	Text       string `json:"text,omitempty"` // thought: reasoning · tool_end: result · tool_denied: profile
	Args       string `json:"args,omitempty"` // tool_start: compact arguments
	Category   string `json:"category,omitempty"`
	Count      int    `json:"count,omitempty"`
	OK         bool   `json:"ok"`
	DurationMs int64  `json:"duration_ms,omitempty"`
	Iteration  int    `json:"iteration"`
}

type Request struct {
	Source      string
	Channel     string
	ChannelName string
	ThreadTS    string
	MessageTS   string
	UserID      string
	UserName    string
	Text        string
	History     []llm.Message
	// Images are pictures attached to the message (vision).
	Images     []llm.Image
	Extra      string
	ParentID   string
	Depth      int
	AllowTools []string
	// Profile restricts tools/memory for the person behind the run (nil =
	// full access, for system runs).
	Profile *core.Profile
	// GrantTools adds tools on top of the profile (e.g. email_reply for an
	// autonomous email run under the guest profile).
	GrantTools []string
	// AutoApprove lists granted tools that run without a human approval;
	// their handlers must scope what they do (see RunContext.EmailID).
	AutoApprove []string
	// EmailID is the incoming email that triggered the run (Source email).
	EmailID    int64
	NoReflect  bool
	OnProgress func(Progress)
	// OnStart receives the run id as soon as it exists.
	OnStart func(runID string)
}

type Result struct {
	RunID     string
	Output    string
	Status    string
	ToolCalls int
	Usage     llm.Usage
	Memories  int // memories recalled into the prompt
	Model     string
	// IterationLimit is true when the tool loop exhausted its step budget and
	// had to force a final answer. It is not a token-limit cut or an error.
	IterationLimit bool
	// Reflecting is true when a background reflection was started; it ends
	// with a run.reflected event.
	Reflecting bool
}

func NewRunner(cfg *config.Config, st *store.Store, mem *memory.Service, client *llm.Client, reg *core.Registry, bus *core.Bus, ap *core.Approvals, access *core.Access) *Runner {
	r := &Runner{cfg: cfg, st: st, mem: mem, llm: client, reg: reg, bus: bus, approvals: ap, access: access, active: map[string]*activeRun{}}
	// Runs interrupted by a restart can never finish here; remember them so
	// the front-ends can relaunch the recent ones.
	if rows, err := st.Rows(`SELECT id, source, COALESCE(channel,'') AS channel, COALESCE(thread_ts,'') AS thread_ts, COALESCE(message_ts,'') AS message_ts, COALESCE(user_id,'') AS user_id, input, started_at FROM runs WHERE status = 'running' AND parent_id IS NULL`); err == nil {
		for _, row := range rows {
			ir := InterruptedRun{ID: fmt.Sprint(row["id"]), Source: fmt.Sprint(row["source"]), Channel: fmt.Sprint(row["channel"]), ThreadTS: fmt.Sprint(row["thread_ts"]),
				MessageTS: fmt.Sprint(row["message_ts"]), UserID: fmt.Sprint(row["user_id"]), Input: fmt.Sprint(row["input"])}
			ir.StartedAt, _ = time.Parse(time.RFC3339Nano, fmt.Sprint(row["started_at"]))
			if tr, err := st.Rows(`SELECT name FROM run_steps WHERE run_id = ? AND kind = 'tool' ORDER BY id`, ir.ID); err == nil {
				for _, t := range tr {
					ir.Tools = append(ir.Tools, fmt.Sprint(t["name"]))
				}
			}
			if slices.Contains(ir.Tools, "self_upgrade") || slices.Contains(ir.Tools, "self_rollback") {
				// The restart was the run's own last step: it already replied.
				st.DB.Exec(`UPDATE runs SET status = 'done', finished_at = ? WHERE id = ?`, store.Now(), ir.ID)
				continue
			}
			r.interrupted = append(r.interrupted, ir)
		}
	}
	st.DB.Exec(`UPDATE runs SET status = 'interrupted', finished_at = ? WHERE status = 'running'`, store.Now())
	r.registerDelegate()
	return r
}

func (r *Runner) Settings() Settings { return LoadSettings(r.st, r.cfg) }

func (r *Runner) ActiveCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.active)
}

// Wait blocks until all runs finish or the timeout elapses.
func (r *Runner) Wait(timeout time.Duration) {
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (r *Runner) Cancel(runID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if a, ok := r.active[runID]; ok {
		a.cancel()
		return true
	}
	return false
}

func (r *Runner) CancelThread(channel, thread string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, a := range r.active {
		if a.channel == channel && (a.threadTS == thread || thread == "") {
			a.cancel()
			n++
		}
	}
	return n
}

func (r *Runner) step(runID, kind, name, input, output, status string, dur time.Duration, tokens int) {
	r.stepUsage(runID, kind, name, input, output, status, dur, tokens, nil)
}

// stepUsage records a step with a token detail (JSON in run_steps.usage):
// for model calls the input/cache/output split, for the "context" step the
// size of each prompt section.
func (r *Runner) stepUsage(runID, kind, name, input, output, status string, dur time.Duration, tokens int, usage any) {
	input, output = core.Secrets.Redact(input), core.Secrets.Redact(output)
	var u any
	if usage != nil {
		if b, err := json.Marshal(usage); err == nil {
			u = string(b)
		}
	}
	r.st.DB.Exec(`INSERT INTO run_steps(run_id, kind, name, input, output, status, duration_ms, tokens, created_at, usage) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		runID, kind, name, input, output, status, dur.Milliseconds(), tokens, store.Now(), u)
	r.bus.Publish("run.step", map[string]any{"run_id": runID, "kind": kind, "name": name, "status": status, "duration_ms": dur.Milliseconds()})
}

// Run executes one agent turn end-to-end.
func (r *Runner) Run(parent context.Context, req Request) (res Result) {
	s := r.Settings()
	mainModel := s.Model
	rcfg := r.RouterConfig()
	routeFast, routeWhy := r.Route(req)
	if routeFast {
		s.Model, s.onFast = rcfg.Model, true
	}
	res.RunID = store.NewID("run")
	res.Status = "running"
	r.wg.Add(1)
	defer r.wg.Done()

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	r.mu.Lock()
	r.active[res.RunID] = &activeRun{cancel: cancel, channel: req.Channel, threadTS: textutil.FirstNonEmpty(req.ThreadTS, req.MessageTS)}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.active, res.RunID)
		r.mu.Unlock()
	}()

	r.st.DB.Exec(`INSERT INTO runs(id, parent_id, source, channel, channel_name, thread_ts, message_ts, user_id, user_name, input, status, model, started_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, res.RunID, nullable(req.ParentID), req.Source, req.Channel, req.ChannelName, req.ThreadTS, req.MessageTS,
		req.UserID, req.UserName, req.Text, "running", s.Model, store.Now())
	r.bus.Publish("run.started", map[string]any{"id": res.RunID, "source": req.Source, "user": req.UserName, "input": textutil.Short(req.Text, 200), "parent_id": req.ParentID})
	if req.OnStart != nil {
		req.OnStart(res.RunID)
	}
	if rcfg.Enabled {
		r.step(res.RunID, "route", s.Model, map[bool]string{true: "fast", false: "main"}[routeFast], routeWhy, "ok", 0, 0)
	}
	fastErrors := 0
	escalate := func(why string) {
		if !s.onFast {
			return
		}
		s.Model, s.onFast = mainModel, false
		res.Model = mainModel
		r.st.DB.Exec(`UPDATE runs SET model = ? WHERE id = ?`, mainModel, res.RunID)
		r.step(res.RunID, "route", mainModel, "escalate", why, "ok", 0, 0)
	}
	progress := func(p Progress) {
		if req.OnProgress != nil {
			req.OnProgress(p)
		}
		r.bus.Publish("run.progress", map[string]any{"run_id": res.RunID, "progress": p})
	}

	prof := req.Profile
	if prof == nil {
		full := r.access.Full()
		prof = &full
	}
	rc := &core.RunContext{RunID: res.RunID, Source: req.Source, Channel: req.Channel, ChannelName: req.ChannelName, ThreadTS: req.ThreadTS,
		MessageTS: req.MessageTS, UserID: req.UserID, UserName: req.UserName, Depth: req.Depth, Profile: prof, EmailID: req.EmailID,
		Progress: func(line string) { progress(Progress{Kind: "note", Label: line}) }}

	var runErr error
	defer func() {
		if p := recover(); p != nil {
			runErr = fmt.Errorf("panic: %v", p)
			slog.Error("run panic", "err", p, "stack", string(debug.Stack()))
		}
		status := "done"
		errText := ""
		switch {
		case errors.Is(runErr, context.Canceled) || (runErr == nil && ctx.Err() != nil):
			status = "cancelled"
			if res.Output == "" {
				res.Output = "🛑 Stopped."
			}
		case runErr != nil:
			status = "error"
			errText = runErr.Error()
			if res.Output == "" {
				res.Output = "😵 Oops, I hit an error: " + textutil.Short(errText, 400)
			}
		}
		res.Status = status
		res.Output = core.Secrets.Redact(res.Output)
		r.st.DB.Exec(`UPDATE runs SET output = ?, status = ?, error = ?, tool_calls = ?, prompt_tokens = ?, completion_tokens = ?, cache_read_tokens = ?, cache_write_tokens = ?, finished_at = ? WHERE id = ?`,
			res.Output, status, nullable(errText), res.ToolCalls, res.Usage.PromptTokens, res.Usage.CompletionTokens, res.Usage.CacheReadTokens, res.Usage.CacheWriteTokens, store.Now(), res.RunID)
		r.bus.Publish("run.finished", map[string]any{"id": res.RunID, "status": status, "output": textutil.Short(res.Output, 300), "tool_calls": res.ToolCalls, "iteration_limit": res.IterationLimit})
	}()

	if !r.cfg.LLMConfigured() {
		runErr = errors.New("no model configured (LLM_BASE_URL / LLM_MODEL)")
		return
	}

	query := req.Text
	if len(req.History) > 0 {
		query = lastUserText(req.History) + "\n" + req.Text
	}
	sysParts, mems := r.systemParts(ctx, rc, query, req.Extra, s)
	sysTexts := make([]string, len(sysParts))
	for i, p := range sysParts {
		sysTexts[i] = p.Text
	}
	sys := strings.Join(sysTexts, "\n\n")
	res.Memories, res.Model = len(mems), s.Model
	if len(mems) > 0 {
		ids := make([]string, len(mems))
		for i, m := range mems {
			ids[i] = fmt.Sprint(m.ID)
		}
		r.step(res.RunID, "recall", "memory", query, strings.Join(ids, ","), "ok", 0, 0)
		progress(Progress{Kind: "recall", Count: len(mems)})
	}
	msgs := []llm.Message{{Role: "system", Content: sys}}
	msgs = append(msgs, req.History...)
	msgs = append(msgs, llm.Message{Role: "user", Content: req.Text, Images: req.Images})
	if len(req.Images) > 0 {
		r.step(res.RunID, "vision", "images", "", fmt.Sprintf("%d image(s) attached to the message", len(req.Images)), "ok", 0, 0)
	}

	var requested map[string]bool
	if req.AllowTools != nil {
		requested = map[string]bool{}
		for _, t := range req.AllowTools {
			requested[t] = true
		}
	}
	deny := map[string]bool{}
	if req.Depth >= 2 {
		deny = map[string]bool{"delegate": true, "self_upgrade": true, "self_rollback": true}
	}
	grant := map[string]bool{}
	for _, t := range req.GrantTools {
		grant[t] = true
	}
	rc.Allowed = map[string]bool{}
	for _, t := range r.reg.All() {
		if (prof.Allows(t) || grant[t.Name]) && (requested == nil || requested[t.Name]) && !deny[t.Name] {
			rc.Allowed[t.Name] = true
		}
	}
	for _, t := range req.AutoApprove {
		if rc.Allowed[t] {
			if rc.AutoApprove == nil {
				rc.AutoApprove = map[string]bool{}
			}
			rc.AutoApprove[t] = true
		}
	}
	defs := r.reg.DefinitionsFor(rc.Profile, rc.Allowed, nil)
	r.recordContext(res.RunID, sysParts, defs, req)
	if !prof.IsAdmin() {
		r.step(res.RunID, "access", prof.Name, prof.Emoji+" "+prof.Label, fmt.Sprintf("%d tools allowed · memory %s", len(defs), prof.Memory), "ok", 0, 0)
	}

	maxIter := s.MaxIterations
	if req.Depth > 0 && maxIter > 20 {
		maxIter = 20
	}
	if prof.MaxIterations > 0 && prof.MaxIterations < maxIter {
		maxIter = prof.MaxIterations
	}
	temp := s.Temperature
	narration := "" // last text the model wrote next to tool calls
	retries := 0    // consecutive failed / truncated model calls
	partial := ""   // answer text already written before a max-tokens cut
	boost := 0      // bigger output budget after a cut
	var repeat repeatedToolCall
	for iter := 1; iter <= maxIter; iter++ {
		if ctx.Err() != nil {
			runErr = ctx.Err()
			return
		}
		r.st.DB.Exec(`UPDATE runs SET iterations = ? WHERE id = ?`, iter, res.RunID)
		msgs = r.compact(ctx, res.RunID, msgs, s)
		if s.onFast && rcfg.EscalateAfter > 0 && iter > rcfg.EscalateAfter {
			escalate(fmt.Sprintf("still working after %d steps on the fast model", rcfg.EscalateAfter))
		}
		progress(Progress{Kind: "thinking", Iteration: iter})
		start := time.Now()
		creq := llm.Request{Model: s.Model, Messages: msgs, Tools: defs, Temperature: &temp, MaxTokens: max(r.cfg.LLMMaxTokens, boost)}
		if req.Depth == 0 && req.OnProgress != nil {
			creq.OnText = draftStreamer(func(text string) { req.OnProgress(Progress{Kind: "draft", Text: text, Iteration: iter}) })
		}
		resp, err := r.chatClient(s).Chat(ctx, creq)
		if req.Depth == 0 && req.OnProgress != nil {
			req.OnProgress(Progress{Kind: "draft", Text: "", Iteration: iter}) // the turn is over: drop the draft
		}
		if err != nil {
			r.step(res.RunID, "llm", s.Model, "", err.Error(), "error", time.Since(start), 0)
			if s.onFast && ctx.Err() == nil {
				escalate("fast model error: " + textutil.Short(core.Secrets.Redact(err.Error()), 200))
				iter--
				continue
			}
			var httpErr *llm.HTTPError
			permanent := errors.As(err, &httpErr) && httpErr.Permanent()
			if permanent {
				progress(Progress{Kind: "note", Label: "permanent model error, not retrying"})
			} else if ctx.Err() == nil && retries < s.LLMRetries {
				retries++
				progress(Progress{Kind: "note", Label: fmt.Sprintf("model error, retrying (%d/%d)", retries, s.LLMRetries)})
				if sleepCtx(ctx, time.Duration(retries)*5*time.Second) {
					iter--
					continue
				}
			}
			runErr = err
			return
		}
		addUsage(&res.Usage, resp.Usage)
		if cut := resp.FinishReason == "length" || resp.FinishReason == "max_tokens"; cut && retries < s.LLMRetries {
			// The reply was cut by the output token limit: keep what was
			// written, drop half-written tool calls, and ask it to go on.
			retries++
			boost = min(max(r.cfg.LLMMaxTokens, 4096)*2, 64000)
			text := core.Secrets.Redact(resp.Message.Content)
			r.stepUsage(res.RunID, "llm", s.Model+" (cut off)", "", fmt.Sprintf("finish_reason=%s · resuming (%d/%d)\n\n%s", resp.FinishReason, retries, s.LLMRetries, text), "error", time.Since(start), resp.Usage.PromptTokens+resp.Usage.CompletionTokens, usageDetail(resp.Usage))
			progress(Progress{Kind: "note", Label: fmt.Sprintf("reply cut by max tokens, resuming (%d/%d)", retries, s.LLMRetries)})
			nudge := "[System] Your reply was cut off by the output token limit. Continue exactly where you stopped, without repeating what you already wrote."
			if len(resp.Message.ToolCalls) == 0 && strings.TrimSpace(text) == "" {
				nudge = "[System] Your whole output budget went into thinking and nothing was written. Think less: take the next concrete step now (a tool call, or your answer). Split big work into several smaller steps."
			} else if len(resp.Message.ToolCalls) > 0 {
				nudge = "[System] Your reply was cut off by the output token limit while writing a tool call, so the call was dropped and NOT executed. Redo it with smaller arguments (split big files or texts into several steps)."
			} else {
				partial += text
			}
			if strings.TrimSpace(text) != "" || len(resp.Message.ToolCalls) > 0 {
				msgs = append(msgs, llm.Message{Role: "assistant", Content: textutil.FirstNonEmpty(strings.TrimSpace(text), "…")})
			}
			msgs = append(msgs, llm.Message{Role: "user", Content: nudge})
			repeat.reset() // this turn was discarded, not a real tool sequence
			iter--
			continue
		}
		if s.onFast {
			if t := heavyCall(rcfg, resp.Message.ToolCalls); t != "" {
				// Heavy work: drop this reply and let the main model redo the step.
				r.stepUsage(res.RunID, "llm", s.Model+" (handed over)", t, resp.Message.Content, "ok", time.Since(start), resp.Usage.PromptTokens+resp.Usage.CompletionTokens, usageDetail(resp.Usage))
				escalate("fast model reached for " + t)
				iter--
				continue
			}
		}
		retries = 0
		var names []string
		for _, tc := range resp.Message.ToolCalls {
			names = append(names, tc.Function.Name)
		}
		r.stepUsage(res.RunID, "llm", s.Model, strings.Join(names, ", "), resp.Message.Content, "ok", time.Since(start), resp.Usage.PromptTokens+resp.Usage.CompletionTokens, usageDetail(resp.Usage))
		resp.Message.Content = core.Secrets.Redact(resp.Message.Content)
		msgs = append(msgs, resp.Message)
		// Surface the model's thinking: native reasoning when the provider
		// exposes it, otherwise the narration it writes next to tool calls.
		if thought := textutil.FirstNonEmpty(resp.Reasoning, map[bool]string{true: resp.Message.Content}[len(resp.Message.ToolCalls) > 0]); thought != "" {
			thought = core.Secrets.Redact(thought)
			r.step(res.RunID, "thought", "thinking", "", thought, "ok", 0, 0)
			progress(Progress{Kind: "thought", Text: thought, Iteration: iter})
		}

		if len(resp.Message.ToolCalls) > 0 && strings.TrimSpace(resp.Message.Content) != "" {
			narration = resp.Message.Content
		}
		if len(resp.Message.ToolCalls) == 0 {
			// A model occasionally answers "done" from the thread history without
			// doing anything (five false PDF uploads on 2026-12-17). Give it one
			// explicit chance to act only when an action request got a completion
			// claim: refusals, opinions and conversational replies need no nudge.
			if iter == 1 && len(defs) > 0 && res.ToolCalls == 0 && partial == "" && req.Depth == 0 && req.Source != "self" && needsActionNudge(req.Text, resp.Message.Content) {
				r.step(res.RunID, "action_guard", "no_tool_reply", "", resp.Message.Content, "nudged", 0, 0)
				msgs = append(msgs, llm.Message{Role: "user", Content: "[System] Internal action guard, not a user message. Never answer this notice, discuss it, or justify why you did not use tools. Your next visible reply must address the ORIGINAL user request. If that request asks you to do, change, check, find, send or verify something, do it NOW with the available tools; never infer completion from earlier messages. If no tool is needed, simply answer the original request normally, as if this notice did not exist; you may reuse your previous answer when it was already appropriate. Only explain a blocker when there is a real, concrete one.\nIMPORTANT: if your previous reply asserted a fact you had not verified in THIS run (a state, a config, a version, a test result, \"it works\"), treat it as UNRELIABLE: re-check it with a tool now and explicitly correct yourself if it was wrong. Do not repeat the claim."})
				continue
			}
			res.Output = strings.TrimSpace(partial + resp.Message.Content)
			if res.Output == "" {
				res.Output = r.recoverEmpty(ctx, res.RunID, s, msgs[:len(msgs)-1], resp, narration, &res.Usage)
			}
			break
		}
		partial, boost = "", 0
		if len(resp.Message.ToolCalls) == 1 && repeat.observe(resp.Message.ToolCalls[0]) {
			// The third identical call is NOT executed: repeating a tool with the
			// exact same arguments cannot produce new information and may repeat
			// an external side effect. Give the model an explicit way out.
			tc := resp.Message.ToolCalls[0]
			warning := fmt.Sprintf("Loop guard: %s was requested three times in a row with the exact same arguments. This third call was NOT executed. Do not repeat it. Read the previous tool result, then choose a different approach: change the arguments or tool, ask the person a targeted question, or explain the blocker and stop.", tc.Function.Name)
			r.step(res.RunID, "loop_guard", tc.Function.Name, tc.Function.Arguments, warning, "blocked", 0, 0)
			progress(Progress{Kind: "note", Label: "identical tool call repeated 3 times — loop interrupted", Iteration: iter})
			msgs = append(msgs, llm.Message{Role: "tool", ToolCallID: tc.ID, Name: tc.Function.Name, Content: warning})
			continue
		}
		results := r.execTools(ctx, rc, resp.Message.ToolCalls, progress, iter)
		res.ToolCalls += len(results)
		if s.onFast && rcfg.EscalateOnErrors > 0 {
			for _, out := range results {
				if strings.HasPrefix(out, "Error") || strings.HasPrefix(out, "Internal tool error") {
					fastErrors++
				}
			}
			if fastErrors >= rcfg.EscalateOnErrors {
				escalate(fmt.Sprintf("%d failed tool calls on the fast model", fastErrors))
			}
		}
		for i, tc := range resp.Message.ToolCalls {
			content, imgs := toolImages(results[i])
			msgs = append(msgs, llm.Message{Role: "tool", ToolCallID: tc.ID, Name: tc.Function.Name, Content: content, Images: imgs})
		}
		msgs = llm.CapImages(msgs, maxContextImages)
		if iter == maxIter {
			res.IterationLimit = true
			r.step(res.RunID, "iteration_limit", "step limit", fmt.Sprintf("%d", maxIter), "The tool loop exhausted its step budget; a final answer was forced.", "limit", 0, 0)
			msgs = append(msgs, llm.Message{Role: "user", Content: "[System] Step limit reached. Answer now without calling any tool: summarize what you did, the result, and what is left to do."})
			resp, err := r.chatClient(s).Chat(ctx, llm.Request{Model: s.Model, Messages: msgs, Temperature: &temp, MaxTokens: r.cfg.LLMMaxTokens})
			if err != nil {
				runErr = err
				return
			}
			addUsage(&res.Usage, resp.Usage)
			r.stepUsage(res.RunID, "llm", s.Model+" (step limit)", "", resp.Message.Content, "ok", 0, resp.Usage.PromptTokens+resp.Usage.CompletionTokens, usageDetail(resp.Usage))
			res.Output = strings.TrimSpace(core.Secrets.Redact(resp.Message.Content))
			if res.Output == "" {
				res.Output = r.recoverEmpty(ctx, res.RunID, s, msgs, resp, narration, &res.Usage)
			}
		}
	}

	if s.Reflection && !req.NoReflect && req.Depth == 0 && req.Source != "self" && prof.Memory == "full" {
		res.Reflecting = true
		go r.reflect(res.RunID, rc, msgs)
	}
	return
}

// recoverEmpty handles a final reply with no text. Models do this when their
// token budget went into reasoning (finish_reason length/max_tokens), when
// Claude decides it already "said" everything before its tool calls, or when
// a gateway puts the text somewhere unexpected. The raw reply is recorded in
// the trace, then the model is asked once more — without tools, with a
// bigger budget if it ran out — before falling back to its reasoning or its
// last narration.
func (r *Runner) recoverEmpty(ctx context.Context, runID string, s Settings, history []llm.Message, empty *llm.Response, narration string, usage *llm.Usage) string {
	finish := textutil.FirstNonEmpty(empty.FinishReason, "unknown")
	diag := fmt.Sprintf("finish_reason=%s · reasoning=%d chars · completion_tokens=%d\n\nraw response:\n%s",
		finish, len(empty.Reasoning), empty.Usage.CompletionTokens, empty.Raw)
	r.step(runID, "llm", "empty reply", "", diag, "error", 0, 0)
	slog.Warn("empty model reply, asking again", "run", runID, "model", s.Model, "finish_reason", finish, "raw", core.Secrets.Redact(clip(empty.Raw, 1500)))

	maxTokens := r.cfg.LLMMaxTokens
	if finish == "length" || finish == "max_tokens" {
		maxTokens = min(max(maxTokens, 4096)*2, 64000)
	}
	msgs := append(append([]llm.Message{}, history...), llm.Message{Role: "user",
		Content: "[System] Your last reply was empty. Write your final answer to the user now, as plain text, based on what you did above. Do not call any tool."})
	temp := s.Temperature
	start := time.Now()
	resp, err := r.chatClient(s).Chat(ctx, llm.Request{Model: s.Model, Messages: msgs, Temperature: &temp, MaxTokens: maxTokens})
	if err == nil {
		addUsage(usage, resp.Usage)
		out := core.Secrets.Redact(strings.TrimSpace(resp.Message.Content))
		r.stepUsage(runID, "llm", s.Model+" (retry)", "", out, map[bool]string{true: "ok", false: "error"}[out != ""], time.Since(start), resp.Usage.PromptTokens+resp.Usage.CompletionTokens, usageDetail(resp.Usage))
		if out != "" {
			return out
		}
		if strings.TrimSpace(resp.Reasoning) != "" {
			return core.Secrets.Redact(strings.TrimSpace(resp.Reasoning))
		}
	} else {
		r.step(runID, "llm", s.Model+" (retry)", "", err.Error(), "error", time.Since(start), 0)
	}
	if strings.TrimSpace(empty.Reasoning) != "" {
		return core.Secrets.Redact(strings.TrimSpace(empty.Reasoning))
	}
	if strings.TrimSpace(narration) != "" {
		return strings.TrimSpace(narration)
	}
	return fmt.Sprintf("🤷 The model finished without writing an answer (finish reason: %s). The raw reply is in the trace.", finish)
}

// repeatedToolCall tracks one consecutive sequence of identical single tool
// calls. JSON arguments are canonicalized recursively, including stringified
// nested JSON (notably mcp.arguments), so encoding differences do not let a
// loop slip through. A different call, or a parallel batch, resets it.
type repeatedToolCall struct {
	name  string
	args  string
	count int
}

func (r *repeatedToolCall) reset() { *r = repeatedToolCall{} }

// canonicalJSON normalizes object key order and whitespace. Some tools accept
// a nested object either directly or as a JSON-encoded string; normalize those
// strings too, recursively, so switching representation cannot evade the guard.
func canonicalJSON(raw string) string {
	var value any
	if json.Unmarshal([]byte(raw), &value) != nil {
		return raw
	}
	value = normalizeJSONStrings(value)
	if canonical, err := json.Marshal(value); err == nil {
		return string(canonical)
	}
	return raw
}

func normalizeJSONStrings(value any) any {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			v[key] = normalizeJSONStrings(child)
		}
	case []any:
		for i, child := range v {
			v[i] = normalizeJSONStrings(child)
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			var nested any
			if json.Unmarshal([]byte(trimmed), &nested) == nil {
				return normalizeJSONStrings(nested)
			}
		}
	}
	return value
}

// observe reports whether this is the third identical call in a row.
func (r *repeatedToolCall) observe(call llm.ToolCall) bool {
	args := canonicalJSON(call.Function.Arguments)
	if call.Function.Name == r.name && args == r.args {
		r.count++
	} else {
		r.name, r.args, r.count = call.Function.Name, args, 1
	}
	if r.count < 3 {
		return false
	}
	// Reset after firing so a model that ignores the warning gets a fresh
	// two-call runway before the next intervention, not an immediate block.
	r.count = 0
	return true
}

// execTools runs a batch of tool calls. Calls that need no approval run in
// parallel; approval-gated calls run one by one so prompts stay readable.
func (r *Runner) execTools(ctx context.Context, rc *core.RunContext, calls []llm.ToolCall, progress func(Progress), iter int) []string {
	results := make([]string, len(calls))
	var wg sync.WaitGroup
	var gated []int
	for i, tc := range calls {
		if t, ok := r.reg.Get(tc.Function.Name); ok && r.needsApproval(t, json.RawMessage(tc.Function.Arguments)) {
			gated = append(gated, i)
			continue
		}
		wg.Add(1)
		go func(i int, tc llm.ToolCall) {
			defer wg.Done()
			results[i] = r.execTool(ctx, rc, tc, progress, iter)
		}(i, tc)
	}
	wg.Wait()
	for _, i := range gated {
		results[i] = r.execTool(ctx, rc, calls[i], progress, iter)
	}
	return results
}

func (r *Runner) needsApproval(t *core.Tool, args json.RawMessage) bool {
	if r.reg.CallPolicy(t, args) != core.PolicyApprove {
		return false
	}
	if t.CallPolicy != nil && t.CallPolicy(args) == core.PolicyApprove {
		return true // an explicit per-call "approve" beats read-only refinements
	}
	return t.NeedsApproval == nil || t.NeedsApproval(args)
}

func (r *Runner) execTool(ctx context.Context, rc *core.RunContext, tc llm.ToolCall, progress func(Progress), iter int) (out string) {
	name := tc.Function.Name
	args := json.RawMessage(tc.Function.Arguments)
	start := time.Now()
	t, ok := r.reg.Get(name)
	if !ok || !t.IsAvailable() {
		out = fmt.Sprintf("Error: the tool %q does not exist or is not configured.", name)
		r.step(rc.RunID, "tool", name, string(args), out, "error", 0, 0)
		return
	}
	if rc.Allowed != nil && !rc.Allowed[name] {
		out = fmt.Sprintf("Denied: the tool %q is not allowed for this person's access profile (%s). This is an access rule, not a filesystem or vault permission problem: say so plainly, do without it, or suggest they ask an admin for access.", name, rc.Profile.Label)
		r.step(rc.RunID, "tool", name, string(args), out, "denied", 0, 0)
		progress(Progress{Kind: "tool_denied", Tool: name, Emoji: t.Emoji, Label: t.Label(args), Text: rc.Profile.Emoji + " " + rc.Profile.Label, Iteration: iter})
		return
	}
	label := core.Secrets.Redact(t.Label(args))
	progress(Progress{Kind: "tool_start", Tool: name, Emoji: t.Emoji, Label: label, Category: t.Category, Args: core.Secrets.Redact(compactArgs(args)), Iteration: iter})
	status := "ok"
	defer func() {
		if p := recover(); p != nil {
			out = fmt.Sprintf("Internal tool error: %v", p)
			status = "error"
			slog.Error("tool panic", "tool", name, "err", p, "stack", string(debug.Stack()))
		}
		// Whatever a tool printed, known secrets never reach the model.
		out = core.Secrets.Redact(out)
		// The result is resent on every later model call: show its weight.
		r.stepUsage(rc.RunID, "tool", name, string(args), out, status, time.Since(start), 0, map[string]int{"result_est": estTokens(out), "args_est": estTokens(string(args))})
		progress(Progress{Kind: "tool_end", Tool: name, Emoji: t.Emoji, Label: label, Category: t.Category, OK: status == "ok", Text: clip(out, 1500), DurationMs: time.Since(start).Milliseconds(), Iteration: iter})
	}()

	if r.reg.CallPolicy(t, args) == core.PolicyOff {
		status = "error"
		return "This tool (or this target, e.g. this MCP server) has been disabled by an admin."
	}
	if r.needsApproval(t, args) && !rc.AutoApprove[name] {
		astart := time.Now()
		err := r.approvals.Request(ctx, rc, t, args)
		decision, note := "approved", ""
		if err != nil {
			decision, note = "denied", err.Error()
		}
		r.step(rc.RunID, "approval", name, string(args), note, decision, time.Since(astart), 0)
		if err != nil {
			status = "denied"
			if errors.Is(err, core.ErrDenied) {
				return "❌ A human denied this action. Don't try to work around it; offer an alternative or ask what they prefer."
			}
			return "❌ Action not approved: " + err.Error()
		}
	}
	tctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	result, err := t.Handler(tctx, rc, args)
	if err != nil {
		status = "error"
		return "Error: " + clip(err.Error(), 12000)
	}
	if strings.TrimSpace(result) == "" {
		result = "(ok, no output)"
	}
	return clip(result, 16000)
}

// compact keeps the conversation inside the context window: first old tool
// outputs are shrunk, then the middle of the conversation is summarised.
func (r *Runner) compact(ctx context.Context, runID string, msgs []llm.Message, s Settings) []llm.Message {
	limit := int(float64(r.cfg.LLMContextLimit) * 0.7)
	if llm.EstimateTokens(msgs) < limit {
		return msgs
	}
	for i := 1; i < len(msgs)-6; i++ {
		if msgs[i].Role == "tool" && len(msgs[i].Content) > 1500 {
			msgs[i].Content = clip(msgs[i].Content, 1500) + "\n[output shortened to save context]"
		}
	}
	if llm.EstimateTokens(msgs) < limit || len(msgs) < 12 {
		return msgs
	}
	cut := len(msgs) - 8
	for cut > 2 && msgs[cut].Role == "tool" {
		cut--
	}
	middle := msgs[1:cut]
	var b strings.Builder
	for _, m := range middle {
		switch {
		case m.Role == "tool":
			fmt.Fprintf(&b, "[result %s] %s\n", m.Name, clip(m.Content, 600))
		case len(m.ToolCalls) > 0:
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "[call %s] %s\n", tc.Function.Name, clip(tc.Function.Arguments, 300))
			}
			if m.Content != "" {
				fmt.Fprintf(&b, "[assistant] %s\n", clip(m.Content, 800))
			}
		default:
			fmt.Fprintf(&b, "[%s] %s\n", m.Role, clip(m.Content, 1500))
		}
	}
	start := time.Now()
	summary := clip(b.String(), 12000)
	resp, err := r.bgChat(ctx, llm.Request{Model: s.FastModel, MaxTokens: 1500, Temperature: llm.F(0.2), Messages: []llm.Message{
		{Role: "system", Content: "Faithfully summarize this part of an AI agent's conversation: goals, decisions, facts discovered, important files/URLs/IDs, what is left to do. Dense bullet list."},
		{Role: "user", Content: summary},
	}})
	if err == nil && resp.Message.Content != "" {
		summary = resp.Message.Content
	}
	r.step(runID, "compact", "contexte", fmt.Sprintf("%d messages", len(middle)), summary, "ok", time.Since(start), 0)
	out := []llm.Message{msgs[0], {Role: "user", Content: "[Automatic summary of the previous exchanges]\n" + summary}}
	if msgs[cut].Role == "assistant" {
		out = append(out, llm.Message{Role: "user", Content: "(continued)"})
	}
	return append(out, msgs[cut:]...)
}

func (r *Runner) registerDelegate() {
	r.reg.Add(&core.Tool{
		Name: "delegate", Category: "system", Emoji: "🧑‍🚀",
		Description: "Hand a subtask to a sub-agent that has the same tools as you, works autonomously and then reports back. Call it several times in the same turn to parallelize (e.g. research on several topics).",
		Params: core.Obj(map[string]any{
			"task":  core.Str("Complete, self-contained instructions for the sub-agent (it does not see your conversation)."),
			"tools": core.StrList("Optional: restrict it to these tools."),
		}, "task"),
		Summarize: func(args json.RawMessage) string {
			var a struct{ Task string }
			json.Unmarshal(args, &a)
			return "Sub-agent: " + textutil.Short(a.Task, 70)
		},
		Handler: func(ctx context.Context, rc *core.RunContext, args json.RawMessage) (string, error) {
			a, err := core.Parse[struct {
				Task  string   `json:"task"`
				Tools []string `json:"tools"`
			}](args)
			if err != nil {
				return "", err
			}
			if rc.Depth >= 2 {
				return "", errors.New("maximum delegation depth reached")
			}
			// The sub-agent never gets more than its parent.
			var allowed []string
			for name := range rc.Allowed {
				if len(a.Tools) == 0 || slices.Contains(a.Tools, name) {
					allowed = append(allowed, name)
				}
			}
			res := r.Run(ctx, Request{
				Source: "subagent", Channel: rc.Channel, ChannelName: rc.ChannelName, ThreadTS: rc.ThreadTS, MessageTS: rc.MessageTS,
				UserID: rc.UserID, UserName: rc.UserName, Text: a.Task, ParentID: rc.RunID, Depth: rc.Depth + 1,
				AllowTools: allowed, Profile: rc.Profile, NoReflect: true,
				OnProgress: func(p Progress) {
					if p.Kind == "tool_start" && rc.Progress != nil {
						rc.Progress("↳ " + p.Emoji + " " + p.Label)
					}
				},
			})
			if res.Status != "done" {
				return "", fmt.Errorf("the sub-agent failed (%s): %s", res.Status, res.Output)
			}
			return fmt.Sprintf("Sub-agent report (%d tools used):\n\n%s", res.ToolCalls, res.Output), nil
		},
	})
}

// compactArgs renders tool arguments on one line for humans.
func compactArgs(args json.RawMessage) string {
	var v any
	if json.Unmarshal(args, &v) != nil {
		return clip(string(args), 600)
	}
	if m, ok := v.(map[string]any); ok && len(m) == 0 {
		return ""
	}
	b, _ := json.Marshal(v)
	return clip(string(b), 600)
}

// needsActionNudge reports whether a first no-tool reply claims requested work
// is complete. Keep this conservative: an unnecessary nudge wastes a turn and
// can pressure a legitimate refusal into taking an action.
func needsActionNudge(request, reply string) bool {
	req := strings.ToLower(request)
	out := strings.ToLower(reply)
	actionRequest := false
	for _, phrase := range []string{
		" upload", "upload ", "send ", "envoie", "envoyer", "deploy", "déploy", "deploie",
		"create ", "créer", "crée ", "make ", "fait ", "faire ", "edit ", "modifie", "change ",
		"fix ", "corrige", "check ", "vérifie", "verifie", "test ", "teste ", "find ", "cherche",
		"search ", "recherche", "download", "télécharge", "publish", "publie", "post ", "postes",
		"reply ", "réponds", "reponds", "write ", "écris", "ecris", "run ", "lance ", "install",
	} {
		if strings.Contains(req, phrase) {
			actionRequest = true
			break
		}
	}
	if !actionRequest {
		return false
	}
	// Questions, gratitude and explicit refusals are answers, not false claims.
	for _, phrase := range []string{"?", "merci", "thank", "je ne ", "je n’", "je n'", "i can't", "i cannot", "i won't", "i will not", "i don't", "i do not", "nan,", "non,", "désolé", "desole"} {
		if strings.Contains(out, phrase) {
			return false
		}
	}
	for _, phrase := range []string{
		"done", "sent", "uploaded", "deployed", "created", "fixed", "verified", "tested", "published", "posted",
		"c’est envoyé", "c'est envoyé", "envoyé", "envoye", "répondu", "repondu", "c’est fait", "c'est fait",
		"déployé", "deploye", "créé", "cree", "corrigé", "corrige", "vérifié", "verifie", "testé", "teste",
		"publié", "publie", "uploadé", "uploade", "fichier joint", "attached",
	} {
		if strings.Contains(out, phrase) {
			return true
		}
	}
	return false
}

func lastUserText(h []llm.Message) string {
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Role == "user" {
			return h[i].Content
		}
	}
	return ""
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	head := max * 2 / 3
	return s[:head] + fmt.Sprintf("\n…[%d characters omitted]…\n", len(s)-max) + s[len(s)-(max-head):]
}

// maxContextImages caps how many pictures stay in one run's context.
const maxContextImages = 8

// toolImages turns `[[image:/path]]` markers printed by a tool into images
// the model can see (vision). Unreadable files become a note in the text.
func toolImages(out string) (string, []llm.Image) {
	text, paths := llm.ExtractImageMarkers(out)
	if len(paths) == 0 {
		return out, nil
	}
	var imgs []llm.Image
	for _, p := range paths {
		img, err := llm.LoadImage(p)
		if err != nil {
			text += "\n[image not attached: " + err.Error() + "]"
			continue
		}
		imgs = append(imgs, img)
	}
	if text == "" {
		text = fmt.Sprintf("(%d image(s) attached)", len(imgs))
	}
	return text, imgs
}

// draftStreamer turns LLM text deltas into "reply so far" updates. Text is
// redacted as a whole and only released up to the last whitespace, so a
// secret is never shown half-written (before redaction could match it).
func draftStreamer(emit func(string)) func(string) {
	var buf strings.Builder
	last := ""
	return func(delta string) {
		buf.WriteString(delta)
		text := buf.String()
		cut := strings.LastIndexAny(text, " \n\t")
		if cut <= 0 {
			return
		}
		shown := core.Secrets.Redact(text[:cut])
		if shown != last {
			last = shown
			emit(shown)
		}
	}
}

// sleepCtx waits d, or returns false early if ctx is cancelled.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
