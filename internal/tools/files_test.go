package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"blavingad/internal/config"
	"blavingad/internal/core"
)

func filesTestDeps(t *testing.T) (*Deps, *core.Registry) {
	t.Helper()
	tmp := filepath.Join("/srv/blv-test", strings.ReplaceAll(t.Name(), "/", "-"))
	d := &Deps{Cfg: &config.Config{WorkspaceDir: filepath.Join(tmp, "ws"), SourceDir: filepath.Join(tmp, "src"), DataDir: filepath.Join(tmp, "data")}}
	reg := core.NewRegistry(nil)
	d.Reg = reg
	registerFiles(d)
	return d, reg
}

func callFilesTool(t *testing.T, reg *core.Registry, name string, args map[string]any) (string, error) {
	t.Helper()
	tool, ok := reg.Get(name)
	if !ok {
		t.Fatalf("tool %s not registered", name)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return tool.Handler(context.Background(), &core.RunContext{}, raw)
}

func TestFSReadMissingFileIsActionable(t *testing.T) {
	d, reg := filesTestDeps(t)
	os.MkdirAll(d.Cfg.WorkspaceDir, 0o755)
	// the remembered file is gone, but a sibling with a shared name token exists
	os.WriteFile(filepath.Join(d.Cfg.WorkspaceDir, "spiderverse_speech.md"), []byte("hello\n"), 0o644)
	os.WriteFile(filepath.Join(d.Cfg.WorkspaceDir, "unrelated.txt"), []byte("x\n"), 0o644)
	p := filepath.Join(d.Cfg.WorkspaceDir, "disinfo_speech_short.md")
	_, err := callFilesTool(t, reg, "fs_read", map[string]any{"path": p})
	if err == nil {
		t.Fatalf("expected an error for a missing file")
	}
	msg := err.Error()
	if !strings.Contains(msg, "file does not exist") || !strings.Contains(msg, "do NOT retry") {
		t.Fatalf("error must say the file is gone and forbid blind retries: %v", msg)
	}
	if !strings.Contains(msg, "spiderverse_speech.md") {
		t.Fatalf("error should suggest the similarly named sibling: %v", msg)
	}
	if strings.Contains(msg, "unrelated.txt") {
		t.Fatalf("unrelated files must not be suggested: %v", msg)
	}
	// fs_edit on a missing file gets the same hint
	_, err = callFilesTool(t, reg, "fs_edit", map[string]any{"path": p, "old_text": "a", "new_text": "b"})
	if err == nil || !strings.Contains(err.Error(), "file does not exist") {
		t.Fatalf("fs_edit on a missing file should get the same hint: %v", err)
	}
}

func TestFSEditMissingPathIsActionable(t *testing.T) {
	_, reg := filesTestDeps(t)
	_, err := callFilesTool(t, reg, "fs_edit", map[string]any{"old_text": "alpha", "new_text": "beta"})
	if err == nil || !strings.Contains(err.Error(), "non-empty file path") {
		t.Fatalf("missing path must be explained before resolvePath, got: %v", err)
	}
	if strings.Contains(err.Error(), "is a directory") {
		t.Fatalf("missing path must not fall back to the workspace directory: %v", err)
	}
}

func TestFSEditExact(t *testing.T) {
	d, reg := filesTestDeps(t)
	os.MkdirAll(d.Cfg.WorkspaceDir, 0o755)
	p := filepath.Join(d.Cfg.WorkspaceDir, "ok.txt")
	os.WriteFile(p, []byte("alpha\nbeta\ngamma\n"), 0o644)
	if _, err := callFilesTool(t, reg, "fs_edit", map[string]any{"path": p, "old_text": "beta", "new_text": "BETA"}); err != nil {
		t.Fatalf("exact edit failed: %v", err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "alpha\nBETA\ngamma\n" {
		t.Fatalf("content = %q", got)
	}
}

func TestFSEditNearMatchAutoApplied(t *testing.T) {
	d, reg := filesTestDeps(t)
	os.MkdirAll(d.Cfg.WorkspaceDir, 0o755)
	p := filepath.Join(d.Cfg.WorkspaceDir, "indent.txt")
	os.WriteFile(p, []byte("alpha\n\t\tbeta\n\tgamma\n"), 0o644)
	// wrong indentation: file has tabs, old_text has spaces — the edit is
	// unambiguous, so it must be applied at the file's verbatim text
	out, err := callFilesTool(t, reg, "fs_edit", map[string]any{"path": p, "old_text": "beta\n  gamma", "new_text": "BETA\n\tGAMMA"})
	if err != nil {
		t.Fatalf("whitespace-only mismatch should be auto-applied, got: %v", err)
	}
	if !strings.Contains(out, "line 2") {
		t.Fatalf("result should mention the applied line: %q", out)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "alpha\nBETA\n\tGAMMA\n" {
		t.Fatalf("content = %q", got)
	}
}

func TestFSEditNearMatchGofmtAlignment(t *testing.T) {
	d, reg := filesTestDeps(t)
	os.MkdirAll(d.Cfg.WorkspaceDir, 0o755)
	p := filepath.Join(d.Cfg.WorkspaceDir, "gofmt.go")
	// gofmt-aligned struct fields: internal runs of spaces differ from old_text
	os.WriteFile(p, []byte("type Email struct {\n\tID        int64  `json:\"id\"`\n\tAutomated bool   `json:\"-\"`\n\tCreatedAt string `json:\"created_at\"`\n}\n"), 0o644)
	// old_text written with single spaces where the file has alignment padding:
	// auto-applied at the verbatim aligned text
	out, err := callFilesTool(t, reg, "fs_edit", map[string]any{"path": p, "old_text": "Automated bool `json:\"-\"`\nCreatedAt string `json:\"created_at\"`", "new_text": "Automated bool   `json:\"-\"`\nCreatedAt string `json:\"created_at\"`\nSubject   string `json:\"subject\"`"})
	if err != nil {
		t.Fatalf("alignment-only mismatch should be auto-applied, got: %v", err)
	}
	if !strings.Contains(out, "line 3") {
		t.Fatalf("result should mention the applied line: %q", out)
	}
	got, _ := os.ReadFile(p)
	if !strings.Contains(string(got), "Subject   string `json:\"subject\"`") {
		t.Fatalf("edit not applied: %q", got)
	}
	if !strings.Contains(string(got), "Automated bool   `json:\"-\"`") {
		t.Fatalf("file alignment must be preserved: %q", got)
	}
}

func TestFSEditNearMatchAmbiguousStillErrors(t *testing.T) {
	d, reg := filesTestDeps(t)
	os.MkdirAll(d.Cfg.WorkspaceDir, 0o755)
	p := filepath.Join(d.Cfg.WorkspaceDir, "ambig.txt")
	// the verbatim passage appears twice: auto-apply would be a guess
	os.WriteFile(p, []byte("x\n\tfoo\ny\n  foo\nz\n"), 0o644)
	_, err := callFilesTool(t, reg, "fs_edit", map[string]any{"path": p, "old_text": "foo", "new_text": "bar"})
	if err == nil || !strings.Contains(err.Error(), "appears 2 times") {
		t.Fatalf("ambiguous whitespace-only match must still error, got: %v", err)
	}
}

func TestFSEditNoMatch(t *testing.T) {
	d, reg := filesTestDeps(t)
	os.MkdirAll(d.Cfg.WorkspaceDir, 0o755)
	p := filepath.Join(d.Cfg.WorkspaceDir, "nope.txt")
	os.WriteFile(p, []byte("alpha\nbeta\n"), 0o644)
	_, err := callFilesTool(t, reg, "fs_edit", map[string]any{"path": p, "old_text": "delta", "new_text": "x"})
	if err == nil || !strings.Contains(err.Error(), "old_text not found") {
		t.Fatalf("expected not-found error, got %v", err)
	}
}

func TestFSEditNoMatchShowsClosestPassage(t *testing.T) {
	d, reg := filesTestDeps(t)
	os.MkdirAll(d.Cfg.WorkspaceDir, 0o755)
	p := filepath.Join(d.Cfg.WorkspaceDir, "halluc.txt")
	// hallucinated anchor: real signature, invented body — the closest
	// passage must point at the real function so the model knows where
	// to fs_read
	os.WriteFile(p, []byte("package main\n\nfunc CanManageAccess() bool {\n\treturn isAdmin\n}\n\nfunc Other() {\n\treturn\n}\n"), 0o644)
	_, err := callFilesTool(t, reg, "fs_edit", map[string]any{"path": p, "old_text": "func CanManageAccess() bool {\n\treturn rc.Profile.IsAdmin()\n}", "new_text": "func CanManageAccess() bool {\n\treturn false\n}"})
	if err == nil {
		t.Fatalf("expected not-found error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "closest passage (line 3") {
		t.Fatalf("error should show the closest passage with its line: %v", msg)
	}
	if !strings.Contains(msg, "return isAdmin") {
		t.Fatalf("closest passage should contain the real body: %v", msg)
	}
}

func TestFSEditMultipleLinesListed(t *testing.T) {
	d, reg := filesTestDeps(t)
	os.MkdirAll(d.Cfg.WorkspaceDir, 0o755)
	p := filepath.Join(d.Cfg.WorkspaceDir, "multi.txt")
	os.WriteFile(p, []byte("x\nfoo\ny\nfoo\nz\n"), 0o644)
	_, err := callFilesTool(t, reg, "fs_edit", map[string]any{"path": p, "old_text": "foo", "new_text": "bar"})
	if err == nil || !strings.Contains(err.Error(), "lines 2, 4") {
		t.Fatalf("error should list lines 2, 4: %v", err)
	}
}

// Parallel tool calls on one file must not race: each fs_edit does
// read → modify → write, so without the per-path lock one call reads the
// file while another is mid-write (truncated, or missing the other's edit).
func TestFSEditParallelSameFile(t *testing.T) {
	d, reg := filesTestDeps(t)
	os.MkdirAll(d.Cfg.WorkspaceDir, 0o755)
	p := filepath.Join(d.Cfg.WorkspaceDir, "race.txt")
	var b strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "line%03d\n", i)
	}
	os.WriteFile(p, []byte(b.String()), 0o644)

	const n = 40
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = callFilesTool(t, reg, "fs_edit", map[string]any{
				"path":     p,
				"old_text": fmt.Sprintf("line%03d", i),
				"new_text": fmt.Sprintf("EDIT%03d", i),
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("edit %d failed: %v", i, err)
		}
	}
	got, _ := os.ReadFile(p)
	for i := 0; i < n; i++ {
		if !strings.Contains(string(got), fmt.Sprintf("EDIT%03d\n", i)) {
			t.Fatalf("edit %d was lost (parallel edits overwrote each other)", i)
		}
	}
	for i := 0; i < n; i++ {
		if strings.Contains(string(got), fmt.Sprintf("line%03d\n", i)) {
			t.Fatalf("edit %d was lost (parallel edits overwrote each other)", i)
		}
	}
}
