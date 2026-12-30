package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

const (
	proofTestError   = "SYNTHETIC_PROOF_RAW_ERROR"
	proofTestContext = "SYNTHETIC_PROOF_CONTEXT"
)

type proofTestDocuments func(context.Context, string) (*types.Knowledge, error)

func (f proofTestDocuments) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	return f(ctx, id)
}

type proofTestKBs func(context.Context, string) (*types.KnowledgeBase, error)

func (f proofTestKBs) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	return f(ctx, id)
}

func captureStreamProofDiagnostics(t *testing.T) *bytes.Buffer {
	t.Helper()
	app := logger.GetLogger(context.Background()).Logger
	output, formatter, level := app.Out, app.Formatter, app.GetLevel()
	var logs bytes.Buffer
	logger.SetOutput(&logs)
	app.SetFormatter(&logrus.JSONFormatter{})
	app.SetLevel(logrus.WarnLevel)
	t.Cleanup(func() {
		app.SetLevel(level)
		app.SetFormatter(formatter)
		logger.SetOutput(output)
	})
	return &logs
}

func requireStreamProofDiagnostic(
	t *testing.T, logs *bytes.Buffer, step, detail, ctxState string, causes ...string,
) {
	t.Helper()
	var messages []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if !strings.Contains(line, "[web_proof]") {
			continue
		}
		var entry map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(line), &entry))
		require.Len(t, entry, 4)
		for _, key := range []string{"caller", "level", "msg", "time"} {
			require.Contains(t, entry, key)
		}
		for _, private := range []string{
			proofTestError, proofTestContext, "request_id", "user-a", "doc-b", "kb-b", "msg-scoped", webHandleB,
		} {
			require.NotContains(t, line, private)
		}
		var message string
		require.NoError(t, json.Unmarshal(entry["msg"], &message))
		messages = append(messages, message)
	}
	if step == "" {
		require.Empty(t, messages)
		return
	}
	fields := []string{"[web_proof]", "step=" + step, "detail=" + detail}
	for _, field := range []string{"forbidden", "unauthorized", "deadline", "canceled", "not_found"} {
		fields = append(fields, fmt.Sprintf("%s=%t", field, slices.Contains(causes, field)))
	}
	fields = append(fields, "ctx="+ctxState)
	require.Equal(t, []string{strings.Join(fields, " ")}, messages)
}

func streamProofTestDeps(f *webMessageFixture) WebScopedMessageDeps {
	return WebScopedMessageDeps{Resolver: f.resolver, KnowledgeBases: f.kbs, Documents: f.docs}
}

func TestScopedMessageStreamProofLookupDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lookup    string
		after     int
		filter    bool
		completed bool
		cause     error
		cancel    bool
		detail    string
		wantStep  string
		wantCtx   string
		wantFlags []string
		wantErr   error
	}{
		{
			name: "document_query_deadline", lookup: "document", cause: context.DeadlineExceeded,
			wantStep: "load_document", wantFlags: []string{"deadline"}, wantErr: ErrForbidden,
		},
		{
			name: "document_mixed_denial", lookup: "document",
			cause:    errors.Join(ErrForbidden, context.DeadlineExceeded),
			wantStep: "load_document", wantFlags: []string{"forbidden", "deadline"}, wantErr: ErrForbidden,
		},
		{
			name: "document_unauthorized", lookup: "document", cause: ErrUnauthorized,
			wantStep: "load_document", wantFlags: []string{"unauthorized"}, wantErr: ErrUnauthorized,
		},
		{
			name: "document_not_found", lookup: "document", cause: ErrNotFound,
			wantStep: "load_document", wantFlags: []string{"not_found"}, wantErr: ErrNotFound,
		},
		{
			name: "document_missing_row", lookup: "document", detail: "missing_row",
			wantStep: "load_document", wantFlags: []string{"forbidden"}, wantErr: ErrForbidden,
		},
		{
			name: "document_identity_mismatch", lookup: "document", detail: "identity_mismatch",
			wantStep: "load_document", wantFlags: []string{"forbidden"}, wantErr: ErrForbidden,
		},
		{
			name: "kb_filter_query_deadline", lookup: "kb", filter: true, cause: context.DeadlineExceeded,
			wantStep: "load_kb_filter", wantFlags: []string{"deadline"}, wantErr: ErrForbidden,
		},
		{
			name: "kb_filter_mixed_unauthorized", lookup: "kb", filter: true,
			cause: errors.Join(context.Canceled, ErrUnauthorized), wantStep: "load_kb_filter",
			wantFlags: []string{"unauthorized", "canceled"}, wantErr: ErrForbidden,
		},
		{
			name: "kb_query_deadline", lookup: "kb", cause: context.DeadlineExceeded,
			wantStep: "load_kb", wantFlags: []string{"deadline"}, wantErr: ErrForbidden,
		},
		{
			name: "kb_denial_with_canceled_context", lookup: "kb", cancel: true, cause: ErrForbidden,
			wantStep: "load_kb", wantFlags: []string{"forbidden"}, wantCtx: "canceled", wantErr: ErrForbidden,
		},
		{
			name: "evidence_metadata_deadline", lookup: "document", after: 2, cause: context.DeadlineExceeded,
			wantStep: "evidence_meta", wantFlags: []string{"deadline"}, wantErr: ErrForbidden,
		},
		{
			name: "completed_evidence_metadata_deadline", lookup: "document", after: 2, completed: true,
			cause: context.DeadlineExceeded, wantStep: "evidence_meta", wantFlags: []string{"deadline"},
			wantErr: ErrForbidden,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureStreamProofDiagnostics(t)
			f := newWebMessageFixture(webHandleB)
			f.message.IsCompleted = tc.completed
			if tc.filter {
				f.message.ExecutionContext.KnowledgeScope.KnowledgeBaseIDs = []string{"kb-b"}
			}
			ctx, cancel := context.WithCancel(logger.WithRequestID(f.ctx, proofTestContext))
			defer cancel()
			deps := streamProofTestDeps(f)
			var cause error
			if tc.cause != nil {
				cause = fmt.Errorf("%s: %w", proofTestError, tc.cause)
			}
			calls := 0
			switch tc.lookup {
			case "document":
				deps.Documents = proofTestDocuments(func(ctx context.Context, id string) (*types.Knowledge, error) {
					calls++
					if calls <= tc.after {
						return f.docs.GetKnowledgeByIDOnly(ctx, id)
					}
					if tc.detail == "identity_mismatch" {
						return &types.Knowledge{ID: proofTestError, KnowledgeBaseID: "kb-b"}, nil
					}
					return nil, cause
				})
			case "kb":
				deps.KnowledgeBases = proofTestKBs(func(context.Context, string) (*types.KnowledgeBase, error) {
					calls++
					if tc.cancel {
						cancel()
					}
					return nil, cause
				})
			}
			// With one referenced document, load and CheckReferences read it before metadata re-reads it.
			scopedCtx, scope, err := AuthorizeScopedMessageStream(ctx, f.message, deps)
			require.ErrorIs(t, err, tc.wantErr)
			require.Nil(t, scopedCtx)
			require.Nil(t, scope)
			require.Equal(t, tc.after+1, calls)
			detail, ctxState := tc.detail, tc.wantCtx
			if detail == "" {
				detail = "none"
			}
			if ctxState == "" {
				ctxState = "none"
				require.NoError(t, ctx.Err())
			}
			requireStreamProofDiagnostic(t, logs, tc.wantStep, detail, ctxState, tc.wantFlags...)
			if tc.completed {
				logs.Reset()
				calls = 0
				_, _, err := AuthorizeScopedMessage(ctx, f.message, deps)
				require.ErrorIs(t, err, tc.wantErr)
				require.Equal(t, tc.after+1, calls)
				requireStreamProofDiagnostic(t, logs, "", "", "")
			}
		})
	}
}

