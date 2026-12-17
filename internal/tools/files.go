package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"blavingad/internal/core"
	"blavingad/internal/textutil"
)

var safeCommands = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "grep": true, "rg": true, "find": true, "pwd": true,
	"echo": true, "wc": true, "tree": true, "which": true, "date": true, "du": true, "df": true, "file": true,
	"stat": true, "jq": true, "sort": true, "uniq": true, "diff": true, "whoami": true, "uname": true,
	"uptime": true,
}

var safeSub = map[string]map[string]bool{
	"git":     {"status": true, "log": true, "diff": true, "show": true, "branch": true, "remote": true, "rev-parse": true, "ls-files": true, "blame": true},
	"go":      {"version": true, "env": true, "list": true, "doc": true, "vet": true},
	"node":    {"--version": true, "-v": true},
	"python3": {"--version": true},
	"bun":     {"--version": true},
	"npm":     {"--version": true, "ls": true, "view": true},
	"docker":  {"ps": true, "images": true, "logs": true, "inspect": true},
}

var shellMeta = regexp.MustCompile("[;&|><`$(){}]|\\bsudo\\b")

// fileLocks serialises read-modify-write cycles per path. Tool calls that need
// no approval run in parallel, and two fs_edit calls on the same file used to
// race: one read the file while the other was mid os.WriteFile (truncate then
// write), saw it empty and reported "similarity 0%", or silently overwrote the
// other's edit.
var fileLocks [64]sync.Mutex

// lockPath locks the stripe for p and returns the unlock function.
func lockPath(p string) func() {
	h := fnv.New32a()
	h.Write([]byte(p))
	mu := &fileLocks[h.Sum32()%uint32(len(fileLocks))]
	mu.Lock()
	return mu.Unlock
}

// readOnlyCommand recognises a conservative set of commands that cannot
// change anything, so they skip the approval prompt.
func readOnlyCommand(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || shellMeta.MatchString(cmd) || strings.Contains(cmd, "\n") {
		return false
	}
	f := strings.Fields(cmd)
	name := f[0]
	if sub, ok := safeSub[name]; ok {
		if len(f) < 2 {
			return false
		}
		return sub[f[1]]
	}
	if name == "find" && (strings.Contains(cmd, "-delete") || strings.Contains(cmd, "-exec")) {
		return false
	}
	return safeCommands[name]
}

