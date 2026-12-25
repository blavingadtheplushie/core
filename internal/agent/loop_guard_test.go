package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"blavingad/internal/config"
	"blavingad/internal/core"
	"blavingad/internal/llm"
	"blavingad/internal/memory"
	"blavingad/internal/store"
)

func TestRepeatedToolCallCanonicalizesJSON(t *testing.T) {
	var guard repeatedToolCall
	calls := []llm.ToolCall{
		{Function: llm.FunctionCall{Name: "mcp", Arguments: `{"action":"call","arguments":{"x":1,"y":2}}`}},
		{Function: llm.FunctionCall{Name: "mcp", Arguments: `{ "arguments": { "y": 2, "x": 1 }, "action": "call" }`}},
		{Function: llm.FunctionCall{Name: "mcp", Arguments: `{"arguments":{"x":1,"y":2},"action":"call"}`}},
	}
	for i, call := range calls {
		if got := guard.observe(call); got != (i == 2) {
			t.Fatalf("call %d: observe() = %v, want %v", i+1, got, i == 2)
		}
	}
	if guard.observe(llm.ToolCall{Function: llm.FunctionCall{Name: "mcp", Arguments: calls[0].Function.Arguments}}) {
		t.Fatal("guard should reset after blocking the third call")
	}
}

func TestRepeatedToolCallCanonicalizesNestedJSONStrings(t *testing.T) {
	var guard repeatedToolCall
	calls := []llm.ToolCall{
		{Function: llm.FunctionCall{Name: "mcp", Arguments: `{"action":"call","server":"figma","tool":"use_figma","arguments":{"fileKey":"abc","code":"return 1;"}}`}},
		{Function: llm.FunctionCall{Name: "mcp", Arguments: `{"action":"call","server":"figma","tool":"use_figma","arguments":"{\"fileKey\": \"abc\", \"code\": \"return 1;\"}"}`}},
		{Function: llm.FunctionCall{Name: "mcp", Arguments: `{"tool":"use_figma","arguments":"{ \"code\":\"return 1;\", \"fileKey\":\"abc\" }","server":"figma","action":"call"}`}},
	}
	for i, call := range calls {
		if got := guard.observe(call); got != (i == 2) {
			t.Fatalf("call %d: observe() = %v, want %v", i+1, got, i == 2)
		}
	}
}

func TestNoToolActionClaimGetsOneNudge(t *testing.T) {
	var modelCalls, executions atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		call := modelCalls.Add(1)
		msg := map[string]any{"role": "assistant", "content": "Done, the PDF is attached."}
		switch call {
		case 1:
			msg = map[string]any{"role": "assistant", "content": "Done, the PDF is attached."}
		case 2:
			last := body.Messages[len(body.Messages)-1]
			if last.Role != "user" || !strings.Contains(last.Content, "do it NOW with the available tools") {
				t.Errorf("action nudge missing: %+v", last)
			}
			if !strings.Contains(last.Content, "not a user message") || !strings.Contains(last.Content, "answer the original request normally") {
				t.Errorf("nudge does not forbid answering the guard itself: %+v", last)
			}
			msg = map[string]any{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{
				"id": "upload", "type": "function", "function": map[string]string{"name": "slack_upload", "arguments": `{"path":"/workspace/speech.pdf"}`},
			}}}
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": msg, "finish_reason": "stop"}}})
	}))
	defer srv.Close()
	cfg := &config.Config{AgentName: "TEST", LLMBaseURL: srv.URL, LLMModel: "fake", LLMFastModel: "fake", LLMContextLimit: 100000,
		WorkspaceDir: t.TempDir(), DataDir: t.TempDir(), Timezone: time.UTC, TZName: "UTC", Language: "English"}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	reg := core.NewRegistry(st)
	reg.Add(&core.Tool{Name: "slack_upload", Category: "slack", Handler: func(context.Context, *core.RunContext, json.RawMessage) (string, error) {
		executions.Add(1)
		return "File uploaded: speech.pdf", nil
	}})
	bus := core.NewBus()
	r := NewRunner(cfg, st, memory.New(st, nil, ""), llm.New(srv.URL, ""), reg, bus, core.NewApprovals(st, bus, reg), core.NewAccess(st, nil))
	res := r.Run(context.Background(), Request{Source: "slack", Text: "edit and upload the PDF !opus", NoReflect: true})
	if res.Status != "done" {
		t.Fatalf("status %s: %s", res.Status, res.Output)
	}
	if got := executions.Load(); got != 1 {
		t.Fatalf("upload executed %d times, want 1", got)
	}
	if got := modelCalls.Load(); got != 3 {
		t.Fatalf("model called %d times, want 3 (empty action, tool, final answer)", got)
	}
	if got := st.Count(`SELECT COUNT(*) FROM run_steps WHERE run_id = ? AND kind = 'action_guard' AND status = 'nudged'`, res.RunID); got != 1 {
		t.Fatalf("action_guard steps = %d, want 1", got)
	}
}

