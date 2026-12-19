package slackbot

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"blavingad/internal/config"
	"blavingad/internal/core"
	"blavingad/internal/store"
)

type slackCall struct {
	path string
	body map[string]any
}

func continuationBot(t *testing.T) (*Bot, *[]slackCall) {
	t.Helper()
	var mu sync.Mutex
	var calls []slackCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		body := map[string]any{}
		for k, values := range r.Form {
			if len(values) > 0 {
				body[k] = values[0]
			}
		}
		mu.Lock()
		calls = append(calls, slackCall{path: r.URL.Path, body: body})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "200.000", "message": map[string]any{"ts": "200.000"}})
	}))
	t.Cleanup(srv.Close)
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &Bot{cfg: &config.Config{AgentName: "T"}, st: st, API: slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/")), continuations: map[string]*continuation{}}
	return b, &calls
}

func TestContinuationPrompts(t *testing.T) {
	for _, text := range []string{"continue", " continue! ", "!continue", "!opus continue", "!fast continue", "<@U123> continue", "continuer", "vas-y", "go on", "resume"} {
		if !isContinuationPrompt(text) {
			t.Errorf("%q should start a cooldown", text)
		}
	}
	for _, text := range []string{"", "continue please check the tests", "can you continue?", "!opus", "continue; deploy", "discontinue"} {
		if isContinuationPrompt(text) {
			t.Errorf("%q must stay an ordinary prompt", text)
		}
	}
}

func TestContinuationRequiresActualLimitAndSameUser(t *testing.T) {
	b, _ := continuationBot(t)
	prof := core.Profile{Name: "admin", Reply: true}
	ev := &slackevents.MessageEvent{Channel: "C1", TimeStamp: fmt.Sprintf("%d.000", time.Now().Unix()), User: "U1", Text: "continue"}
	ev.ThreadTimeStamp = ev.TimeStamp
	if b.offerContinuation(context.Background(), ev, &prof) {
		t.Fatal("no continuation without an iteration-limited run")
	}
	b.markIterationLimit(ev, "run_old")
	b.mu.Lock()
	armed := b.continuations[continuationKey("C1", ev.ThreadTimeStamp)]
	b.mu.Unlock()
	if armed == nil {
		t.Fatal("iteration-limited run was not armed")
	}
	other := *ev
	other.User = "U2"
	if b.offerContinuation(context.Background(), &other, &prof) {
		t.Fatal("another user cannot resume the run")
	}
	if !b.offerContinuation(context.Background(), ev, &prof) {
		t.Fatal("the original user's continue should start the cooldown")
	}
	key := continuationKey("C1", ev.ThreadTimeStamp)
	b.mu.Lock()
	c := b.continuations[key]
	b.mu.Unlock()
	if c == nil || c.state != "waiting" {
		t.Fatalf("bad pending continuation: %+v", c)
	}
	if !b.finishContinuation(key, c, "cancelled") {
		t.Fatal("cancel should win")
	}
	if b.finishContinuation(key, c, "continuing") {
		t.Fatal("a second decision must not resume after cancellation")
	}
}

func TestContinuationButtonAuthorizationAndSingleDecision(t *testing.T) {
	b, calls := continuationBot(t)
	c := &continuation{id: "cont_1", channel: "C1", thread: "100.000", state: "waiting", ev: slackevents.MessageEvent{User: "U1"}}
	key := continuationKey(c.channel, c.thread)
	b.continuations[key] = c
	act := &slack.BlockAction{ActionID: "continuation_cancel", Value: c.id}
	cb := slack.InteractionCallback{Channel: slack.Channel{GroupConversation: slack.GroupConversation{Conversation: slack.Conversation{ID: "C1"}}}, User: slack.User{ID: "U2"}}
	b.decideContinuation(context.Background(), cb, act)
	if c.state != "waiting" || b.continuations[key] != c {
		t.Fatal("another user cancelled the continuation")
	}
	cb.User.ID = "U1"
	b.decideContinuation(context.Background(), cb, act)
	if c.state != "cancelled" || b.continuations[key] != nil {
		t.Fatalf("cancel was not applied: %+v", c)
	}
	if b.finishContinuation(key, c, "continuing") {
		t.Fatal("late continue must not override cancel")
	}
	if len(*calls) == 0 {
		t.Fatal("the real button callback did not reach Slack")
	}
}

