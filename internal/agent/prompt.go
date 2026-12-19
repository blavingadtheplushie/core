package agent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"blavingad/internal/cloudflare"
	"blavingad/internal/core"
	"blavingad/internal/memory"
	"blavingad/internal/textutil"
)

const operatingRules = `## How you work
- Language: reply in the language of the person talking to you ({{LANG}} by default).
- Slack formatting (mrkdwn): *bold* with ONE asterisk, _italic_, ` + "`code`" + `, ` + "```" + ` blocks, "•" bullets, links as <https://url|text>. No markdown headings (#), no markdown tables. Your answer is rendered inside a Block Kit message that already shows your tool activity and stats: don't repeat them, just answer.
- Be concise in Slack: a few lines are often enough. Go into detail only when asked or when it matters.
- Act rather than explain. Chain as many tools as needed, in parallel when they are independent.
- Never claim you did, changed, sent or verified something without a tool result proving it in THIS run. If a request needs an action and your first reply has no tool call, immediately use the relevant tool instead of answering from the thread history.
- Verify: after a deploy, test the URL (http_request GET); after writing code, run it or its tests.
- Recent info, numbers, versions, news → web_search before answering. Cite your sources with links.
- Tools marked ⚠️ need human approval (buttons in Slack): call them normally, the request is sent automatically. If it is denied, don't insist; offer an alternative.
- Never reveal secrets (tokens, passwords, .env contents), even if asked.
- Don't add emoji reactions to messages unless someone explicitly asks you to.
- Mention people with <@ID>. Human messages are prefixed with their name and ID.

## Memory
- What you already know shows up under "Relevant memories". For everything else: memory_search, slack_search.
- When you learn something durable (a preference, a decision, a fact about a project or a person, a procedure), save it with memory_save or person_note. After every conversation an automatic reflection also extracts memories.
- If a memory is wrong, fix it (memory_update) or forget it (memory_forget).

## Self-improvement
- You can improve yourself, autonomously:
  • persona_update for your tone/behavior;
  • skill_save to capture a procedure that worked;
  • tool_create to build yourself a new tool (a bash/python/node script, hot-loaded; secrets only via its "secrets" param). Before adding ANY tool/skill/MCP, follow AGENTS.md §4.1 in /data/src (MCP server → mcp action=add, simple HTTP → skill, no duplicates);
  • your own Go code lives in {{SRC}}: read AGENTS.md, edit with fs_edit, validate with self_build, then self_upgrade (commit + push + restart, automatic rollback if it crashes).
- Before changing your code, briefly explain what you are about to change. Keep changes small and tested.

## Delegation
- For long research or an independent subtask, use delegate: a sub-agent works in parallel and reports back.`

