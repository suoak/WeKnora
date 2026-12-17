package access

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Accounting-only units, not a fabricated namespace/DB/source positive proof.
func TestNativeWikiN1ReservationOwnerUseIsPrivateAndNeverOrdinaryReentry(t *testing.T) {
	s := &WebKnowledgeReadScope{observed: map[string]webDocumentBinding{}}
	r, err := s.tryReserveNativeScope()
	require.NoError(t, err)
	completion := &nativeDefaultNamespaceCompletion{1}
	r.parentCompletion = completion
	op := &nativeDefaultNamespaceOperation{scope: s, reservation: r, completion: completion}
	use, err := op.beginNativeReservationUse()
	require.NoError(t, err)
	require.NoError(t, use.valid(s))
	require.Zero(t, s.nativeUses)
	copied := *use
	require.Error(t, copied.valid(s))
	copied.finish()
	require.Same(t, use, r.ownerUse)
	_, err = op.beginNativeReservationUse()
	require.Error(t, err)
	_, err = s.beginWebScopeUse()
	require.Error(t, err)
	require.True(t, s.coverageIncomplete)
	require.Error(t, use.valid(s))
	require.Zero(t, s.nativeUses)
	use.finish()
	require.Nil(t, r.ownerUse)
	require.Error(t, use.valid(s))
	require.Error(t, r.release(s))
	require.Nil(t, s.nativeReservation)
}

func TestNativeWikiN1ReservationOwnerRejectsHeldOrQuarantinedFrame(t *testing.T) {
	for _, mode := range []string{"held", "quarantined", "closed_with_error"} {
		t.Run(mode, func(t *testing.T) {
			s := &WebKnowledgeReadScope{}
			r, err := s.tryReserveNativeScope()
			require.NoError(t, err)
			completion := &nativeDefaultNamespaceCompletion{1}
			r.parentCompletion = completion
			state := &nativeA0State{phase: nativeA0Active, done: make(chan struct{})}
			if mode != "held" {
				close(state.done)
				state.phase = nativeA0Closed
			}
			if mode == "quarantined" {
				state.quarantined = true
			}
			if mode == "closed_with_error" {
				state.releaseErr = ErrNativeWikiNamespaceExpired
			}
			op := &nativeDefaultNamespaceOperation{scope: s, reservation: r, completion: completion, owner: &nativeWikiNamespaceA0Owner{state: state}}
			use, err := op.beginNativeReservationUse()
			require.Error(t, err)
			require.Nil(t, use)
			require.Nil(t, r.ownerUse)
			require.Zero(t, s.nativeUses)
		})
	}
}