func TestContinuationTopLevelDMFindsOriginalThread(t *testing.T) {
	b, _ := continuationBot(t)
	prof := core.Profile{Name: "admin", Reply: true}
	original := &slackevents.MessageEvent{Channel: "D1", ChannelType: "im", TimeStamp: fmt.Sprintf("%d.000", time.Now().Unix()), User: "U1", Text: "work"}
	b.markIterationLimit(original, "run_original")
	followUp := &slackevents.MessageEvent{Channel: "D1", ChannelType: "im", TimeStamp: fmt.Sprintf("%d.001", time.Now().Unix()), User: "U1", Text: "!continue"}
	if !b.offerContinuation(context.Background(), followUp, &prof) {
		t.Fatal("top-level DM continue did not find the limited run")
	}
	c := b.continuations[continuationKey("D1", original.TimeStamp)]
	if c == nil || c.ev.ThreadTimeStamp != original.TimeStamp {
		t.Fatalf("continuation lost its original thread: %+v", c)
	}
	if !b.finishContinuation(continuationKey("D1", original.TimeStamp), c, "cancelled") {
		t.Fatal("could not clean up pending continuation")
	}
}

func TestContinuationTimerResumesExactlyOnce(t *testing.T) {
	b, calls := continuationBot(t)
	resumed := make(chan *continuation, 2)
	b.resumeContinuationFn = func(_ context.Context, c *continuation) { resumed <- c }
	c := &continuation{id: "cont_timer", channel: "C1", thread: "100.000", state: "waiting", runID: "run_old", ev: slackevents.MessageEvent{User: "U1"}}
	key := continuationKey(c.channel, c.thread)
	b.continuations[key] = c
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.waitContinuation(ctx, key, c)
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		state := c.state
		_, pending := b.continuations[key]
		b.mu.Unlock()
		if state == "continuing" && !pending {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if c.state != "continuing" {
		t.Fatalf("timer did not continue: state=%q", c.state)
	}
	if b.finishContinuation(key, c, "cancelled") {
		t.Fatal("late cancellation overrode the timer")
	}
	select {
	case got := <-resumed:
		if got != c {
			t.Fatalf("wrong continuation resumed: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timer did not invoke the resume pipeline")
	}
	select {
	case <-resumed:
		t.Fatal("timer resumed more than once")
	default:
	}
	for _, call := range *calls {
		if call.path == "/chat.update" {
			t.Fatalf("ephemeral cooldown must not use chat.update: %+v", call)
		}
	}
}

func TestContinuationCardUsesNativeRelativeDate(t *testing.T) {
	c := &continuation{id: "cont_1"}
	deadline := time.Unix(1_800_000_000, 0)
	blocks := continuationBlocks(c, deadline)
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d", len(blocks))
	}
	actions, ok := blocks[1].(*slack.ActionBlock)
	if !ok || len(actions.Elements.ElementSet) != 2 {
		t.Fatalf("buttons missing: %+v", blocks[1])
	}
	js, _ := json.Marshal(blocks)
	for _, want := range []string{`\u003c!date^1800000000^{ago}|in 10 seconds\u003e`, "continuation_cancel", "continuation_continue", "Cancel", "Continue now"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("card misses %q: %s", want, js)
		}
	}
}

func TestContinuationCardIsEphemeralAndThreaded(t *testing.T) {
	b, calls := continuationBot(t)
	c := &continuation{id: "cont_ephemeral", channel: "C1", thread: "100.000", ev: slackevents.MessageEvent{User: "U1"}}
	if err := b.postContinuationCard(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 1 || (*calls)[0].path != "/chat.postEphemeral" {
		t.Fatalf("card was not posted ephemerally: %+v", *calls)
	}
	call := (*calls)[0]
	if call.body["user"] != "U1" || call.body["thread_ts"] != "100.000" {
		t.Fatalf("wrong ephemeral recipient or thread: %+v", call.body)
	}
	if !strings.Contains(fmt.Sprint(call.body["blocks"]), "{ago}") {
		t.Fatalf("native relative date missing: %+v", call.body)
	}
}

func TestContinuationButtonDeletesEphemeralCard(t *testing.T) {
	b, _ := continuationBot(t)
	c := &continuation{id: "cont_delete", channel: "C1", thread: "100.000", state: "waiting", ev: slackevents.MessageEvent{User: "U1"}}
	key := continuationKey(c.channel, c.thread)
	b.continuations[key] = c
	var deleted string
	b.deleteContinuationFn = func(_ context.Context, url string) error {
		deleted = url
		return nil
	}
	cb := slack.InteractionCallback{
		Channel:     slack.Channel{GroupConversation: slack.GroupConversation{Conversation: slack.Conversation{ID: "C1"}}},
		User:        slack.User{ID: "U1"},
		ResponseURL: "https://hooks.slack.com/actions/test",
	}
	b.decideContinuation(context.Background(), cb, &slack.BlockAction{ActionID: "continuation_cancel", Value: c.id})
	if deleted != cb.ResponseURL {
		t.Fatalf("ephemeral card was not deleted through response_url: %q", deleted)
	}
	if c.state != "cancelled" {
		t.Fatalf("cancel was not applied: %+v", c)
	}
}
