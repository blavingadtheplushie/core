package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/slack-go/slack"

	"blavingad/internal/core"
	"blavingad/internal/textutil"
)

// Paul's Slack user token (xoxp) lives in the vault. Tools using it act AS
// that person, so they only run for the token's owner (checked with
// auth.test), never for anyone else, never from email or autonomous runs.
const slackUserRef = "vault://SLACK_USER_TOKEN_PAUL/password"

var (
	slackUserMu    sync.Mutex
	slackUserOwner = map[string]string{} // token -> owner user ID
)

// slackAsUser returns a Slack client authenticated as the token owner, after
// checking that the person behind the run IS that owner.
func (d *Deps) slackAsUser(ctx context.Context, rc *core.RunContext) (*slack.Client, error) {
	if rc.Source == "email" || rc.Source == "self" {
		return nil, errors.New("not available in autonomous runs")
	}
	if err := d.vaultAllowed(rc); err != nil {
		return nil, err
	}
	tok, err := d.resolveRef(ctx, slackUserRef)
	if err != nil || strings.TrimSpace(tok) == "" {
		if rerr := d.Vault.Refresh(ctx); rerr == nil {
			tok, err = d.resolveRef(ctx, slackUserRef)
		}
	}
	tok = strings.TrimSpace(tok)
	if err != nil || tok == "" {
		return nil, fmt.Errorf("no Slack user token: put it in the Password field of the vault item SLACK_USER_TOKEN_PAUL (%v)", err)
	}
	api := slack.New(tok)
	slackUserMu.Lock()
	owner := slackUserOwner[tok]
	slackUserMu.Unlock()
	if owner == "" {
		at, err := api.AuthTestContext(ctx)
		if err != nil {
			return nil, fmt.Errorf("user token check failed: %v", err)
		}
		owner = at.UserID
		slackUserMu.Lock()
		slackUserOwner[tok] = owner
		slackUserMu.Unlock()
	}
	if rc.Source != "web" && rc.UserID != owner {
		return nil, errors.New("this tool acts as the token's owner: only that person can use it")
	}
	return api, nil
}

// slackThreadParent returns the parent ts advertised by a Slack permalink.
// Search hits for replies carry it in thread_ts; using the hit's own ts with
// conversations.replies returns thread_not_found.
func slackThreadParent(permalink string) string {
	u, err := url.Parse(permalink)
	if err != nil {
		return ""
	}
	return u.Query().Get("thread_ts")
}

// slackUserError turns Slack's terse scope failures into a next step. In
// particular, channels:history/groups:history do not authorize DMs: reading a
// D… conversation needs im:history (and mpim:history for group DMs).
func slackUserError(err error, channel string) error {
	if err == nil || !strings.Contains(err.Error(), "missing_scope") {
		return err
	}
	if strings.HasPrefix(strings.ToUpper(channel), "D") {
		return fmt.Errorf("%s (Paul's Slack user token cannot read DM histories: it has channels:history/groups:history but lacks im:history/mpim:history. Do not retry other D… channels; use a C…/G… channel, the bot's own Slack tools for a DM with Blavingad, or ask Paul for content he has not shared)", err)
	}
	return fmt.Errorf("%s (Paul's Slack user token lacks the scope required for this conversation; do not retry the same call. Check the token's granted scopes or use another authorized source)", err)
}

// readSlackThreadAsUser reads a thread, recovering automatically when the
// caller supplied a reply ts instead of its parent. Slack returns
// thread_not_found for a standalone message too, so the single-message history
// fallback is intentional: it is more useful than a dead-end error and says
// explicitly that no thread was found.
func readSlackThreadAsUser(ctx context.Context, api *slack.Client, channel, threadTS string, limit int) ([]slack.Message, string, error) {
	msgs, _, _, err := api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{ChannelID: channel, Timestamp: threadTS, Limit: limit})
	if err == nil || !strings.Contains(err.Error(), "thread_not_found") {
		return msgs, "", slackUserError(err, channel)
	}
	// A bounded history lookup finds the parent of a reply even when the caller
	// only has its ts (search results do not always expose thread_ts).
	res, herr := api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{ChannelID: channel, Latest: threadTS, Inclusive: true, Limit: 1})
	if herr != nil {
		return nil, "", fmt.Errorf("%s (thread_ts must be the PARENT message ts in that exact channel: if the ts came from a search hit that is a reply, use its thread_ts / the 'thread_ts=' param of its permalink, or omit thread_ts to read the channel history)", err.Error())
	}
	if len(res.Messages) == 0 {
		return nil, "", fmt.Errorf("%s (message %s was not found in channel %s; check the channel and use the parent ts)", err.Error(), threadTS, channel)
	}
	m := res.Messages[0]
	if m.ThreadTimestamp != "" && m.ThreadTimestamp != m.Timestamp {
		msgs, _, _, rerr := api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{ChannelID: channel, Timestamp: m.ThreadTimestamp, Limit: limit})
		if rerr == nil {
			return msgs, fmt.Sprintf("(resolved reply ts %s to parent thread %s)\n", threadTS, m.ThreadTimestamp), nil
		}
	}
	// Not a threaded message: return the message itself rather than failing.
	return []slack.Message{m}, fmt.Sprintf("(no thread found at ts %s; showing that single message)\n", threadTS), nil
}

