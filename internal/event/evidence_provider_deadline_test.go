package event

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEvidenceProviderPhaseCheckpointIsSameFrameAndTerminalOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := context.Background()
		phase, cancel := context.WithTimeout(parent, time.Second)
		defer cancel()
		work, done := PublicationContext(phase, parent)
		defer done()
		require.NoError(t, CheckEvidenceProviderPhaseDeadline(work))
		time.Sleep(time.Second)
		synctest.Wait()
		fact := CheckEvidenceProviderPhaseDeadline(work)
		require.ErrorIs(t, fact, context.DeadlineExceeded)
		require.True(t, IsEvidenceProviderPhaseDeadline(work, fact))
		require.False(t, IsUncommittedPhaseDeadline(fact), "failure cannot recover into synthesis")
		require.False(t, IsEvidenceProviderPhaseDeadline(work, context.DeadlineExceeded))
		require.False(t, IsEvidenceProviderPhaseDeadline(work, fmt.Errorf("unknown wrapper: %w", fact)))
		require.False(t, IsEvidenceProviderPhaseDeadline(work, errors.Join(fact, context.Canceled)))
		require.False(t, IsEvidenceProviderPhaseDeadline(work, errors.Join(fact, errors.New("denied"))))
		other, stop := PublicationContext(phase, parent)
		defer stop()
		require.False(t, IsEvidenceProviderPhaseDeadline(other, fact))
		shorter, cancelShorter := context.WithDeadline(work, time.Now().Add(-time.Millisecond))
		defer cancelShorter()
		require.False(t, IsEvidenceProviderPhaseDeadline(shorter, fact))
		require.NoError(t, CheckEvidenceProviderPhaseDeadline(shorter))
		require.NoError(t, CheckEvidenceProviderPhaseDeadline(phase), "no frame cannot mint a fact")
		f := fact.(*evidenceProviderPhaseDeadline).frame
		f.writing = true
		require.NoError(t, CheckEvidenceProviderPhaseDeadline(work))
		require.False(t, IsEvidenceProviderPhaseDeadline(work, fact))
		f.writing, f.published = false, true
		require.NoError(t, CheckEvidenceProviderPhaseDeadline(work))
		require.False(t, IsEvidenceProviderPhaseDeadline(work, fact))
	})
}

func TestEvidenceProviderPhaseCheckpointRejectsOtherCancellationSources(t *testing.T) {
	for _, mode := range []string{
		"parent", "authority", "parent_deadline", "synthesis", "cancelled", "custom_cause", "committed",
	} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancelParent := context.WithCancel(context.Background())
				defer cancelParent()
				authority, cancelAuthority := context.WithCancel(context.Background())
				defer cancelAuthority()
				if mode == "parent_deadline" {
					var stop context.CancelFunc
					parent, stop = context.WithTimeout(parent, time.Second)
					defer stop()
				}
				phase, cancel := context.WithTimeout(parent, time.Second)
				defer cancel()
				if mode == "synthesis" {
					var stop context.CancelFunc
					phase, stop = WithSynthesisPublicationDeadline(parent, time.Now().Add(time.Second))
					defer stop()
				}
				if mode == "custom_cause" {
					var stop context.CancelFunc
					phase, stop = context.WithDeadlineCause(parent, time.Now().Add(time.Second), errors.New("unknown"))
					defer stop()
				}
				if mode == "committed" {
					phase = AnswerCommitted(phase)
				}
				work, done := PublicationContext(PublicationParent(phase, parent), authority)
				defer done()
				switch mode {
				case "parent":
					cancelParent()
				case "authority":
					cancelAuthority()
				case "cancelled":
					cancel()
				}
				time.Sleep(time.Second)
				synctest.Wait()
				require.NoError(t, CheckEvidenceProviderPhaseDeadline(work))
			})
		})
	}
}
