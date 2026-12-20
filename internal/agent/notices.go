package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/mrdon/kit/internal/anthropic"
	"github.com/mrdon/kit/internal/tools"
)

// sendRateLimitNotice replies with a friendly "start a new thread"
// message when we get a 429 from the Claude API. The common cause is a
// long-running thread whose session history has pushed the per-minute
// input-token budget over the limit — retrying in-thread won't help
// because every subsequent call replays the same bloated history.
func (a *Agent) sendRateLimitNotice(ctx context.Context, ec *tools.ExecContext, in RunInput) {
	notice := "The conversation is getting too long for me to keep up. Please start a new thread (or DM) to continue — I'll have a fresh slate there."
	if ec.Responder != nil {
		_ = ec.Responder.Send(ctx, notice)
		return
	}
	_ = in.Slack.PostMessage(ctx, in.Channel, in.ThreadTS, notice)
}

// sendLimitNotice tells the person waiting why there is no answer. The
// two causes need different advice: a 429 from Anthropic on this
// conversation is usually its own length, and a new thread fixes it; a
// workspace key that is resting after a 429 has nothing to do with the
// conversation, and a new thread would hit the same rest.
func (a *Agent) sendLimitNotice(ctx context.Context, ec *tools.ExecContext, in RunInput, err error) {
	wait, resting := anthropic.RetryAfter(err)
	if !resting {
		a.sendRateLimitNotice(ctx, ec, in)
		return
	}
	notice := coolingDownNotice(wait)
	if ec != nil && ec.Responder != nil {
		_ = ec.Responder.Send(ctx, notice)
		return
	}
	if in.Slack != nil {
		_ = in.Slack.PostMessage(ctx, in.Channel, in.ThreadTS, notice)
	}
}

// coolingDownNotice words the wait for a person: nobody needs "37s".
func coolingDownNotice(wait time.Duration) string {
	return "This workspace's Anthropic key has hit its rate limit, so I can't answer right now. Please try again in " +
		roughWait(wait) + ". (Starting a new thread won't help: the limit is on the key, not this conversation.)"
}

// roughWait rounds a wait up to something a person would say.
func roughWait(wait time.Duration) string {
	switch {
	case wait <= 10*time.Second:
		return "a few seconds"
	case wait <= 40*time.Second:
		return "about half a minute"
	case wait <= 90*time.Second:
		return "about a minute"
	}
	return fmt.Sprintf("about %d minutes", int((wait+30*time.Second)/time.Minute))
}
