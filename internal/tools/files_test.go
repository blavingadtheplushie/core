package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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

func TestFSEditNearMatchHint(t *testing.T) {
	d, reg := filesTestDeps(t)
	os.MkdirAll(d.Cfg.WorkspaceDir, 0o755)
	p := filepath.Join(d.Cfg.WorkspaceDir, "indent.txt")
	os.WriteFile(p, []byte("alpha\n\t\tbeta\n\tgamma\n"), 0o644)
	// wrong indentation: file has tabs, old_text has spaces
	_, err := callFilesTool(t, reg, "fs_edit", map[string]any{"path": p, "old_text": "beta\n  gamma", "new_text": "x"})
	if err == nil {
		t.Fatal("expected an error for wrong indentation")
	}
	msg := err.Error()
	if !strings.Contains(msg, "near-match") || !strings.Contains(msg, "line 2") {
		t.Fatalf("error should point at the near-match line: %v", err)
	}
	if !strings.Contains(msg, "\t\tbeta") {
		t.Fatalf("error should contain the verbatim file text: %q", msg)
	}
}

func TestFSEditNearMatchGofmtAlignment(t *testing.T) {
	d, reg := filesTestDeps(t)
	os.MkdirAll(d.Cfg.WorkspaceDir, 0o755)
	p := filepath.Join(d.Cfg.WorkspaceDir, "gofmt.go")
	// gofmt-aligned struct fields: internal runs of spaces differ from old_text
	os.WriteFile(p, []byte("type Email struct {\n\tID        int64  `json:\"id\"`\n\tAutomated bool   `json:\"-\"`\n\tCreatedAt string `json:\"created_at\"`\n}\n"), 0o644)
	// old_text written with single spaces where the file has alignment padding
	_, err := callFilesTool(t, reg, "fs_edit", map[string]any{"path": p, "old_text": "Automated bool `json:\"-\"`\nCreatedAt string `json:\"created_at\"`", "new_text": "x"})
	if err == nil {
		t.Fatal("expected a near-match error for alignment mismatch")
	}
	msg := err.Error()
	if !strings.Contains(msg, "near-match") || !strings.Contains(msg, "line 3") {
		t.Fatalf("error should point at the aligned near-match: %v", msg)
	}
	if !strings.Contains(msg, "Automated bool   `json:\"-\"`") {
		t.Fatalf("error should contain the verbatim aligned text: %q", msg)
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
