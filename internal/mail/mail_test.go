package mail

import (
	"strings"
	"testing"
)

func TestIsAutomated(t *testing.T) {
	cases := []struct {
		as, prec, list, xar, from string
		want                      bool
	}{
		{"", "", "", "", "Bee <bee@skogsduva.club>", false},
		{"no", "", "", "", "bee@skogsduva.club", false},
		{"auto-replied", "", "", "", "bee@skogsduva.club", true},
		{"", "bulk", "", "", "news@x.com", true},
		{"", "", "<list.x.com>", "", "a@x.com", true},
		{"", "", "", "", "MAILER-DAEMON@x.com", true},
		{"", "", "", "", "noreply@github.com", true},
	}
	for _, c := range cases {
		if got := isAutomated(c.as, c.prec, c.list, c.xar, c.from); got != c.want {
			t.Errorf("isAutomated(%q,%q,%q,%q,%q) = %v, want %v", c.as, c.prec, c.list, c.xar, c.from, got, c.want)
		}
	}
}

func TestFingerprint(t *testing.T) {
	// The agensi campaign: same content, rotating senders and message-ids.
	a := Fingerprint("core as an agent skill, web search and AI models included",
		"Hi there,\n\nSaw core on GitHub: a Go Slack agent that answers mentions.")
	b := Fingerprint("core as an agent skill, web search and AI models included",
		"Hi there,\n\nSaw   core on GitHub:  a Go Slack agent that answers mentions.")
	if a != b {
		t.Errorf("fingerprint should ignore whitespace differences: %q vs %q", a, b)
	}
	c := Fingerprint("Core As An Agent Skill, Web Search And AI Models Included",
		"Hi there,\n\nSaw core on GitHub: a Go Slack agent that answers mentions.")
	if a != c {
		t.Errorf("fingerprint should be case-insensitive: %q vs %q", a, c)
	}
	d := Fingerprint("core as an agent skill", "Completely different body.")
	if a == d {
		t.Error("different content must have different fingerprints")
	}
	// Long bodies are capped, so two mails sharing a 4 KB prefix match.
	long := strings.Repeat("lorem ipsum ", 2000)
	if len(Fingerprint("s", long)) > 4096 {
		t.Error("fingerprint must be capped at 4 KB")
	}
	if Fingerprint("s", long) != Fingerprint("s", long+" extra tail beyond the cap") {
		t.Error("fingerprints beyond the 4 KB cap should be equal")
	}
}
