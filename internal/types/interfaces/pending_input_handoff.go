package interfaces

import (
	"context"
	"encoding/json"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/google/uuid"
)

// PendingInputKey addresses one server event on one original owned turn.
// It is only used by the trusted internal-cancellation handoff, never admission.
type PendingInputKey struct {
	TenantID                            uint64
	SessionID, SourceMessage, SourceRun string
	EventID                             string
	OwnerID                             string
}

// Valid requires the original marker's two IDs and its ownership namespace.
func (k PendingInputKey) Valid() bool {
	return k.TenantID != 0 && k.SessionID != "" && k.SourceMessage != "" && k.SourceRun != "" && k.EventID != ""
}

// IDs returns stable user, assistant and request IDs; this grants no execution.
func (k PendingInputKey) IDs() (string, string, string) {
	raw, _ := json.Marshal(k) // All fields have fixed primitive encodings.
	key := uuid.NewSHA1(uuid.NameSpaceOID, raw)
	return uuid.NewSHA1(key, []byte("user")).String(),
		uuid.NewSHA1(key, []byte("assistant")).String(), uuid.NewSHA1(key, []byte("request")).String()
}

// PendingInputMessageStore is optional. Both stable rows must be persisted in
// one transaction and read back with the original ownership and source binding.
// An error, including an unknown commit, never permits automatic model startup.
type PendingInputMessageStore interface {
	PersistPendingInputPair(context.Context, PendingInputKey, *types.Message, *types.Message) (
		*types.Message, *types.Message, error,
	)
}

// PendingInputClaimer is optional and limited to the new internal handoff.
// Only a definite true winner may start. False/unknown must never be retried as
// a fresh run. The source marker, full queue snapshot, stop and destination are
// checked atomically; the first event remains auditable on the destination.
type PendingInputClaimer interface {
	ClaimPendingInput(context.Context, PendingInputKey, []StreamEvent, []StreamEvent) (bool, error)
	PendingInputStopped(context.Context, string, string) (bool, error)
	ReleasePendingInputSource(context.Context, string, string, string) error
}

// PendingInputState is a retained control receipt, never an authorization grant
// or proof that a provider request succeeded. Issued includes an unknown start.
type PendingInputState struct {
	Key        PendingInputKey `json:"key"`
	Token      string          `json:"token"`
	Phase      string          `json:"phase"`
	Issued     bool            `json:"issued"`
	Digest     string          `json:"digest"`
	Selected   []string        `json:"selected"`
	StorageRaw string          `json:"-"`
}

// PendingInputLifecycle keeps preparation, single issuance and HTTP stop on one
// backend gate. A failed/unknown operation never grants another issuance.
type PendingInputLifecycle interface {
	PreparePendingInput(context.Context, PendingInputKey, string, []StreamEvent, []StreamEvent) (bool, error)
	StartPendingInput(context.Context, PendingInputKey, string) (bool, error)
	FinishPendingInput(context.Context, PendingInputKey, string, bool) error
	LookupPendingInput(context.Context, string) (*PendingInputState, error)
	StopPendingInput(context.Context, PendingInputKey, StreamEvent) (*PendingInputState, bool, error)
}