func registerFiles(d *Deps) {
	d.Reg.Add(&core.Tool{
		Name: "shell", Category: "code", Emoji: "🐚", Risk: core.RiskSensitive,
		Description: "Runs a bash command in your container (workspace by default). Available tools: git, gh, go, node/npm/npx, bun, python3/pip, wrangler, docker, curl, jq, rg. Read-only commands (ls, cat, git status…) run without approval. To use a password/token, NEVER write it in the command: pass secrets={\"PGPASSWORD\":\"vault://Postgres prod/password\"} and use $PGPASSWORD (the output is masked automatically).",
		Params: core.Obj(map[string]any{
			"command":     core.Str("Bash command."),
			"cwd":         core.Str("Working directory (default: workspace)."),
			"timeout_sec": core.Int("Timeout in seconds (default 120, max 1800)."),
			"secrets":     map[string]any{"type": "object", "description": "Environment variables to fill from the vault: NAME → vault://Item/field.", "additionalProperties": map[string]any{"type": "string"}},
		}, "command"),
		NeedsApproval: func(args json.RawMessage) bool {
			a, _ := core.Parse[struct {
				Command string            `json:"command"`
				Secrets map[string]string `json:"secrets"`
			}](args)
			return len(a.Secrets) > 0 || !readOnlyCommand(a.Command)
		},
		Summarize: func(args json.RawMessage) string {
			a, _ := core.Parse[struct {
				Command string            `json:"command"`
				Secrets map[string]string `json:"secrets"`
			}](args)
			label := "$ " + textutil.Short(a.Command, 90)
			if len(a.Secrets) > 0 {
				var refs []string
				for k, v := range a.Secrets {
					refs = append(refs, k+"←"+v)
				}
				sort.Strings(refs)
				label += "  🔐 " + strings.Join(refs, ", ")
			}
			return label
		},
		Handler: func(ctx context.Context, rc *core.RunContext, args json.RawMessage) (string, error) {
			a, err := core.Parse[struct {
				Command    string            `json:"command"`
				Cwd        string            `json:"cwd"`
				TimeoutSec int               `json:"timeout_sec"`
				Secrets    map[string]string `json:"secrets"`
			}](args)
			if err != nil {
				return "", err
			}
			secretEnv, err := d.secretEnv(ctx, rc, a.Secrets)
			if err != nil {
				return "", err
			}
			dir := d.Cfg.WorkspaceDir
			if a.Cwd != "" {
				if dir, err = d.resolvePath(a.Cwd); err != nil {
					return "", err
				}
			}
			if a.TimeoutSec <= 0 {
				a.TimeoutSec = 120
			}
			if a.TimeoutSec > 1800 {
				a.TimeoutSec = 1800
			}
			return d.sh(ctx, dir, a.Command, time.Duration(a.TimeoutSec)*time.Second, secretEnv...).String(), nil
		},
	})

	d.Reg.Add(&core.Tool{
		Name: "fs_read", Category: "code", Emoji: "📖",
		Description: "Reads a text file (with line numbers). Relative paths = workspace. Your own source code is in " + d.Cfg.SourceDir + ".",
		Params: core.Obj(map[string]any{
			"path":   core.Str("File path."),
			"offset": core.Int("First line (1-based, default 1)."),
			"limit":  core.Int("Number of lines (default 400)."),
		}, "path"),
		Summarize: summarizeField("Reading ", "path", 70),
		Handler: func(ctx context.Context, rc *core.RunContext, args json.RawMessage) (string, error) {
			a, _ := core.Parse[struct {
				Path          string
				Offset, Limit int
			}](args)
			p, err := d.resolvePath(a.Path)
			if err != nil {
				return "", err
			}
			// fs_read: take the same per-path lock as the writers, so a reader
			// never sees a file truncated by a concurrent fs_edit / fs_write.
			unlock := lockPath(p)
			defer unlock()
			f, err := os.Open(p)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return "", missingFileError(p)
				}
				return "", err
			}
			defer f.Close()
			if a.Offset < 1 {
				a.Offset = 1
			}
			if a.Limit <= 0 {
				a.Limit = 400
			}
			var b strings.Builder
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 1<<20), 1<<20)
			line, shown, total := 0, 0, 0
			for sc.Scan() {
				line++
				total = line
				if line >= a.Offset && shown < a.Limit {
					fmt.Fprintf(&b, "%5d│ %s\n", line, sc.Text())
					shown++
				}
			}
			if shown == 0 {
				return fmt.Sprintf("(file has %d lines, nothing to show from line %d)", total, a.Offset), nil
			}
			if a.Offset+shown-1 < total {
				fmt.Fprintf(&b, "… (%d lines total, continue with offset=%d)\n", total, a.Offset+shown)
			}
			return Clip(b.String(), 40000), nil
		},
	})

	d.Reg.Add(&core.Tool{
		Name: "fs_write", Category: "code", Emoji: "📝",
		Description: "Creates or fully replaces a file (parent folders are created).",
		Params: core.Obj(map[string]any{
			"path":    core.Str("File path."),
			"content": core.Str("Full content."),
		}, "path", "content"),
		Summarize: summarizeField("Writing ", "path", 70),
		Handler: func(ctx context.Context, rc *core.RunContext, args json.RawMessage) (string, error) {
			a, perr := core.Parse[struct{ Path, Content string }](args)
			if perr != nil || strings.TrimSpace(a.Path) == "" {
				return "", fmt.Errorf("fs_write got no usable path (arguments were probably truncated: %d bytes received). Don't retry the same call: split the file into smaller parts (fs_write a first chunk, then append via shell heredoc) or write it with a shell heredoc", len(args))
			}
			p, err := d.resolvePath(a.Path)
			if err != nil {
				return "", err
			}
			os.MkdirAll(filepath.Dir(p), 0o755)
			unlock := lockPath(p)
			defer unlock()
			if err := os.WriteFile(p, []byte(a.Content), 0o644); err != nil {
				return "", err
			}
			d.hackatimeBeat(p, strings.Count(a.Content, "\n")+1)
			return fmt.Sprintf("Wrote %s (%d bytes).", p, len(a.Content)), nil
		},
	})

	d.Reg.Add(&core.Tool{
		Name: "fs_edit", Category: "code", Emoji: "✂️",
		Description: "Replaces an exact passage in a file. old_text must be unique unless replace_all=true. Prefer it over fs_write for small changes. If old_text is not found, the error shows the closest passage in the file to copy verbatim.",
		Params: core.Obj(map[string]any{
			"path":        core.Str("File path."),
			"old_text":    core.Str("Exact text to replace (including indentation)."),
			"new_text":    core.Str("New text."),
			"replace_all": core.Bool("Replace all occurrences."),
		}, "path", "old_text", "new_text"),
		Summarize: summarizeField("Editing ", "path", 70),
		Handler: func(ctx context.Context, rc *core.RunContext, args json.RawMessage) (string, error) {
			a, perr := core.Parse[struct {
				Path       string `json:"path"`
				OldText    string `json:"old_text"`
				NewText    string `json:"new_text"`
				ReplaceAll bool   `json:"replace_all"`
			}](args)
			// A missing path used to resolve to the workspace directory and
			// fail later with the cryptic "read /workspace: is a directory".
			if perr != nil || strings.TrimSpace(a.Path) == "" {
				return "", fmt.Errorf("fs_edit needs a non-empty file path (arguments were probably truncated: %d bytes received). Don't retry the same call: re-send path, old_text and new_text, or use a shell heredoc for a large edit", len(args))
			}
			p, err := d.resolvePath(a.Path)
			if err != nil {
				return "", err
			}
			unlock := lockPath(p)
			defer unlock()
			data, err := os.ReadFile(p)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return "", missingFileError(p)
				}
				return "", err
			}
			s := string(data)
			n := strings.Count(s, a.OldText)
			if a.OldText == "" {
				return "", errors.New("old_text is empty")
			}
			if n == 0 {
				if line, verbatim, ok := fuzzyReplace(s, a.OldText); ok {
					// Whitespace-only mismatch (indentation, gofmt alignment):
					// the passage is unambiguous, so apply the edit directly at
					// the file's verbatim text instead of bouncing the error
					// back (the model often rewrites the same wrong whitespace
					// instead of copying the hint, looping 4+ times).
					if a.ReplaceAll {
						return "", fmt.Errorf("old_text not found; near-match at line %d is whitespace-only. replace_all needs the exact text — copy it verbatim from:\n%s", line, verbatimAt(s, line, a.OldText))
					}
					if strings.Count(s, verbatim) > 1 {
						return "", fmt.Errorf("old_text not found; near-match at line %d is whitespace-only but its verbatim text appears %d times — add context to make it unique or copy it exactly from:\n%s", line, strings.Count(s, verbatim), verbatimAt(s, line, a.OldText))
					}
					s = strings.Replace(s, verbatim, a.NewText, 1)
					if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
						return "", err
					}
					d.hackatimeBeat(p, strings.Count(s, "\n")+1)
					return fmt.Sprintf("%s edited at line %d (old_text differed only in whitespace; applied at the file's verbatim text).", p, line), nil
				}
				if hint := closestPassage(s, a.OldText); hint != "" {
					return "", fmt.Errorf("old_text not found (no near-match even ignoring whitespace) — the passage is NOT in the file: do NOT retry the same call. fs_read the region and write old_text exactly as shown (watch gofmt alignment: struct fields are padded with spaces). %s", hint)
				}
				return "", errors.New("old_text not found (no near-match even ignoring whitespace) — the passage is NOT in the file: do NOT retry the same call. fs_read the region and write old_text exactly as shown (watch gofmt alignment: struct fields are padded with spaces)")
			}
			if n > 1 && !a.ReplaceAll {
				return "", fmt.Errorf("old_text appears %d times (lines %s) — add context to make it unique or set replace_all=true", n, occurrenceLines(s, a.OldText))
			}
			if a.ReplaceAll {
				s = strings.ReplaceAll(s, a.OldText, a.NewText)
			} else {
				s = strings.Replace(s, a.OldText, a.NewText, 1)
			}
			if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
				return "", err
			}
			d.hackatimeBeat(p, strings.Count(s, "\n")+1)
			return fmt.Sprintf("%s edited (%d replacement(s)).", p, map[bool]int{true: n, false: 1}[a.ReplaceAll]), nil
		},
	})

	d.Reg.Add(&core.Tool{
		Name: "fs_list", Category: "code", Emoji: "🗃️",
		Description: "Lists a folder's tree (skips .git, node_modules…).",
		Params: core.Obj(map[string]any{
			"path":  core.Str("Folder (default: workspace)."),
			"depth": core.Int("Max depth (default 3)."),
		}),
		Handler: func(ctx context.Context, rc *core.RunContext, args json.RawMessage) (string, error) {
			a, _ := core.Parse[struct {
				Path  string
				Depth int
			}](args)
			root, err := d.resolvePath(a.Path)
			if err != nil {
				return "", err
			}
			if a.Depth <= 0 {
				a.Depth = 3
			}
			var lines []string
			filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
				if err != nil || len(lines) > 600 {
					return nil
				}
				rel, _ := filepath.Rel(root, p)
				if rel == "." {
					return nil
				}
				if e.IsDir() && (e.Name() == ".git" || e.Name() == "node_modules" || e.Name() == ".wrangler" || e.Name() == "vendor" || e.Name() == "__pycache__") {
					return filepath.SkipDir
				}
				depth := strings.Count(rel, string(os.PathSeparator)) + 1
				if depth > a.Depth {
					if e.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				suffix := ""
				if e.IsDir() {
					suffix = "/"
				} else if info, err := e.Info(); err == nil {
					suffix = fmt.Sprintf("  (%d B)", info.Size())
				}
				lines = append(lines, strings.Repeat("  ", depth-1)+e.Name()+suffix)
				return nil
			})
			if len(lines) == 0 {
				return "(empty)", nil
			}
			return root + "\n" + strings.Join(lines, "\n"), nil
		},
	})

	d.Reg.Add(&core.Tool{
		Name: "fs_search", Category: "code", Emoji: "🔦",
		Description: "Searches a folder's files for a regex (ripgrep). Returns file:line:content.",
		Params: core.Obj(map[string]any{
			"pattern": core.Str("Regular expression."),
			"path":    core.Str("Folder (default: workspace)."),
			"glob":    core.Str("File filter (e.g. *.go)."),
		}, "pattern"),
		Summarize: summarizeField("Search: ", "pattern", 50),
		Handler: func(ctx context.Context, rc *core.RunContext, args json.RawMessage) (string, error) {
			a, _ := core.Parse[struct{ Pattern, Path, Glob string }](args)
			root, err := d.resolvePath(a.Path)
			if err != nil {
				return "", err
			}
			cmdArgs := []string{"-n", "--no-heading", "--max-columns", "300", "-m", "50"}
			if a.Glob != "" {
				cmdArgs = append(cmdArgs, "-g", a.Glob)
			}
			cmdArgs = append(cmdArgs, "-e", a.Pattern, root)
			out, err := exec.CommandContext(ctx, "rg", cmdArgs...).CombinedOutput()
			if err != nil && len(out) == 0 {
				if _, lookErr := exec.LookPath("rg"); lookErr != nil {
					return goGrep(root, a.Pattern)
				}
				return "No matches.", nil
			}
			return Clip(string(out), 0), nil
		},
	})
}