func TestConversationalNoToolReplyIsNotRetried(t *testing.T) {
	var modelCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		modelCalls.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "hiii :blahaj-heart:"}, "finish_reason": "stop"}}})
	}))
	defer srv.Close()
	cfg := &config.Config{AgentName: "TEST", LLMBaseURL: srv.URL, LLMModel: "fake", LLMFastModel: "fake", LLMContextLimit: 100000,
		WorkspaceDir: t.TempDir(), DataDir: t.TempDir(), Timezone: time.UTC, TZName: "UTC", Language: "English"}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	reg := core.NewRegistry(st)
	reg.Add(&core.Tool{Name: "web_search", Category: "web", Handler: func(context.Context, *core.RunContext, json.RawMessage) (string, error) {
		return "unused", nil
	}})
	bus := core.NewBus()
	r := NewRunner(cfg, st, memory.New(st, nil, ""), llm.New(srv.URL, ""), reg, bus, core.NewApprovals(st, bus, reg), core.NewAccess(st, nil))
	res := r.Run(context.Background(), Request{Source: "slack", Text: "hello", NoReflect: true})
	if res.Output != "hiii :blahaj-heart:" {
		t.Fatalf("output = %q", res.Output)
	}
	if got := modelCalls.Load(); got != 1 {
		t.Fatalf("model called %d times, want one immediate conversational answer", got)
	}
	if got := st.Count(`SELECT COUNT(*) FROM run_steps WHERE run_id = ? AND kind = 'action_guard'`, res.RunID); got != 0 {
		t.Fatalf("action_guard steps = %d, want 0", got)
	}
}

func TestNeedsActionNudge(t *testing.T) {
	tests := []struct {
		name, request, reply string
		want                 bool
	}{
		{"false upload claim", "edit and upload the PDF !opus", "Done, the PDF is attached.", true},
		{"false French send claim", "réponds au mail d'Arthur", "c’est envoyé, retourné horizontalement comme dans un miroir.", true},
		{"privacy refusal", "fait une fanpage sur lui sans photo", "non, même sans photo : je ne crée pas de page publique sur une personne privée sans son consentement explicite.", false},
		{"thanks", "merci", "avec plaisir alice ! joyeux noël, passe une douce journée :sparkling_heart:", false},
		{"opinion", "c'est useless à combien sur 10 HP wolf security?", "je corrige mon *0/10* : c’était faux :skulk: sure start fait partie de l’écosystème wolf security.", false},
		{"question after action wording", "peux-tu m'envoyer la doc ?", "oui, la doc est ici : https://example.com", false},
		{"ordinary answer without completion claim", "cherche la documentation HP", "la documentation se trouve sur le site HP.", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := needsActionNudge(tt.request, tt.reply); got != tt.want {
				t.Fatalf("needsActionNudge(%q, %q) = %v, want %v", tt.request, tt.reply, got, tt.want)
			}
		})
	}
}

func TestLoopGuardBlocksThirdIdenticalCall(t *testing.T) {
	var modelCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Messages []llm.Message `json:"messages"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		call := modelCalls.Add(1)
		msg := map[string]any{"role": "assistant", "content": "The loop was interrupted."}
		if call <= 3 {
			msg = map[string]any{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{
				"id": fmt.Sprintf("call-%d", call), "type": "function",
				"function": map[string]string{"name": "web_search", "arguments": `{"query":"same query"}`},
			}}}
		}
		if call == 4 {
			last := body.Messages[len(body.Messages)-1]
			if last.Role != "tool" || !strings.Contains(last.Content, "third call was NOT executed") {
				t.Errorf("loop warning missing from model history: %+v", last)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": msg, "finish_reason": "stop"}}})
	}))
	defer srv.Close()

	cfg := &config.Config{AgentName: "TEST", LLMBaseURL: srv.URL, LLMModel: "fake", LLMFastModel: "fake", LLMContextLimit: 100000,
		WorkspaceDir: t.TempDir(), DataDir: t.TempDir(), Timezone: time.UTC, TZName: "UTC", Language: "English"}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	reg := core.NewRegistry(st)
	var executions atomic.Int32
	reg.Add(&core.Tool{Name: "web_search", Category: "web", Handler: func(context.Context, *core.RunContext, json.RawMessage) (string, error) {
		executions.Add(1)
		return "same result", nil
	}})
	bus := core.NewBus()
	access := core.NewAccess(st, nil)
	r := NewRunner(cfg, st, memory.New(st, nil, ""), llm.New(srv.URL, ""), reg, bus, core.NewApprovals(st, bus, reg), access)
	res := r.Run(context.Background(), Request{Source: "test", Text: "trigger the loop", NoReflect: true})
	if res.Status != "done" {
		t.Fatalf("status %s: %s", res.Status, res.Output)
	}
	if got := executions.Load(); got != 2 {
		t.Fatalf("tool executed %d times, want exactly 2", got)
	}
	if got := modelCalls.Load(); got != 4 {
		t.Fatalf("model called %d times, want 4", got)
	}
	if got := st.Count(`SELECT COUNT(*) FROM run_steps WHERE run_id = ? AND kind = 'loop_guard' AND status = 'blocked'`, res.RunID); got != 1 {
		t.Fatalf("loop_guard steps = %d, want 1", got)
	}
}