func registerSlackUser(d *Deps) {
	ok := func() bool { return d.vaultReady() }

	d.Reg.Add(&core.Tool{
		Name: "slack_search_as_paul", Category: "slack", Emoji: "🔎", Available: ok,
		Description: "Searches Slack messages AS PAUL (his user token): every public/private channel he is in, workspace-wide (search.messages). Only works when Paul himself asks. Supports Slack search modifiers in the query (in:#channel, from:@user, before:/after:/on:YYYY-MM-DD, has:link…). DMs are not covered. Results stay in the conversation where Paul asked.",
		Params: core.Obj(map[string]any{
			"query": core.Str("Slack search query (modifiers allowed)."),
			"sort":  core.Enum("Sort order (default score).", "score", "timestamp"),
			"count": core.Int("Results per page (default 20, max 100)."),
			"page":  core.Int("Page (default 1)."),
		}, "query"),
		Summarize: summarizeField("Searching as Paul: ", "query", 60),
		Handler: func(ctx context.Context, rc *core.RunContext, args json.RawMessage) (string, error) {
			a, _ := core.Parse[struct {
				Query, Sort string
				Count, Page int
			}](args)
			if strings.TrimSpace(a.Query) == "" {
				return "", errors.New("empty query")
			}
			api, err := d.slackAsUser(ctx, rc)
			if err != nil {
				return "", err
			}
			p := slack.NewSearchParameters()
			if a.Sort == "timestamp" {
				p.Sort = "timestamp"
			}
			p.SortDirection = "desc"
			p.Count = 20
			if a.Count > 0 && a.Count <= 100 {
				p.Count = a.Count
			}
			if a.Page > 0 {
				p.Page = a.Page
			}
			res, err := api.SearchMessagesContext(ctx, a.Query, p)
			if err != nil {
				return "", err
			}
			d.St.Audit(rc.Actor(), "slack.search_as_user", a.Query, map[string]any{"results": res.Total})
			if len(res.Matches) == 0 {
				return "No results.", nil
			}
			var b strings.Builder
			fmt.Fprintf(&b, "%d results (page %d/%d):\n", res.Total, res.Paging.Page, res.Paging.Pages)
			for _, m := range res.Matches {
				who := m.Username
				if m.User != "" {
					if n := d.userName(ctx, m.User); n != "" {
						who = n
					}
				}
				ch := m.Channel.Name
				if ch == "" {
					ch = m.Channel.ID
				}
				fmt.Fprintf(&b, "[%s] #%s %s: %s  (channel=%s, ts=%s, link=%s)\n",
					tsTime(m.Timestamp), ch, who, textutil.Trunc(m.Text, 600), m.Channel.ID, m.Timestamp, m.Permalink)
			}
			return Clip(b.String(), 0), nil
		},
	})

	d.Reg.Add(&core.Tool{
		Name: "slack_read_as_paul", Category: "slack", Emoji: "🧵", Available: ok,
		Description: "Reads a Slack thread (thread_ts) or the latest messages of a channel AS PAUL, including channels Blavingad is not in. Use after slack_search_as_paul. Only works when Paul himself asks. Paul's token cannot read DM histories (D… channels need im:history/mpim:history, which it lacks): use C…/G… channels. For a search hit that is a reply, thread_ts is the parent ts in its permalink (a reply ts is also resolved automatically).",
		Params: core.Obj(map[string]any{
			"channel":   core.Str("Channel ID (C…/G…)."),
			"thread_ts": core.Str("Parent message timestamp to read a whole thread (optional)."),
			"limit":     core.Int("Number of messages (default 30, max 200)."),
		}, "channel"),
		Summarize: summarizeField("Reading as Paul ", "channel", 40),
		Handler: func(ctx context.Context, rc *core.RunContext, args json.RawMessage) (string, error) {
			a, _ := core.Parse[struct {
				Channel  string `json:"channel"`
				ThreadTS string `json:"thread_ts"`
				Limit    int    `json:"limit"`
			}](args)
			if a.Channel == "" {
				return "", errors.New("channel is required")
			}
			if a.Limit <= 0 || a.Limit > 200 {
				a.Limit = 30
			}
			api, err := d.slackAsUser(ctx, rc)
			if err != nil {
				return "", err
			}
			var msgs []slack.Message
			note := ""
			if a.ThreadTS != "" {
				msgs, note, err = readSlackThreadAsUser(ctx, api, a.Channel, a.ThreadTS, a.Limit)
			} else {
				var res *slack.GetConversationHistoryResponse
				res, err = api.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{ChannelID: a.Channel, Limit: a.Limit})
				if res != nil {
					msgs = res.Messages
					for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
						msgs[i], msgs[j] = msgs[j], msgs[i]
					}
				}
			}
			if err != nil {
				if strings.Contains(err.Error(), "thread_not_found") {
					return "", fmt.Errorf("%s (thread_ts must be the PARENT message ts in that exact channel: if the ts came from a search hit that is a reply, use its thread_ts / the 'thread_ts=' param of its permalink, or omit thread_ts to read the channel history)", err.Error())
				}
				return "", slackUserError(err, a.Channel)
			}
			d.St.Audit(rc.Actor(), "slack.read_as_user", a.Channel, map[string]any{"thread": a.ThreadTS, "messages": len(msgs)})
			if len(msgs) == 0 {
				return "No messages.", nil
			}
			return Clip(note+d.formatMessages(ctx, msgs), 0), nil
		},
	})
}