// missingFileError turns a bare ENOENT into an actionable hint: the path is
// often remembered from an old conversation and the file has moved or was
// deleted, so blind retries never help. Suggest up to 5 sibling files whose
// name shares a distinctive token with the requested one (e.g. "speech",
// "disinfo"), so the model can pick the real file instead of guessing.
func missingFileError(p string) error {
	msg := fmt.Sprintf("file does not exist: %s — do NOT retry the same path. If it came from a memory, it is stale: run fs_list on the folder (or shell `find <dir> -name '*%s*'`) to locate the real file, or recreate it", p, filepath.Base(p))
	dir := filepath.Dir(p)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return errors.New(msg)
	}
	tokens := nameTokens(strings.TrimSuffix(filepath.Base(p), filepath.Ext(p)))
	var near []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if len(near) < 5 && sharesToken(nameTokens(strings.TrimSuffix(name, filepath.Ext(name))), tokens) {
			near = append(near, filepath.Join(dir, name))
		}
	}
	if len(near) > 0 {
		msg += ". Similarly named files in " + dir + ": " + strings.Join(near, ", ")
	}
	return errors.New(msg)
}

// nameTokens splits a file name into lowercase alphanumeric words of 4+
// characters (short ones like "v2", "fr" or "a" match everything).
func nameTokens(name string) []string {
	var out []string
	for _, t := range strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return r < 'a' || r > 'z' && (r < '0' || r > '9')
	}) {
		if len(t) >= 4 {
			out = append(out, t)
		}
	}
	return out
}

