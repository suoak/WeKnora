package service

import (
	"context"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	filestore "github.com/Tencent/WeKnora/internal/application/service/file"
	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
)

// KnowledgeReparseCheck is not authorization to reparse or a recoverability
// guarantee. No source identifiers, paths, content or raw storage errors escape.
type KnowledgeReparseCheck struct {
	Protocol    string                 `json:"protocol"`
	Reference   string                 `json:"source_reference"`
	Existence   string                 `json:"source_existence"`
	Readability string                 `json:"source_readability"`
	Processing  string                 `json:"processing"`
	OldWork     string                 `json:"old_work"`
	Action      string                 `json:"action"`
	Work        types.ReparseWorkCheck `json:"work"`
}

type reparseIdentityReader interface {
	GetKnowledgeReparseIdentity(context.Context, string) (*types.Knowledge, error)
}

// ValidateKnowledgeReparseCheck is specific to the read-only route. Even a
// protocol conflict discloses source classification and needs a document grant.
func (s *knowledgeService) ValidateKnowledgeReparseCheck(ctx context.Context, id string) error {
	_, _, err := s.authorizeReparseCheck(ctx, id)
	return err
}

func (s *knowledgeService) authorizeReparseCheck(
	ctx context.Context, id string,
) (*types.Knowledge, *access.DocumentReadGrant, error) {
	reader, ok := s.repo.(reparseIdentityReader)
	if !ok {
		return nil, nil, apperrors.NewServiceUnavailableError("Reparse identity unavailable")
	}
	rows, err := loadKnowledgeWriteBatchWith(ctx, s.kbService, []string{id}, func(
		ctx context.Context, _ uint64, ids []string,
	) ([]*types.Knowledge, error) {
		row, err := reader.GetKnowledgeReparseIdentity(ctx, ids[0])
		return []*types.Knowledge{row}, err
	})
	if err != nil {
		return nil, nil, apperrors.NewForbiddenError("Reparse check denied")
	}
	k := rows[0]
	var grant *access.DocumentReadGrant
	if s.DocumentACLReadEnabled() {
		grant, err = s.documentACL.reader.Authorize(ctx, k.KnowledgeBaseID, id, types.DocumentRead)
		if err != nil || grant == nil {
			return nil, nil, apperrors.NewForbiddenError("Reparse check denied")
		}
	}
	if err := s.ValidateKnowledgeReparse(ctx, id); err != nil {
		if grant != nil {
			if e := grant.RetainForOutput(ctx); e != nil {
				return nil, nil, apperrors.NewForbiddenError("Reparse check denied")
			}
			if e := access.CaptureNativeEnabledGrant(ctx, grant); e != nil {
				return nil, nil, apperrors.NewForbiddenError("Reparse check denied")
			}
		}
		return nil, nil, err
	}
	return k, grant, nil
}

func (s *knowledgeService) CheckKnowledgeReparse(ctx context.Context, id string) (*KnowledgeReparseCheck, error) {
	identity, grant, err := s.authorizeReparseCheck(ctx, id)
	if err != nil {
		return nil, err
	}
	reader, ok := s.repo.(interface {
		GetKnowledgeReparseMetadata(context.Context, uint64, string) (*types.Knowledge, error)
	})
	if !ok {
		return nil, apperrors.NewServiceUnavailableError("Reparse check unavailable")
	}
	k, err := reader.GetKnowledgeReparseMetadata(ctx, identity.TenantID, id)
	if err != nil || k == nil || k.ID != id || k.TenantID != identity.TenantID ||
		k.KnowledgeBaseID != identity.KnowledgeBaseID {
		return nil, apperrors.NewForbiddenError("Reparse check denied")
	}
	if err := access.RejectMovingKnowledge(k); err != nil {
		return nil, err
	}
	out := &KnowledgeReparseCheck{
		Protocol: "ordinary", Reference: "unknown", Existence: "unknown",
		Readability: "unknown", Processing: "idle", OldWork: "unknown", Action: "check_only",
	}
	out.Work = types.ReparseWorkCheck{
		Normal: "unknown", Source: "unknown", Generation: "unknown", Settlement: "unknown",
	}
	if work, ok := s.repo.(interface {
		CheckReparseWork(context.Context, *types.Knowledge) (*types.ReparseWorkCheck, error)
	}); ok {
		observed, err := work.CheckReparseWork(ctx, k)
		if errors.Is(err, types.ErrReparseCleanupReview) {
			return nil, apperrors.NewServiceUnavailableError("Reparse check unavailable")
		}
		if err == nil && observed != nil {
			out.Work.Normal = reparseCheckEnum(observed.Normal, "not_observed", "fail_zero", "fail_nonzero", "review")
			out.Work.Source = reparseCheckEnum(observed.Source, "not_observed", "blocked", "review")
			out.Work.Generation = reparseCheckEnum(observed.Generation, "quiescent", "active", "review")
			out.Work.Settlement = reparseCheckEnum(observed.Settlement, "not_observed", "retained", "uncertain")
		}
	}
	if k.ParseStatus == types.ParseStatusFinalizing {
		out.Processing = "finalizing"
		out.OldWork = "possible"
	} else if isInFlightParseStatus(k.ParseStatus) {
		out.Processing = "in_flight"
		out.OldWork = "possible"
	}
	if k.FilePath == "" {
		if k.Type == "file" {
			out.Reference = "missing"
		} else {
			out.Reference = "unsupported"
		}
	} else {
		out.Reference = "present"
		out.Existence = s.reparseSourceExistence(ctx, k)
	}
	if grant != nil {
		if err := grant.Revalidate(ctx); err != nil {
			return nil, err
		}
		if err := grant.RetainForOutput(ctx); err != nil {
			return nil, err
		}
		if err := access.CaptureNativeEnabledGrant(ctx, grant); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func reparseCheckEnum(value string, allowed ...string) string {
	for _, item := range allowed {
		if value == item {
			return value
		}
	}
	return "unknown"
}

func (s *knowledgeService) reparseSourceExistence(ctx context.Context, k *types.Knowledge) string {
	bounded, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	// A concrete production resolver reads the current tenant-owned backend;
	// it never constructs a provider. Do not fall back if that proof fails.
	if resolver, ok := s.storageResolver.(*StorageBackendService); ok {
		return resolver.checkReparseSourceMetadata(bounded, s.resourceCatalog, k)
	}
	return filestore.CheckBoundLocalMetadata(bounded, s.fileSvc, k.FilePath, k.TenantID, k.ID)
}