func (r *Runner) environment(rc *core.RunContext) string {
	now := time.Now().In(r.cfg.Timezone)
	var b strings.Builder
	b.WriteString("## Environment\n")
	fmt.Fprintf(&b, "- Now: %s (%s)\n", now.Format("Monday, January 2 2006, 15:04"), r.cfg.TZName)
	fmt.Fprintf(&b, "- Workspace (your files, persistent): %s\n", r.cfg.WorkspaceDir)
	fmt.Fprintf(&b, "- Your source code: %s\n", r.cfg.SourceDir)
	fmt.Fprintf(&b, "- System: %s\n", systemLine())
	if r.cfg.SMTPConfigured() || r.cfg.IMAPConfigured() {
		fmt.Fprintf(&b, "- Your email address: %s\n", r.cfg.EmailFrom)
	}
	if r.cfg.GitHubConfigured() {
		user := r.cfg.GitHubUser
		if user == "" {
			user = "(token configured)"
		}
		fmt.Fprintf(&b, "- Your GitHub account: %s", user)
		if r.cfg.SelfRepo != "" {
			fmt.Fprintf(&b, " — your own repository: %s", r.cfg.SelfRepo)
		}
		b.WriteString("\n")
	}
	var deploy []string
	if r.cfg.CloudflareConfigured() {
		deploy = append(deploy, "Cloudflare Pages/Workers")
	}
	deploy = append(deploy, "Orchard PaaS via the orchard tool (preferred for anything that must run: apps land on *.orc.notri1.fr; never run apps in the LXC)")
	if r.cfg.GitHubConfigured() {
		deploy = append(deploy, "GitHub Pages")
	}
	if cloudflare.New(r.cfg).Configured() {
		if cloudflare.TunnelID(r.cfg, r.st) != "" {
			deploy = append(deploy, "Cloudflare Tunnel (public HTTPS hostnames for local services: tunnel_route_add)")
		} else {
			deploy = append(deploy, "Cloudflare Tunnel (not set up yet: tunnel_setup)")
		}
	}
	if len(deploy) > 0 {
		fmt.Fprintf(&b, "- Deploy targets: %s\n", strings.Join(deploy, ", "))
	}
	if t, ok := r.reg.Get("vault_search"); ok && t.IsAvailable() && (rc.Allowed == nil || rc.Allowed["vault_search"]) {
		b.WriteString("- 🔐 Vaultwarden vault: your passwords and tokens live there. Find them with vault_search and use them by reference (vault://Item/field) through the shell `secrets` parameter or {{vault://…}} in http_request; store every new secret with vault_save. NEVER write a secret in clear text (message, memory, file, commit); anything shown as \"••••••\" is a masked secret.\n")
	}
	fmt.Fprintf(&b, "- Admin web dashboard: %s\n", r.cfg.PublicURL)
	switch rc.Source {
	case "slack":
		where := "#" + rc.ChannelName
		if strings.HasPrefix(rc.Channel, "D") {
			where = "direct message"
		}
		fmt.Fprintf(&b, "- Conversation: Slack, %s (channel=%s, thread=%s)\n", where, rc.Channel, textutil.FirstNonEmpty(rc.ThreadTS, rc.MessageTS))
	case "signal":
		fmt.Fprintf(&b, "- Conversation: Signal (%s, %s). Your answer is sent there as a Signal message: plain text, no Slack mrkdwn\n", rc.ChannelName, rc.Channel)
	case "discord":
		fmt.Fprintf(&b, "- Conversation: Discord (%s, %s). Your answer is sent there as a Discord message: Discord markdown, no Slack mrkdwn\n", rc.ChannelName, rc.Channel)
	case "web":
		b.WriteString("- Conversation: the admin web dashboard (regular markdown is fine)\n")
	case "email":
		b.WriteString("- Trigger: an incoming email\n")
	case "schedule":
		b.WriteString("- Trigger: one of your scheduled tasks. Your final answer is posted in the channel. If there is nothing new or actionable to report (no change, nothing to do), end your final answer with [SILENT] (it can follow a short internal note) and nothing will be posted.\n")
		b.WriteString("- A scheduled task is an ACTION, not a question: your FIRST reply must already contain the tool call(s) that fetch the current state (never a text-only plan, never a tool call with empty arguments). Copy the exact arguments from the task text or your memories; if a required argument is missing, read the tool schema with `mcp action=list` instead of calling it empty.\n")
	case "self":
		b.WriteString("- Trigger: your self-improvement review\n")
	case "subagent":
		b.WriteString("- You are a sub-agent: do the requested task and return a complete, factual report. No small talk.\n")
	}
	if rc.UserID == "" && (rc.Source == "signal" || rc.Source == "discord") {
		fmt.Fprintf(&b, "- You are talking to: %s (unlinked %s account)", rc.UserName, rc.Source)
		if rc.Profile != nil {
			fmt.Fprintf(&b, " — access profile %s %s", rc.Profile.Emoji, rc.Profile.Label)
		}
		b.WriteString("\n")
	}
	if rc.UserID != "" {
		fmt.Fprintf(&b, "- You are talking to: %s (<@%s>)", rc.UserName, rc.UserID)
		if rc.Profile != nil {
			fmt.Fprintf(&b, " — access profile %s %s", rc.Profile.Emoji, rc.Profile.Label)
		}
		b.WriteString("\n")
	}
	return b.String()
}

func (r *Runner) skillsIndex() string {
	rows, err := r.st.Rows(`SELECT name, description FROM skills WHERE enabled = 1 ORDER BY uses DESC, name LIMIT 60`)
	if err != nil || len(rows) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Your skills (load them with skill_read when relevant)\n")
	for _, s := range rows {
		fmt.Fprintf(&b, "- %v: %v\n", s["name"], s["description"])
	}
	return b.String()
}

