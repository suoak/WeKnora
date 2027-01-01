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
	body    synthesisCoalescer
	ctx     context.Context
	spans   []ordinaryBodyCandidate
	started bool
}

type ordinaryBodyCandidate struct {
	text string
	at   time.Time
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
			publish(content, c.candidateFor(len(content)))
			if err := c.check(); err != nil {
				return err
			}
			c.consume(len(content))
			return nil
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
	if c.body.err != nil || c.body.rejected || content == "" {
		return
	}
	visible := strings.TrimSpace(content) != ""
	if !c.started && !visible {
		return // Leading empty/whitespace frames cannot consume the immediate first-body slot.
	}
	if visible {
		c.started = true
	}
	// Keep original spans until each actual write succeeds. A split publication
	// can only use candidates whose non-whitespace text is in that same piece.
	c.spans = append(c.spans, ordinaryBodyCandidate{text: content, at: candidateAt})
	c.fail(c.body.feed(content))
}

func (c *ordinaryAnswerCoalescer) candidateFor(bytes int) time.Time {
	var candidate time.Time
	for _, span := range c.spans {
		if bytes <= 0 {
			break
		}
		n := min(bytes, len(span.text))
		if strings.TrimSpace(span.text[:n]) != "" && span.at.After(candidate) {
			candidate = span.at
		}
		bytes -= n
	}
	return candidate
}

func (c *ordinaryAnswerCoalescer) consume(bytes int) {
	for bytes > 0 && len(c.spans) > 0 {
		n := min(bytes, len(c.spans[0].text))
		c.spans[0].text = c.spans[0].text[n:]
		bytes -= n
		if c.spans[0].text == "" {
			c.spans[0] = ordinaryBodyCandidate{}
			c.spans = c.spans[1:]
		}
	}
}

func (c *ordinaryAnswerCoalescer) fail(err error) {
	if err == nil {
		return
	}
	c.body.fail(err)
	c.spans = nil
	answerwindow.FromContext(c.ctx).Reject(err)
}

func (c *ordinaryAnswerCoalescer) boundary() bool {
	err := c.body.segmentBoundary()
	c.fail(err)
	return err == nil && c.body.err == nil
}

func (c *ordinaryAnswerCoalescer) wait() *synthesisStreamWait {
	return &synthesisStreamWait{
		timer:               c.body.timerChannel,
		rejectIncompleteEOF: true,
		fire: func() error {
			if err := c.check(); err != nil {
				c.fail(err)
				return err
			}
			err := c.body.flush()
			c.fail(err)
			return err
		},
		abort: func() {
			c.body.reject()
			c.spans = nil
		},
	}
}
