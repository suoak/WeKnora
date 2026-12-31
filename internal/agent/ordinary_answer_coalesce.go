package agent

import (
	"context"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/event"
)

// ordinaryAnswerCoalescer runs only after the provider guard has delivered each
// original frame. It owns no authorization and never publishes asynchronously.
// The existing bounded writer supplies UTF-8 splitting and a hold timer; the
// stream driver services that timer even when no next provider frame arrives.
type ordinaryAnswerCoalescer struct {
	body        synthesisCoalescer
	ctx         context.Context
	candidateAt time.Time
	started     bool
}

func newOrdinaryAnswerCoalescer(ctx context.Context, publish func(string, time.Time)) *ordinaryAnswerCoalescer {
	c := &ordinaryAnswerCoalescer{ctx: ctx}
	c.body = synthesisCoalescer{
		maxBytes: synthesisCoalesceMaxBytes,
		maxHold:  synthesisCoalesceMaxHold,
		now:      time.Now,
		emit: func(content string) error {
			if err := c.check(); err != nil {
				return err
			}
			publish(content, c.candidateAt)
			return c.check()
		},
	}
	c.body.resetSegment()
	return c
}

func (c *ordinaryAnswerCoalescer) check() error {
	if err := event.PublicationFailure(c.ctx); err != nil {
		return err
	}
	// Raw frames retain their existing queue check, and the real publication
	// subscriber still prepares and reauthorizes each write. This extra local
	// boundary must not add another snapshot/query per coalesced publication.
	if err := answerwindow.FromContext(c.ctx).CheckLocal(); err != nil && err != answerwindow.ErrFreshSnapshotRequired {
		return err
	}
	// Crossing retrieval may require a new snapshot. That is acquired by the
	// unchanged synchronous publication path, never treated as authorization
	// here or converted into a permanent rejection before it can run.
	return event.CheckPublication(c.ctx)
}

func (c *ordinaryAnswerCoalescer) feed(content string, candidateAt time.Time) {
	visible := strings.TrimSpace(content) != ""
	if !c.started && !visible {
		return // Leading empty/whitespace frames cannot consume the immediate first-body slot.
	}
	// Preserve the original visible candidate, never the later flush/write time.
	// Only the successful actual publication calls Window.AuthorizedBody.
	if visible {
		c.started = true
		c.candidateAt = candidateAt
	}
	c.fail(c.body.feed(content))
}

func (c *ordinaryAnswerCoalescer) fail(err error) {
	if err == nil {
		return
	}
	c.body.fail(err)
	answerwindow.FromContext(c.ctx).Reject(err)
}

func (c *ordinaryAnswerCoalescer) boundary() bool {
	err := c.body.segmentBoundary()
	c.fail(err)
	return err == nil && c.body.err == nil
}

func (c *ordinaryAnswerCoalescer) wait() *synthesisStreamWait {
	return &synthesisStreamWait{
		timer: c.body.timerChannel,
		fire: func() error {
			if err := c.check(); err != nil {
				c.fail(err)
				return err
			}
			return c.body.flush()
		},
		abort: c.body.reject,
	}
}
