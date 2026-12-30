package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

type missingProofDocuments struct {
	interfaces.KnowledgeService
	read func(context.Context, string) (*types.Knowledge, error)
}

func (s missingProofDocuments) GetKnowledgeByIDOnly(ctx context.Context, id string) (*types.Knowledge, error) {
	return s.read(ctx, id)
}

type missingProofKBs struct {
	interfaces.KnowledgeBaseService
	read func(context.Context, string) (*types.KnowledgeBase, error)
}

func (s missingProofKBs) GetKnowledgeBaseByIDOnly(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	return s.read(ctx, id)
}

func captureMissingProofLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	app := logger.GetLogger(context.Background()).Logger
	out, formatter, level := app.Out, app.Formatter, app.GetLevel()
	var logs bytes.Buffer
	logger.SetOutput(&logs)
	app.SetFormatter(&logrus.JSONFormatter{})
	app.SetLevel(logrus.WarnLevel)
	t.Cleanup(func() {
		app.SetLevel(level)
		app.SetFormatter(formatter)
		logger.SetOutput(out)
	})
	return &logs
}

func TestScopedStreamRepositoryMissingDiagnostics(t *testing.T) {
	unknown := errors.New("SYNTHETIC_DATABASE_ERROR")
	for _, tc := range []struct {
		name, lookup, detail, flags string
		cause                       error
		filter, mismatch            bool
		wantErr                     error
	}{
		{
			name: "document_repository_missing", lookup: "document", cause: repository.ErrKnowledgeNotFound,
			flags: "forbidden=false unauthorized=false deadline=false canceled=false not_found=true",
		},
		{
			name: "kb_repository_missing", lookup: "kb", cause: repository.ErrKnowledgeBaseNotFound,
			flags: "forbidden=false unauthorized=false deadline=false canceled=false not_found=true",
		},
		{
			name: "kb_filter_repository_missing", lookup: "kb", filter: true,
			cause: repository.ErrKnowledgeBaseNotFound,
			flags: "forbidden=false unauthorized=false deadline=false canceled=false not_found=true",
		},
		{
			name: "document_unknown_database", lookup: "document", cause: unknown,
			flags: "forbidden=false unauthorized=false deadline=false canceled=false not_found=false",
		},
		{
			name: "kb_unknown_database", lookup: "kb", cause: unknown,
			flags: "forbidden=false unauthorized=false deadline=false canceled=false not_found=false",
		},
		{
			name: "document_mixed_denial_deadline", lookup: "document",
			cause: errors.Join(repository.ErrKnowledgeNotFound, access.ErrForbidden, context.DeadlineExceeded),
			flags: "forbidden=true unauthorized=false deadline=true canceled=false not_found=true",
		},
		{
			name: "kb_mixed_unauthorized_cancel", lookup: "kb",
			cause:   errors.Join(repository.ErrKnowledgeBaseNotFound, access.ErrUnauthorized, context.Canceled),
			flags:   "forbidden=false unauthorized=true deadline=false canceled=true not_found=true",
			wantErr: access.ErrUnauthorized,
		},
		{
			name: "access_missing_unchanged", lookup: "document", cause: access.ErrNotFound,
			flags:   "forbidden=false unauthorized=false deadline=false canceled=false not_found=true",
			wantErr: access.ErrNotFound,
		},
		{
			name: "kb_nil_row", lookup: "kb", detail: "missing_row",
			flags: "forbidden=true unauthorized=false deadline=false canceled=false not_found=false",
		},
		{
			name: "kb_identity_mismatch", lookup: "kb", mismatch: true, detail: "identity_mismatch",
			flags: "forbidden=true unauthorized=false deadline=false canceled=false not_found=false",
		},
		{
			name: "kb_filter_nil_row", lookup: "kb", filter: true, detail: "missing_row",
			flags: "forbidden=true unauthorized=false deadline=false canceled=false not_found=false",
		},
		{
			name: "kb_filter_identity_mismatch", lookup: "kb", filter: true, mismatch: true,
			detail: "identity_mismatch",
			flags:  "forbidden=true unauthorized=false deadline=false canceled=false not_found=false",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, ctx, _, messages, _, _, refs := scopedStreamFixture(t)
			messages.row.ExecutionContext.KnowledgeEvidenceVerified = true
			messages.row.ExecutionContext.KnowledgeEvidence = refs
			if tc.filter {
				messages.row.ExecutionContext.KnowledgeScope.KnowledgeBaseIDs = []string{"kb-b1"}
			}
			var cause error
			if tc.cause != nil {
				cause = fmt.Errorf("SYNTHETIC_RAW_ERROR: %w", tc.cause)
			}
			calls := 0
			step := "load_document"
			if tc.lookup == "document" {
				h.knowledgeService = missingProofDocuments{
					KnowledgeService: h.knowledgeService,
					read: func(context.Context, string) (*types.Knowledge, error) {
						calls++
						return nil, cause
					},
				}
			} else {
				step = "load_kb"
				if tc.filter {
					step = "load_kb_filter"
				}
				h.knowledgebaseService = missingProofKBs{
					KnowledgeBaseService: h.knowledgebaseService,
					read: func(context.Context, string) (*types.KnowledgeBase, error) {
						calls++
						if tc.mismatch {
							return &types.KnowledgeBase{ID: "SYNTHETIC_WRONG_ID"}, nil
						}
						return nil, cause
					},
				}
			}
			logs := captureMissingProofLog(t)
			ctx = logger.WithRequestID(ctx, "SYNTHETIC_PRIVATE_REQUEST")
			ctx = logger.WithField(ctx, "private_identity", "SYNTHETIC_PRIVATE_IDENTITY")
			wantErr := tc.wantErr
			if wantErr == nil {
				wantErr = access.ErrForbidden
			}
			detail := tc.detail
			if detail == "" {
				detail = "none"
			}
			for _, completed := range []bool{false, true} {
				messages.row.IsCompleted = completed
				logs.Reset()
				calls = 0
				err := h.authorizeStreamMessage(ctx, messages.row)
				require.Same(t, wantErr, err, "diagnostics must not change the public sentinel")
				require.Equal(t, 1, calls, "no added lookup, retry or recovery")
				lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
				require.Len(t, lines, 1)
				var entry map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(lines[0]), &entry))
				require.Len(t, entry, 4)
				for _, key := range []string{"caller", "level", "msg", "time"} {
					require.Contains(t, entry, key)
				}
				var message string
				require.NoError(t, json.Unmarshal(entry["msg"], &message))
				require.Equal(t, "[web_proof] step="+step+" detail="+detail+" "+tc.flags+" ctx=none", message)
				for _, private := range []string{
					"SYNTHETIC_", "request_id", "private_identity", "user-a", "doc-b", "kb-b1",
				} {
					require.NotContains(t, lines[0], private)
				}
			}
		})
	}
}