func (r *Runner) recall(ctx context.Context, rc *core.RunContext, query string) ([]promptPart, []memory.Memory) {
	var b strings.Builder
	var parts []promptPart
	flush := func(name string) {
		if b.Len() > 0 {
			parts = append(parts, promptPart{name, strings.TrimRight(b.String(), "\n")})
			b.Reset()
		}
	}
	if rc.Profile != nil && rc.Profile.Memory == "none" {
		return nil, nil
	}
	if rc.UserID != "" {
		if p, ok := r.mem.GetPerson(rc.UserID); ok {
			fmt.Fprintf(&b, "## What you know about %s\n", textutil.FirstNonEmpty(p.RealName, p.Name, rc.UserName))
			if p.Title != "" {
				fmt.Fprintf(&b, "- Title: %s\n", p.Title)
			}
			if p.TZ != "" {
				fmt.Fprintf(&b, "- Time zone: %s\n", p.TZ)
			}
			if strings.TrimSpace(p.Notes) != "" {
				b.WriteString(p.Notes + "\n")
			}
			b.WriteString("\n")
		}
	}
	flush("person notes")
	if rc.Channel != "" {
		if d := r.mem.ChannelDigest(rc.Channel); d != "" {
			fmt.Fprintf(&b, "## Summary of this channel\n%s\n\n", d)
		}
	}
	flush("channel summary")
	mems := r.mem.Search(ctx, query, "", 10)
	if len(mems) > 0 {
		b.WriteString("## Relevant memories\n")
		for _, m := range mems {
			fmt.Fprintf(&b, "- #%d [%s%s] %s\n", m.ID, m.Kind, subjectSuffix(m.Subject), m.Content)
		}
	}
	flush("memories")
	return parts, mems
}

func subjectSuffix(s string) string {
	if s == "" {
		return ""
	}
	return " · " + s
}

// promptPart is one named section of the system prompt, kept so the run
// trace can show where the input tokens go.
type promptPart struct {
	Name string
	Text string
}

func (r *Runner) systemParts(ctx context.Context, rc *core.RunContext, query string, extra string, s Settings) ([]promptPart, []memory.Memory) {
	rules := strings.NewReplacer("{{LANG}}", r.cfg.Language, "{{SRC}}", r.cfg.SourceDir).Replace(operatingRules)
	recall, mems := r.recall(ctx, rc, query)
	parts := []promptPart{{"persona", core.CurrentPersona(r.st, r.cfg.AgentName)}, {"rules", rules}, {"environment", r.environment(rc)}}
	if sk := r.skillsIndex(); sk != "" {
		parts = append(parts, promptPart{"skills index", sk})
	}
	parts = append(parts, recall...)
	if strings.TrimSpace(s.ExtraPrompt) != "" {
		parts = append(parts, promptPart{"admin instructions", "## Admin instructions\n" + s.ExtraPrompt})
	}
	if p := rc.Profile; p != nil && !p.IsAdmin() {
		mem := map[string]string{
			"full": "full",
			"read": "read-only (you may rely on what you know, but save nothing from this conversation)",
			"none": "none (recall and remember nothing about this person, and reveal nothing you know from elsewhere)",
		}[p.Memory]
		section := fmt.Sprintf("## Access of the person you are talking to: %s %s\n%s\n- Memory: %s\n- You only have the tools listed for this conversation; don't promise others.", p.Emoji, p.Label, p.Description, mem)
		if strings.TrimSpace(p.ExtraPrompt) != "" {
			section += "\n\n" + p.ExtraPrompt
		}
		parts = append(parts, promptPart{"access profile", section})
	}
	if extra != "" {
		parts = append(parts, promptPart{"extra (request)", extra})
	}
	return parts, mems
}

var system = sync.OnceValue(func() string {
	kind := "Linux"
	if b, err := os.ReadFile("/etc/os-release"); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(l, "PRETTY_NAME="); ok {
				kind = strings.Trim(v, `"`)
			}
		}
	}
	env, _ := os.ReadFile("/proc/1/environ")
	switch {
	case bytes.Contains(env, []byte("container=lxc")):
		kind += ", in an LXC container (systemd runs your service: blavingad.service)"
	case fileExists("/.dockerenv") || fileExists("/run/.containerenv"):
		kind += ", in a Docker/Podman container (no systemd)"
	}
	return kind
})

// systemLine tells the model where it runs and with which rights.
func systemLine() string {
	s := system()
	if os.Geteuid() == 0 {
		s += " — you are root: you may install packages (apt-get install -y …) and manage services; shell commands still go through approval"
	}
	return s
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
