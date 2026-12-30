package agent

import (
	"strings"
	"testing"

	"blavingad/internal/store"
)

func TestWriteToolFailuresSeparatesRecoveredErrors(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	for _, runID := range []string{"run-recovered", "run-open", "run-other"} {
		if _, err := st.DB.Exec(`INSERT INTO runs(id, source, input, status, started_at) VALUES(?, 'test', ?, 'done', ?)`,
			runID, runID, "2026-12-29T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	steps := []struct {
		runID, name, status, output, at string
	}{
		{"run-recovered", "self_build", "error", "intermediate failure", "2026-12-29T01:00:00Z"},
		{"run-recovered", "self_build", "ok", "build ok", "2026-12-29T02:00:00Z"},
		{"run-open", "self_build", "error", "still broken", "2026-12-29T03:00:00Z"},
		{"run-open", "web_search", "ok", "different tool", "2026-12-29T03:01:00Z"},
		{"run-other", "self_build", "ok", "different run", "2026-12-29T04:00:00Z"},
		{"run-recovered", "web_search", "error", "timeout", "2026-12-29T01:30:00Z"},
		{"run-recovered", "web_search", "error", "timeout again", "2026-12-29T01:45:00Z"},
	}
	for _, step := range steps {
		if _, err := st.DB.Exec(`INSERT INTO run_steps(run_id, kind, name, output, status, created_at) VALUES(?, 'tool', ?, ?, ?, ?)`,
			step.runID, step.name, step.output, step.status, step.at); err != nil {
			t.Fatal(err)
		}
	}

	var b strings.Builder
	writeToolFailures(&b, st, "2026-12-29T00:00:00Z")
	got := b.String()
	parts := strings.Split(got, "### Recovered tool errors")
	if len(parts) != 2 {
		t.Fatalf("expected failing and recovered sections, got:\n%s", got)
	}
	failing, recovered := parts[0], parts[1]
	for _, want := range []string{"### Failing tools", "self_build ×1", "web_search ×2", "still broken"} {
		if !strings.Contains(failing, want) {
			t.Errorf("failing section missing %q:\n%s", want, failing)
		}
	}
	if strings.Contains(failing, "intermediate failure") || strings.Contains(failing, "build ok") {
		t.Errorf("failing section contains recovered/successful output:\n%s", failing)
	}
	if !strings.Contains(recovered, "self_build ×1") || !strings.Contains(recovered, "intermediate failure") {
		t.Errorf("recovered section missing the repaired build:\n%s", recovered)
	}
	if strings.Contains(recovered, "web_search") || strings.Contains(recovered, "still broken") {
		t.Errorf("recovered section contains unresolved errors:\n%s", recovered)
	}
}

func TestWriteToolFailuresIgnoresOldAndNonErrorSteps(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DB.Close() })
	if _, err := st.DB.Exec(`INSERT INTO runs(id, source, input, status, started_at) VALUES('run', 'test', 'test', 'done', '2026-12-29T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		status, at string
	}{
		{"ok", "2026-12-29T01:00:00Z"},
		{"denied", "2026-12-29T01:01:00Z"},
		{"error", "2026-12-28T01:00:00Z"},
	} {
		if _, err := st.DB.Exec(`INSERT INTO run_steps(run_id, kind, name, output, status, created_at) VALUES('run', 'tool', 'shell', 'output', ?, ?)`, step.status, step.at); err != nil {
			t.Fatal(err)
		}
	}
	var b strings.Builder
	writeToolFailures(&b, st, "2026-12-29T00:00:00Z")
	if got := b.String(); got != "" {
		t.Fatalf("expected no failure report, got:\n%s", got)
	}
}