func TestScopedStreamMissingClassifierIsDiagnosticOnly(t *testing.T) {
	h, ctx, _, messages, _, _, refs := scopedStreamFixture(t)
	messages.row.IsCompleted = true
	messages.row.ExecutionContext.KnowledgeEvidenceVerified = true
	messages.row.ExecutionContext.KnowledgeEvidence = refs
	calls := 0
	deps := access.WebScopedMessageDeps{
		Resolver: h.webWorkspaceAccess, KnowledgeBases: h.knowledgebaseService, Documents: h.knowledgeService,
		StreamProofNotFound: func(error) bool {
			calls++
			return true
		},
	}
	logs := captureMissingProofLog(t)
	_, _, err := access.AuthorizeScopedMessageStream(ctx, messages.row, deps)
	require.NoError(t, err)
	require.Zero(t, calls)
	require.Empty(t, logs.String())
	deps.Documents = missingProofDocuments{
		read: func(context.Context, string) (*types.Knowledge, error) {
			return nil, repository.ErrKnowledgeNotFound
		},
	}
	_, _, err = access.AuthorizeScopedMessage(ctx, messages.row, deps)
	require.Same(t, access.ErrForbidden, err)
	require.Zero(t, calls, "shared non-stream authorization must not run the diagnostic callback")
	require.Empty(t, logs.String())
}
