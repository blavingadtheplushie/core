package slackbot

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"blavingad/internal/core"
	"blavingad/internal/store"
)

const (
	continuationDelay  = 10 * time.Second
	continuationExpiry = 30 * time.Minute
)

// continuation is a pending, explicitly requested resume. The event is a
// value copy: the Slack event may be reused by the socket-mode dispatcher.
// A continuation is never persisted or replayed after a restart.
type continuation struct {
	id      string
	ev      slackevents.MessageEvent
	prof    core.Profile
	runID   string
	baseRun string // previous limited run; empty for the first limited run
	channel string
	thread  string
	cardTS  string
	state   string // armed | waiting | continuing | cancelled
	timer   *time.Timer
	ticker  *time.Ticker
}

var reContinuation = regexp.MustCompile(`(?i)^(?:<@[UW][A-Z0-9]+>\s*)?(?:(?:!opus|!fast)\s+)?!?(?:continue|continues|continuer|continuez|go on|resume|carry on|vas[- ]y|vas y)[\s.!]*$`)

func isContinuationPrompt(text string) bool {
	return reContinuation.MatchString(strings.TrimSpace(text))
}

func continuationKey(channel, thread string) string { return channel + ":" + thread }

// markIterationLimit makes the next explicit "continue" in this exact thread
// eligible for the cooldown. Ordinary runs never arm a continuation.
func (b *Bot) markIterationLimit(ev *slackevents.MessageEvent, runID string) {
	thread := ev.ThreadTimeStamp
	if thread == "" {
		thread = ev.TimeStamp // every top-level Slack request has its own thread
	}
	key := continuationKey(ev.Channel, thread)
	b.mu.Lock()
	defer b.mu.Unlock()
	if old := b.continuations[key]; old != nil && old.state == "waiting" {
		old.state = "cancelled"
	}
	baseRun := ""
	if old := b.continuations[key]; old != nil && old.runID != runID {
		baseRun = old.runID
	}
	b.continuations[key] = &continuation{ev: *ev, runID: runID, baseRun: baseRun, channel: ev.Channel, thread: thread, state: "armed"}
}

// offerContinuation handles only a bare continue prompt after an actual step
// limit. It returns false for every other message, leaving normal routing and
// model overrides untouched.
func (b *Bot) offerContinuation(ctx context.Context, ev *slackevents.MessageEvent, prof *core.Profile) bool {
	if !isContinuationPrompt(ev.Text) {
		return false
	}
	thread := ev.ThreadTimeStamp
	if thread == "" {
		thread = ev.TimeStamp
	}
	key := continuationKey(ev.Channel, thread)
	b.mu.Lock()
	c := b.continuations[key]
	// A top-level DM "continue" refers to the latest limited run in this DM,
	// even though its answer lives in the original request's thread.
	if c == nil && ev.ChannelType == "im" && ev.ThreadTimeStamp == "" {
		for _, candidate := range b.continuations {
			if candidate.channel == ev.Channel && candidate.state == "armed" && candidate.ev.User == ev.User && (c == nil || tsToTime(candidate.ev.TimeStamp).After(tsToTime(c.ev.TimeStamp))) {
				c = candidate
			}
		}
		if c != nil {
			key = continuationKey(c.channel, c.thread)
			thread = c.thread
		}
	}
	if c == nil || c.state != "armed" || c.runID == "" || c.ev.User != ev.User || time.Since(tsToTime(c.ev.TimeStamp)) > continuationExpiry {
		b.mu.Unlock()
		return false
	}
	c.id = store.NewID("cont")
	c.ev = *ev
	c.ev.ThreadTimeStamp = thread
	c.prof = *prof
	c.state = "waiting"
	b.mu.Unlock()

	cardTS, err := b.postContinuationCard(ctx, c, int(continuationDelay/time.Second))
	if err != nil {
		b.mu.Lock()
		if b.continuations[key] == c {
			delete(b.continuations, key)
		}
		b.mu.Unlock()
		slog.Warn("could not post continuation cooldown", "err", err, "run", c.runID)
		return false // fall back to the ordinary continue run
	}
	b.mu.Lock()
	c.cardTS = cardTS
	b.mu.Unlock()
	go b.waitContinuation(ctx, key, c)
	return true
}

func continuationBlocks(c *continuation, seconds int) []slack.Block {
	line := fmt.Sprintf("Continuing in %ds…", seconds)
	if seconds == 1 {
		line = "Continuing in 1s…"
	}
	return []slack.Block{
		section("*Step limit reached*\n" + line + "\nCancel to stop here, or continue now."),
		slack.NewActionBlock("continuation:"+c.id,
			slack.NewButtonBlockElement("continuation_cancel", c.id, plain("Cancel")).WithStyle(slack.StyleDanger),
			slack.NewButtonBlockElement("continuation_continue", c.id, plain("Continue now")).WithStyle(slack.StylePrimary),
		),
	}
}

func (b *Bot) postContinuationCard(ctx context.Context, c *continuation, seconds int) (string, error) {
	opts := []slack.MsgOption{slack.MsgOptionText(fmt.Sprintf("Step limit reached — continuing in %d seconds", seconds), false)}
	if c.thread != "" {
		opts = append(opts, slack.MsgOptionTS(c.thread))
	}
	_, ts, err := b.API.PostMessageContext(ctx, c.channel, append(opts, slack.MsgOptionBlocks(continuationBlocks(c, seconds)...))...)
	return ts, err
}

