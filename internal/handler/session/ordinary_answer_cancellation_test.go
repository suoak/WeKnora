package session

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tencent/WeKnora/internal/answerwindow"
	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/event"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

// The pending-message proof reads this sole document for KB selection, scope
// CheckReferences, then checkEvidenceMetadata. Block the actual metadata read,
// rather than replacing the live proof with a synthetic publication gate.
type ordinaryCancellationDocuments struct {
	streamProofDocuments
	mu      sync.Mutex
	armed   bool
	reads   int
	entered chan context.Context
	release chan struct{}
}

func (d *ordinaryCancellationDocuments) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	d.mu.Lock()
	block := false
	if d.armed {
		d.reads++
		block = d.reads == 3
	}
	d.mu.Unlock()
	if block {
		d.entered <- ctx
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-d.release:
		}
	}
	return d.streamProofDocuments.GetKnowledgeByIDOnly(ctx, id)
}

func TestOrdinaryAnswerCancellationDuringRealMetadataProof(t *testing.T) {
	for _, mode := range []string{"answer_limit", "producer_closed", "parent_cancel", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root, s, messages, base, user, refs := scopedStreamFixture(t)
				parent, cancel := context.WithCancel(root)
				defer cancel()
				docs := &ordinaryCancellationDocuments{
					streamProofDocuments: h.knowledgeService.(streamProofDocuments),
					entered:              make(chan context.Context, 1), release: make(chan struct{}),
				}
				h.knowledgeService = docs
				s.setKnowledgeEvidenceProvider(func(context.Context) (types.References, error) { return refs, nil })
				manager := &scopedProofStreamManager{StreamManager: base, handler: h, stream: s, tenant: 1}
				start := time.Now()
				phase, window := answerwindow.New(parent, parent, start.Add(180*time.Second),
					start.Add(240*time.Second), 60*time.Second, true,
					func(context.Context) (bool, error) { return false, nil })
				defer window.Close()
				appendBody := func(text string) error {
					frame, stop := event.PublicationContext(phase, parent)
					defer stop()
					return manager.AppendEvent(frame, "s", "m", interfaces.StreamEvent{
						ID: "same-answer", Type: types.ResponseTypeAnswer, Content: text,
					})
				}
				time.Sleep(134 * time.Second)
				require.NoError(t, appendBody("first authorized body"))
				require.NoError(t, window.AuthorizedBody(time.Now()))
				time.Sleep(time.Until(start.Add(193 * time.Second)))
				if mode == "revoked" {
					user.IsActive = false
					require.ErrorIs(t, appendBody("withheld body"), access.ErrForbidden)
					require.NoError(t, phase.Err(), "a mapped denial alone is not a canceled phase")
				} else {
					docs.mu.Lock()
					docs.armed = true
					docs.mu.Unlock()
					result := make(chan error, 1)
					go func() { result <- appendBody("withheld body") }()
					proof := <-docs.entered
					docs.mu.Lock()
					readsAtBlock := docs.reads
					docs.mu.Unlock()
					require.Equal(t, 3, readsAtBlock,
						"the metadata dependency, after KB and reference reads, was reached")
					require.NoError(t, proof.Err())
					switch mode {
					case "answer_limit":
						time.Sleep(time.Second)
						synctest.Wait()
					case "parent_cancel":
						cancel()
					case "producer_closed":
						// A provider owns its child, never the phase used by publication.
						producer, stop := context.WithCancel(phase)
						stop()
						require.ErrorIs(t, producer.Err(), context.Canceled)
						require.NoError(t, proof.Err())
						close(docs.release)
					}
					err := <-result
					synctest.Wait()
					if mode == "producer_closed" {
						require.NoError(t, err)
						require.False(t, s.proofSealed)
						require.Len(t, base.events, 2)
						return
					}
					require.ErrorIs(t, err, access.ErrForbidden, "preserve the existing opaque proof mapping")
					require.ErrorIs(t, proof.Err(), context.Canceled)
					if mode == "answer_limit" {
						require.NoError(t, parent.Err())
						require.ErrorIs(t, context.Cause(phase), context.DeadlineExceeded)
						fields := event.PublicationContextDiagnostics(phase, time.Now())
						require.EqualValues(t, 46000, fields["phase_deadline_remaining_ms"])
						require.Equal(t, "cancelled", fields["phase_context_error"])
						require.Equal(t, "deadline_exceeded", fields["answer_window_context_cause"])
						require.EqualValues(t, 0, fields["answer_window_remaining_ms"])
					}
				}
				require.True(t, s.proofSealed)
				require.Positive(t, messages.clears)
				require.False(t, messages.row.ExecutionContext.KnowledgeEvidenceVerified)
				for _, frame := range base.events {
					require.NotEqual(t, types.ResponseTypeReferences, frame.Type)
					require.NotEqual(t, "withheld body", frame.Content)
					if frame.Done {
						require.Equal(t, types.ResponseTypeError, frame.Type)
					}
				}
			})
		})
	}
}