func TestScopedMessageStreamProofDiagnosticsLiveRevocation(t *testing.T) {
	logs := captureStreamProofDiagnostics(t)
	f := newWebMessageFixture(webHandleB)
	ctx := logger.WithRequestID(f.ctx, proofTestContext)
	deps := streamProofTestDeps(f)
	for _, completed := range []bool{false, true} {
		f.message.IsCompleted = completed
		scopedCtx, scope, err := AuthorizeScopedMessageStream(ctx, f.message, deps)
		require.NoError(t, err)
		loaded, strict, err := WebKnowledgeReadScopeFromContext(scopedCtx)
		require.NoError(t, err)
		require.True(t, strict)
		require.Same(t, scope, loaded)
	}
	requireStreamProofDiagnostic(t, logs, "", "", "")

	f.message.IsCompleted = false
	f.message.ExecutionContext.KnowledgeEvidenceVerified = false
	_, _, err := AuthorizeScopedMessageStream(ctx, f.message, deps)
	require.ErrorIs(t, err, ErrScopedStreamEvidencePending)
	requireStreamProofDiagnostic(t, logs, "", "", "")

	// Revoke the active membership for the caller's workspace in the real resolver.
	f.members.members["user-a"][0].Status = types.TenantMemberStatusSuspended
	_, _, err = AuthorizeScopedMessageStream(ctx, f.message, deps)
	require.ErrorIs(t, err, ErrForbidden)
	requireStreamProofDiagnostic(t, logs, "resolve", "none", "none", "forbidden")
}

func TestScopedMessageStreamProofDiagnosticsEarlyFailure(t *testing.T) {
	logs := captureStreamProofDiagnostics(t)
	f := newWebMessageFixture(webHandleB)
	f.message.IsCompleted = false
	deps := streamProofTestDeps(f)
	ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	_, _, err := AuthorizeScopedMessageStream(ctx, f.message, deps)
	require.ErrorIs(t, err, ErrUnauthorized)
	requireStreamProofDiagnostic(t, logs, "caller", "none", "deadline", "unauthorized")

	logs.Reset()
	_, _, err = AuthorizeScopedMessageStream(f.ctx, nil, deps)
	require.ErrorIs(t, err, ErrForbidden)
	requireStreamProofDiagnostic(t, logs, "message", "invalid_shape", "none", "forbidden")

	logs.Reset()
	f.message.ExecutionContext.KnowledgeEvidence = nil
	_, _, err = AuthorizeScopedMessageStream(f.ctx, f.message, deps)
	require.ErrorIs(t, err, ErrForbidden)
	requireStreamProofDiagnostic(t, logs, "cited_refs", "evidence_mismatch", "none", "forbidden")
}
