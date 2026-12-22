package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/slack-go/slack"

	"blavingad/internal/core"
)

func TestSlackUserToolsGuarded(t *testing.T) {
	d := vaultDeps(t)
	registerSlackUser(d)
	for _, n := range []string{"slack_search_as_paul", "slack_read_as_paul"} {
		if _, ok := d.Reg.Get(n); !ok {
			t.Fatalf("%s not registered", n)
		}
	}
	for _, src := range []string{"email", "self"} {
		if _, err := d.slackAsUser(context.Background(), &core.RunContext{Source: src, UserID: "U1"}); err == nil {
			t.Errorf("source %s must be refused", src)
		}
	}
	rc := &core.RunContext{Source: "slack", UserID: "U1", Allowed: map[string]bool{"slack_search_as_paul": true}}
	if _, err := d.slackAsUser(context.Background(), rc); err == nil {
		t.Error("profile without vault access must be refused")
	}
}

func TestSlackThreadParent(t *testing.T) {
	link := "https://hackclub.slack.com/archives/C1/p1797617282472199?thread_ts=1797617281.772249&cid=C1"
	if got := slackThreadParent(link); got != "1797617281.772249" {
		t.Fatalf("parent = %q", got)
	}
	if got := slackThreadParent("https://hackclub.slack.com/archives/C1/p1797617282472199"); got != "" {
		t.Fatalf("top-level permalink parent = %q", got)
	}
}

func TestSlackUserErrorExplainsDMScope(t *testing.T) {
	err := slackUserError(errors.New("missing_scope"), "D0CU67ZKGVB")
	if err == nil || !strings.Contains(err.Error(), "im:history/mpim:history") || !strings.Contains(err.Error(), "Do not retry other D… channels") {
		t.Fatalf("DM scope error is not actionable: %v", err)
	}
	if got := slackUserError(errors.New("missing_scope"), "C0BS4C064FR"); got == nil || !strings.Contains(got.Error(), "lacks the scope") {
		t.Fatalf("channel scope error = %v", got)
	}
	if got := slackUserError(errors.New("channel_not_found"), "D1"); got == nil || got.Error() != "channel_not_found" {
		t.Fatalf("unrelated error changed: %v", got)
	}
}

func TestReadSlackThreadAsUserRecoversReplyTS(t *testing.T) {
	var repliesCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/conversations.replies":
			repliesCalls.Add(1)
			if r.FormValue("ts") == "200.000002" {
				json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []map[string]any{
					{"ts": "200.000002", "text": "parent"},
					{"ts": "200.000003", "thread_ts": "200.000002", "text": "reply"},
				}})
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "thread_not_found"})
		case "/conversations.history":
			if r.FormValue("latest") != "200.000003" || r.FormValue("inclusive") != "1" {
				t.Errorf("history must target the supplied reply ts inclusively: %v", r.Form)
			}
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []map[string]any{{"ts": "200.000003", "thread_ts": "200.000002", "text": "reply"}}})
		default:
			t.Errorf("unexpected Slack method %s", r.URL.Path)
		}
	}))
	defer srv.Close()
	api := slack.New("xoxp-test", slack.OptionAPIURL(srv.URL+"/"))
	msgs, note, err := readSlackThreadAsUser(context.Background(), api, "C1", "200.000003", 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 || msgs[0].Text != "parent" || !strings.Contains(note, "resolved reply ts") {
		t.Fatalf("msgs=%v note=%q", msgs, note)
	}
	if repliesCalls.Load() != 2 {
		t.Fatalf("replies calls = %d, want initial failure + parent retry", repliesCalls.Load())
	}
}

func TestReadSlackThreadAsUserReturnsStandaloneMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/conversations.replies":
			json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "thread_not_found"})
		case "/conversations.history":
			json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []map[string]any{{"ts": "200.000003", "text": "standalone"}}})
		}
	}))
	defer srv.Close()
	api := slack.New("xoxp-test", slack.OptionAPIURL(srv.URL+"/"))
	msgs, note, err := readSlackThreadAsUser(context.Background(), api, "C1", "200.000003", 30)
	if err != nil || len(msgs) != 1 || msgs[0].Text != "standalone" || !strings.Contains(note, "single message") {
		t.Fatalf("msgs=%v note=%q err=%v", msgs, note, err)
	}
}