func (b *Bot) updateContinuationCard(c *continuation, text string) {
	if c.cardTS == "" {
		return
	}
	_, _, _, err := b.API.UpdateMessageContext(context.Background(), c.channel, c.cardTS,
		slack.MsgOptionText(text, false), slack.MsgOptionBlocks(noticeBlocks(core.Notice{Title: "Step limit reached", Task: text, Status: map[bool]string{true: "in_progress", false: "complete"}[strings.HasPrefix(text, "Continuing")]}, b.plansOK())...))
	if err != nil {
		slog.Warn("could not update continuation card", "err", err, "run", c.runID)
	}
}

func (b *Bot) waitContinuation(ctx context.Context, key string, c *continuation) {
	c.timer = time.NewTimer(continuationDelay)
	c.ticker = time.NewTicker(time.Second)
	defer c.timer.Stop()
	defer c.ticker.Stop()
	remaining := int(continuationDelay / time.Second)
	for {
		select {
		case <-ctx.Done():
			b.finishContinuation(key, c, "cancelled")
			return
		case <-c.timer.C:
			if b.finishContinuation(key, c, "continuing") {
				b.startContinuation(ctx, c)
			}
			return
		case <-c.ticker.C:
			remaining--
			if remaining > 0 {
				b.mu.Lock()
				waiting := c.state == "waiting"
				b.mu.Unlock()
				if waiting {
					b.updateContinuationCardCountdown(c, remaining)
				}
			}
		}
	}
}

func (b *Bot) startContinuation(ctx context.Context, c *continuation) {
	resume := b.resumeContinuationFn
	if resume == nil {
		resume = b.resumeContinuation
	}
	// Do not hold up the socket-mode callback or countdown while the agent works.
	go resume(context.WithoutCancel(ctx), c)
}

func (b *Bot) resumeContinuation(ctx context.Context, c *continuation) {
	ev := c.ev
	prof := c.prof
	note := "## Continued after the step limit\nThe previous run (" + c.runID + ") exhausted its step budget. Continue the original task from the current state: inspect the trace and existing effects, do not redo completed work, and finish the remaining steps. This continuation was explicitly requested by the user."
	if c.baseRun != "" {
		note += " The immediately preceding continuation also hit the limit; the original task is in run " + c.baseRun + ". Use that run's trace and the current workspace state rather than treating the latest short answer as the original request."
	}
	// Keep the original request in the run graph: a second continuation must
	// not make the first limited run look like the task itself.
	parentID := c.runID
	if c.baseRun != "" {
		parentID = c.baseRun
	}
	b.respond(context.WithoutCancel(ctx), &ev, nil, &prof, note, parentID)
}

func (b *Bot) updateContinuationCardCountdown(c *continuation, seconds int) {
	_, _, _, err := b.API.UpdateMessageContext(context.Background(), c.channel, c.cardTS,
		slack.MsgOptionText(fmt.Sprintf("Step limit reached — continuing in %d seconds", seconds), false),
		slack.MsgOptionBlocks(continuationBlocks(c, seconds)...))
	if err != nil {
		slog.Debug("countdown update failed", "err", err, "run", c.runID)
	}
}

// finishContinuation is the single state transition for timer and button
// paths. The map entry and state are changed before any Slack/API or agent
// work, so a double click or a timer/click race can only win once.
func (b *Bot) finishContinuation(key string, c *continuation, decision string) bool {
	b.mu.Lock()
	if b.continuations[key] != c || c.state != "waiting" {
		b.mu.Unlock()
		return false
	}
	c.state = decision
	delete(b.continuations, key)
	b.mu.Unlock()
	switch decision {
	case "continuing":
		b.updateContinuationCard(c, "Continuing now…")
	case "cancelled":
		b.updateContinuationCard(c, "Cancelled. The previous answer is unchanged.")
	}
	return true
}

func (b *Bot) decideContinuation(ctx context.Context, cb slack.InteractionCallback, act *slack.BlockAction) {
	key := continuationKey(cb.Channel.ID, cb.Message.ThreadTimestamp)
	b.mu.Lock()
	var c *continuation
	for _, candidate := range b.continuations {
		if candidate.id == act.Value {
			c = candidate
			key = continuationKey(candidate.channel, candidate.thread)
			break
		}
	}
	b.mu.Unlock()
	if c == nil {
		b.ephemeral(ctx, cb, core.Notice{Title: "Continuation", Task: "No longer pending", Detail: "The cooldown already finished or was cancelled."})
		return
	}
	if cb.User.ID != c.ev.User {
		b.ephemeral(ctx, cb, core.Notice{Title: "Continuation", Task: "Not allowed", Status: "error", Detail: "Only the person who asked to continue can use these buttons."})
		return
	}
	decision := "cancelled"
	if act.ActionID == "continuation_continue" {
		decision = "continuing"
	}
	if !b.finishContinuation(key, c, decision) {
		b.ephemeral(ctx, cb, core.Notice{Title: "Continuation", Task: "No longer pending", Detail: "The cooldown already finished or was cancelled."})
		return
	}
	if decision == "continuing" {
		b.startContinuation(ctx, c)
	}
	b.ephemeral(ctx, cb, core.Notice{Title: "Continuation", Task: map[string]string{"continuing": "Continuing now", "cancelled": "Cancelled"}[decision]})
}