func sharesToken(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func goGrep(root, pattern string) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", err
	}
	var hits []string
	filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil || len(hits) > 200 {
			return nil
		}
		if e.IsDir() && (e.Name() == ".git" || e.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if e.IsDir() {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil || len(data) > 2<<20 {
			return nil
		}
		for i, line := range strings.Split(string(data), "\n") {
			if re.MatchString(line) {
				hits = append(hits, fmt.Sprintf("%s:%d:%s", p, i+1, textutil.Short(line, 300)))
			}
		}
		return nil
	})
	sort.Strings(hits)
	if len(hits) == 0 {
		return "No matches.", nil
	}
	return strings.Join(hits, "\n"), nil
}

// occurrenceLines lists the 1-based line numbers of the first 10 occurrences
// of sub in s, for fs_edit's "appears N times" error.
func occurrenceLines(s, sub string) string {
	var out []string
	line, idx := 1, 0
	for {
		i := strings.Index(s[idx:], sub)
		if i < 0 {
			break
		}
		line += strings.Count(s[idx:idx+i], "\n")
		if len(out) < 10 {
			out = append(out, strconv.Itoa(line))
		}
		line += strings.Count(sub, "\n")
		idx += i + len(sub)
	}
	joined := strings.Join(out, ", ")
	if len(out) == 10 {
		joined += "…"
	}
	return joined
}

