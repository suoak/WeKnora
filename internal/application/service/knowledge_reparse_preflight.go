package service

import (
	"context"
	"fmt"

	apperrors "github.com/Tencent/WeKnora/internal/errors"
	"github.com/Tencent/WeKnora/internal/types"
)

// Keep this predicate aligned with the non-manual reparse dispatch. Admission
// must reject a missing source before removing any existing derived content.
func hasReparseSource(k *types.Knowledge) bool {
	return k != nil && (k.FilePath != "" || (k.Source != "" && (k.Type == "file_url" || k.Type == "url")))
}

// This constructs the same reader as the worker; it performs no parse and
// does not claim to prove future upstream availability or source permission.
func (s *knowledgeService) preflightReparseEngine(
	ctx context.Context, k *types.Knowledge, eff types.EffectiveProcessConfig,
) error {
	var fileType string
	isURL := false
	switch {
	case k.FilePath != "":
		fileType = getFileType(k.FileName)
	case k.Type == "file_url" && k.Source != "":
		fileType = k.FileType
	case k.Type == "url" && k.Source != "":
		isURL = true
	default:
		return apperrors.NewBadRequestError("Knowledge has no parseable content")
	}
	var uploadOverrides map[string]string
	if po, err := k.ProcessOverrides(); err == nil && po != nil {
		uploadOverrides = po.ParserEngineOverrides
	}
	overrides := MergeParserEngineOverrides(s.getParserEngineOverridesFromContext(ctx), uploadOverrides)
	applyParserRuleOverrides(overrides, eff.ChunkingConfig, fileType)
	engine := eff.ChunkingConfig.ResolveParserEngine(fileType)
	if isURL {
		engine = eff.ChunkingConfig.ResolveParserEngine("url")
	}
	if s.resolveDocReader(ctx, engine, fileType, isURL, overrides) == nil {
		return apperrors.NewBadRequestError(fmt.Sprintf(
			"Parser engine %q is not available; existing content is kept", engine))
	}
	return nil
}
