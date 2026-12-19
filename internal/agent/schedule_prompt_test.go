package agent

import (
	"strings"
	"testing"
	"time"

	"blavingad/internal/config"
	"blavingad/internal/core"
	"blavingad/internal/llm"
	"blavingad/internal/memory"
	"blavingad/internal/store"
)

// A scheduled task must be told to act on its first reply: on 2026-12-18 the
// Chronopost cron called lastscanned/track_package twice with EMPTY arguments
// (bad_request, then the loop guard) before finally passing tracking_number.
func TestSchedulePromptDemandsImmediateToolCall(t *testing.T) {
	cfg := &config.Config{AgentName: "T", LLMModel: "m", LLMFastModel: "m", LLMContextLimit: 100000,
		WorkspaceDir: t.TempDir(), DataDir: t.TempDir(), Timezone: time.UTC, TZName: "UTC", Language: "English"}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	reg, bus := core.NewRegistry(st), core.NewBus()
	r := NewRunner(cfg, st, memory.New(st, nil, ""), llm.New("http://127.0.0.1:0", ""), reg, bus, core.NewApprovals(st, bus, reg), core.NewAccess(st, nil))
	rc := &core.RunContext{Source: "schedule", Profile: nil}
	env := r.environment(rc)
	for _, want := range []string{"FIRST reply must already contain the tool call", "never a tool call with empty arguments", "mcp action=list"} {
		if !strings.Contains(env, want) {
			t.Errorf("schedule environment missing %q:\n%s", want, env)
		}
	}
	// Other sources must not carry the scheduled-task rule.
	rc.Source = "slack"
	if strings.Contains(r.environment(rc), "FIRST reply must already contain the tool call") {
		t.Error("the scheduled-task rule leaked into a slack run")
	}
}