// fuzzyLocate looks for old in s ignoring per-line whitespace differences
// (the usual fs_edit failure: indentation copied from a misread display).
// It returns the 1-based line of the match, the verbatim file text around
// it, in fs_read's format, so the caller can copy the exact passage.
func fuzzyLocate(s, old string) (line int, verbatim string, ok bool) {
	line, _, ok = fuzzyReplace(s, old)
	return line, verbatimAt(s, line, old), ok
}

// fuzzyReplace finds old in s ignoring per-line whitespace differences and
// returns the 1-based start line plus the verbatim file passage that
// corresponds to old (whitespace exactly as in the file).
func fuzzyReplace(s, old string) (line int, verbatim string, ok bool) {
	// Collapse ALL whitespace runs (not just line edges): gofmt aligns struct
	// fields ("Automated bool   `json:\"-\"`") and the model often writes
	// old_text with single spaces (or the desired alignment), which must
	// still count as a near-match.
	trim := func(t string) string {
		lines := strings.Split(t, "\n")
		for i, l := range lines {
			lines[i] = strings.Join(strings.Fields(l), " ")
		}
		return strings.Join(lines, "\n")
	}
	target := trim(old)
	if target == "" {
		return 0, "", false
	}
	fileLines := strings.Split(s, "\n")
	normLines := make([]string, len(fileLines))
	for i, l := range fileLines {
		normLines[i] = strings.Join(strings.Fields(l), " ")
	}
	tLines := strings.Split(target, "\n")
	for i := 0; i+len(tLines) <= len(fileLines); i++ {
		match := true
		for j, tl := range tLines {
			if normLines[i+j] != tl {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		return i + 1, strings.Join(fileLines[i:i+len(tLines)], "\n"), true
	}
	return 0, "", false
}

// closestPassage finds the region of s most similar to old (same number of
// lines) and renders it in fs_read's format with its 1-based line number.
// It is used when old_text is NOT in the file at all (hallucinated anchor):
// the anchor is usually partially real (real function signature, invented
// body), so showing the closest region tells the model exactly where to
// fs_read instead of guessing.
func closestPassage(s, old string) string {
	fileLines := strings.Split(s, "\n")
	tLines := strings.Split(old, "\n")
	if len(tLines) == 0 || len(fileLines) < len(tLines) {
		return ""
	}
	norm := func(t string) string { return strings.Join(strings.Fields(t), " ") }
	tNorm := make([]string, len(tLines))
	for i, l := range tLines {
		tNorm[i] = norm(l)
	}
	best, bestScore := 0, -1.0
	for i := 0; i+len(tLines) <= len(fileLines); i++ {
		score := 0.0
		for j, tl := range tNorm {
			score += wordSimilarity(norm(fileLines[i+j]), tl)
		}
		if score > bestScore {
			best, bestScore = i, score
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "closest passage (line %d, similarity %.0f%%):\n", best+1, 100*bestScore/float64(len(tNorm)))
	for k := best; k < best+len(tLines); k++ {
		fmt.Fprintf(&b, "%5d│ %s\n", k+1, fileLines[k])
	}
	return b.String()
}

// wordSimilarity scores two normalized lines between 0 and 1: the fraction
// of the target's words that appear in the line (order-insensitive, cheap).
func wordSimilarity(line, target string) float64 {
	if target == "" {
		return 1
	}
	if line == target {
		return 1
	}
	words := strings.Fields(target)
	if len(words) == 0 {
		return 1
	}
	have := make(map[string]bool)
	for _, w := range strings.Fields(line) {
		have[w] = true
	}
	hit := 0
	for _, w := range words {
		if have[w] {
			hit++
		}
	}
	return float64(hit) / float64(len(words))
}

// verbatimAt renders the passage at the given 1-based line (plus one line of
// context on each side) in fs_read's format, for error messages.
func verbatimAt(s string, line int, old string) string {
	fileLines := strings.Split(s, "\n")
	n := strings.Count(old, "\n") + 1
	start, end := line-1, line-1+n
	if start > 0 {
		start--
	}
	if end < len(fileLines) {
		end++
	}
	var b strings.Builder
	for k := start; k < end; k++ {
		fmt.Fprintf(&b, "%5d│ %s\n", k+1, fileLines[k])
	}
	return b.String()
}
