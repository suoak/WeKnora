package service

import (
	"context"
	"time"

	filestore "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/types"
)

// KnowledgeReparseCheck is not authorization to reparse or a recoverability
// guarantee. No source identifiers, paths, content or raw storage errors escape.
type KnowledgeReparseCheck struct {
	Protocol    string `json:"protocol"`
	Reference   string `json:"source_reference"`
	Existence   string `json:"source_existence"`
	Readability string `json:"source_readability"`
	Processing  string `json:"processing"`
	OldWork     string `json:"old_work"`
	Action      string `json:"action"`
}

func (s *knowledgeService) CheckKnowledgeReparse(ctx context.Context, id string) (*KnowledgeReparseCheck, error) {
	// Same persisted-tenant/KB Editor check as destructive operations. Do not
	// even resolve a storage provider before authorization and protocol checks.
	k, _, err := loadKnowledgeWrite(ctx, s.repo, s.kbService, id)
	if err != nil {
		return nil, err
	}
	if err = s.ValidateKnowledgeReparse(ctx, id); err != nil {
		return nil, err
	}
	out := &KnowledgeReparseCheck{
		Protocol: "ordinary", Reference: "unknown", Existence: "unknown",
		Readability: "unknown", Processing: "idle", OldWork: "unknown", Action: "check_only",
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
		return out, nil
	}
	out.Reference = "present"
	out.Existence = s.reparseSourceExistence(ctx, k)
	return out, nil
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
