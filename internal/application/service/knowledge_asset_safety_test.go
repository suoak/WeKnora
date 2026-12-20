package service

import (
	"context"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/stretchr/testify/require"
)

type assetDeleteInspector struct {
	interfaces.TaskInspector
	ids []string
}

func (i *assetDeleteInspector) CancelTasksForKnowledge(_ context.Context, id string) (int, int, error) {
	i.ids = append(i.ids, id)
	return 1, 0, nil
}

func TestAssetDeleteCancelsEveryInFlightPhase(t *testing.T) {
	for _, status := range []string{
		types.ParseStatusPending, types.ParseStatusProcessing,
		types.ParseStatusFinalizing, types.ParseStatusCompleted, types.ParseStatusFailed,
	} {
		t.Run(status, func(t *testing.T) {
			f := newDocumentWriteFixture(t)
			require.NoError(t, f.db.Model(&types.Knowledge{}).
				Where("id = ?", "doc").Update("parse_status", status).Error)
			inspector := &assetDeleteInspector{}
			f.svc.taskInspector = inspector
			require.NoError(t, f.svc.DeleteKnowledge(f.ctx, "doc"))
			if status == types.ParseStatusCompleted || status == types.ParseStatusFailed {
				require.Empty(t, inspector.ids)
			} else {
				require.Equal(t, []string{"doc"}, inspector.ids)
			}
		})
	}
}

func TestAssetReparseMissingSourcePreservesPublishedState(t *testing.T) {
	h := newReparseHarness(t, types.ParseStatusFinalizing)
	h.repo.row.FilePath = ""
	h.repo.row.Source = "faq"
	h.repo.row.Type = types.KnowledgeTypeFAQ
	before := h.repo.row
	_, err := h.svc.ReparseKnowledge(h.ctx, before.ID, nil)
	require.ErrorContains(t, err, "no parseable content")
	require.Equal(t, before, h.repo.row)
	require.Empty(t, h.events)
	require.Empty(t, h.tasks.payloads)
}

func TestAssetReparseMissingEnginePreservesPublishedState(t *testing.T) {
	h := newReparseHarness(t, types.ParseStatusFinalizing)
	h.repo.row.FileName = "a.pdf"
	h.repo.row.FileType = "pdf"
	before := h.repo.row
	_, err := h.svc.ReparseKnowledge(h.ctx, before.ID, nil)
	require.ErrorContains(t, err, "not available")
	require.Equal(t, before, h.repo.row)
	require.Empty(t, h.events)
	require.Empty(t, h.tasks.payloads)
}
