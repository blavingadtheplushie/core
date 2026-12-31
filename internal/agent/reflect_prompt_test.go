package agent

import (
	"strings"
	"testing"
)

// Routine silent schedules and explicit memory_save calls were producing
// duplicate long-term memories (for example the daily HCB and Ma Dada watches).
func TestReflectPromptSkipsRoutineAndDuplicateMemories(t *testing.T) {
	for _, want := range []string{
		"Routine scheduled checks that ended [SILENT] are not durable events by themselves",
		"do not save \"nothing changed\"",
		"the task's state file already records the check",
		"Do not duplicate a fact the agent already explicitly saved with memory_save",
		"Keep only a genuinely new fact, decision, failure, or user-visible outcome",
	} {
		if !strings.Contains(reflectPrompt, want) {
			t.Errorf("reflection prompt missing %q", want)
		}
	}
}
