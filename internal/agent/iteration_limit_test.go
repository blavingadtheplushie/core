package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"blavingad/internal/config"
	"blavingad/internal/core"
	"blavingad/internal/llm"
	"blavingad/internal/memory"
	"blavingad/internal/store"
)

func TestIterationLimitIsReportedOnlyAfterForcedAnswer(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message `json:"messages"`
			Tools    []any         `json:"tools"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		call := calls.Add(1)
		msg := map[string]any{"role": "assistant", "content": "finished"}
		if call == 1 {
			msg = map[string]any{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{
				"id": "one", "type": "function", "function": map[string]string{"name": "noop", "arguments": "{}"},
			}}}
		} else if len(req.Tools) != 0 {
			t.Errorf("the forced step-limit answer must not offer tools")
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": msg, "finish_reason": "stop"}}})
	}))
	defer srv.Close()
	cfg := &config.Config{AgentName: "T", LLMBaseURL: srv.URL, LLMModel: "m", LLMFastModel: "m", LLMContextLimit: 100000,
		WorkspaceDir: t.TempDir(), DataDir: t.TempDir(), Timezone: time.Local}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	st.SetSetting("agent.max_iterations", "1")
	st.SetSetting("agent.reflection", "false")
	reg, bus := core.NewRegistry(st), core.NewBus()
	reg.Add(&core.Tool{Name: "noop", Category: "system", Handler: func(context.Context, *core.RunContext, json.RawMessage) (string, error) {
		return "done", nil
	}})
	r := NewRunner(cfg, st, memory.New(st, nil, ""), llm.New(srv.URL, ""), reg, bus, core.NewApprovals(st, bus, reg), core.NewAccess(st, nil))
	res := r.Run(context.Background(), Request{Source: "slack", Text: "work", NoReflect: true})
	if !res.IterationLimit || res.Status != "done" || res.Output != "finished" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if got := st.Count(`SELECT COUNT(*) FROM run_steps WHERE run_id = ? AND kind = 'iteration_limit' AND status = 'limit'`, res.RunID); got != 1 {
		t.Fatalf("iteration-limit trace steps = %d, want 1", got)
	}
}

func TestOrdinaryAnswerDoesNotReportIterationLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{
			"message": map[string]any{"role": "assistant", "content": "ordinary answer"}, "finish_reason": "stop",
		}}})
	}))
	defer srv.Close()
	cfg := &config.Config{AgentName: "T", LLMBaseURL: srv.URL, LLMModel: "m", LLMFastModel: "m", LLMContextLimit: 100000,
		WorkspaceDir: t.TempDir(), DataDir: t.TempDir(), Timezone: time.Local}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	st.SetSetting("agent.reflection", "false")
	reg, bus := core.NewRegistry(st), core.NewBus()
	r := NewRunner(cfg, st, memory.New(st, nil, ""), llm.New(srv.URL, ""), reg, bus, core.NewApprovals(st, bus, reg), core.NewAccess(st, nil))
	res := r.Run(context.Background(), Request{Source: "web", Text: "do it", NoReflect: true})
	if res.IterationLimit {
		t.Fatalf("ordinary answer unexpectedly hit the limit: %+v", res)
	}
	if got := st.Count(`SELECT COUNT(*) FROM run_steps WHERE run_id = ? AND kind = 'iteration_limit'`, res.RunID); got != 0 {
		t.Fatalf("ordinary run has %d iteration-limit steps", got)
	}
}
