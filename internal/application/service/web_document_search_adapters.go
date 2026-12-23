package service

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

type webDocumentAdapters struct {
	workspaces *access.WebWorkspaceAccessResolver
	public     *access.WebPortalPublicResolver
	store      *repository.EnterpriseAccessRepository
	kbs        interfaces.KnowledgeBaseService
	knowledge  interfaces.KnowledgeService
	rows       interfaces.KnowledgeRepository
	chunks     interfaces.ChunkRepository
	shares     interfaces.KBShareService
	tenants    interfaces.TenantRepository
	models     interfaces.ModelService
	registry   interfaces.RetrieveEngineRegistry
	ownership  retriever.TenantStoreOwnership
}

func (a *webDocumentAdapters) engine(_ context.Context, target *access.WebTextTarget,
	initial *repository.WebRetrievalConfig,
) (*PortalMCPKnowledge, error) {
	adapters := &PortalMCPKnowledge{}
	load := func(current context.Context, d access.PortalKBDescriptor) (*types.KnowledgeBase, error) {
		config, err := a.store.LoadWebRetrievalConfig(current, target)
		if err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(config, initial) || config.ID != d.ID || config.TenantID != d.TenantID {
			return nil, access.ErrForbidden
		}
		return &types.KnowledgeBase{
			ID: config.ID, TenantID: config.TenantID, Type: config.Type,
			EmbeddingModelID: config.EmbeddingModelID, IndexingStrategy: config.IndexingStrategy,
			VectorStoreID: config.VectorStoreID,
		}, nil
	}
	bindPortalRetrievalAdapters(adapters, a.tenants, a.models, a.registry, a.ownership, load)
	return adapters, nil
}

func (a *webDocumentAdapters) readContext(ctx context.Context, target *access.WebTextTarget,
	id string,
) (context.Context, error) {
	ctx, finishParsed := beginWebSearchStage(ctx, "parsed_read")
	defer finishParsed()
	read, err := target.ParsedDocumentContext(ctx, id)
	if err != nil {
		return nil, err
	}
	if exact, ok := a.knowledge.(interface {
		ExactPublishedReadContext(context.Context, string) (context.Context, bool, error)
	}); ok {
		read, _, err = exact.ExactPublishedReadContext(read, id)
	}
	return read, err
}

func (a *webDocumentAdapters) document(ctx context.Context, target *access.WebTextTarget,
	id string,
) (*types.Knowledge, context.Context, error) {
	read, err := a.readContext(ctx, target, id)
	if err != nil {
		return nil, nil, err
	}
	d := target.Descriptor()
	row, err := a.rows.GetKnowledgeByID(read, d.TenantID, id)
	if err != nil {
		return nil, nil, err
	}
	if err = target.CheckDocument(read, row); err != nil {
		return nil, nil, err
	}
	if _, err = types.CheckExactPublishedDocumentRead(read); err != nil {
		return nil, nil, err
	}
	return row, read, nil
}

func webDocumentProjection(d access.PortalKBDescriptor, row *types.Knowledge) (WebDocumentHit, error) {
	hit := WebDocumentHit{DocumentID: row.ID, TenantID: d.TenantID, KBID: d.ID, Match: "filename"}
	var err error
	title := row.Title
	if title == "" {
		title = row.FileName
	}
	values := []struct {
		input  string
		output *string
	}{
		{title, &hit.Title}, {d.Name, &hit.KBName}, {d.SpaceName, &hit.Workspace}, {row.FolderPath, &hit.Folder},
	}
	for _, value := range values {
		*value.output, err = access.SanitizePortalOutputText(value.input)
		if err != nil {
			return WebDocumentHit{}, err
		}
	}
	return hit, nil
}

func webDocumentSnippet(text, query string) (string, bool, error) {
	if !utf8.ValidString(text) {
		return "", false, access.ErrForbidden
	}
	safe, err := access.SanitizePortalOutputText(text)
	if err != nil {
		return "", false, err
	}
	runes := []rune(safe)
	if len(runes) <= 600 {
		return safe, safe != text, nil
	}
	// Offsets describe the original chunk, never invented line positions.
	// Keep exact bytes in the selected contiguous Unicode text span.
	start := 0
	// Compare lowercased runes, retaining indices into the original rune slice.
	// Unicode case mapping may change UTF8 byte width, so byte indices from a
	// lowercased string cannot index the original text.
	folded := strings.ToLower(safe)
	if query != "" {
		if index := strings.Index(folded, strings.ToLower(query)); index >= 0 {
			start = max(0, utf8.RuneCountInString(folded[:index])-120)
		}
	}
	end := min(start+600, len(runes))
	return string(runes[start:end]), safe != text, nil
}

func (a *webDocumentAdapters) hit(_ context.Context, target *access.WebTextTarget,
	config *repository.WebRetrievalConfig, row *types.Knowledge, chunk *types.Chunk, query string,
	proofs ...func(context.Context) error,
) (WebDocumentHit, error) {
	hit, err := webDocumentProjection(target.Descriptor(), row)
	if err != nil {
		return WebDocumentHit{}, err
	}
	stamp := row.UpdatedAt
	if chunk != nil {
		if chunk.KnowledgeID != row.ID || chunk.KnowledgeBaseID != row.KnowledgeBaseID ||
			chunk.TenantID != row.TenantID || chunk.DeletedAt.Valid || !chunk.IsEnabled ||
			chunk.ChunkType != types.ChunkTypeText {
			return WebDocumentHit{}, access.ErrForbidden
		}
		hit.Snippet, hit.Redacted, err = webDocumentSnippet(chunk.Content, query)
		if err != nil {
			return WebDocumentHit{}, err
		}
		hit.ChunkID = chunk.ID
		hit.SourceLocators = portalSourceLocators(chunk.SourceLocators)
		if chunk.EndAt > chunk.StartAt && chunk.StartAt >= 0 {
			start, end := chunk.StartAt, chunk.EndAt
			hit.StartAt = &start
			hit.EndAt = &end
		}
		hit.Match = "body"
		hit.score = 1
	}
	id := row.ID
	hit.clockKey = types.DocumentContentClockKey{
		KnowledgeID: row.ID, KnowledgeBaseID: row.KnowledgeBaseID, TenantID: row.TenantID,
	}
	hit.validate = func(current context.Context) error {
		current, finishHit := beginWebSearchStage(current, "hit_validation")
		defer finishHit()
		fresh, read, err := a.document(current, target, id)
		if err != nil {
			return err
		}
		if !fresh.UpdatedAt.Equal(stamp) {
			return access.ErrForbidden
		}
		actual, err := a.store.LoadWebRetrievalConfig(current, target)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(actual, config) {
			return access.ErrForbidden
		}
		for _, proof := range proofs {
			if proof != nil {
				if err = proof(current); err != nil {
					return err
				}
			}
		}
		if chunk != nil {
			now, err := a.chunks.GetChunkByID(read, row.TenantID, chunk.ID)
			if err != nil {
				return err
			}
			if now == nil || now.Content != chunk.Content || now.KnowledgeID != id ||
				now.KnowledgeBaseID != row.KnowledgeBaseID || now.TenantID != row.TenantID ||
				now.DeletedAt.Valid || !now.IsEnabled || now.ChunkType != types.ChunkTypeText {
				return access.ErrForbidden
			}
		}
		_, err = types.CheckExactPublishedDocumentRead(read)
		return err
	}
	return hit, nil
}

func (a *webDocumentAdapters) modelReadProof(
	ctx context.Context,
	d access.PortalKBDescriptor,
) (func(context.Context) error, error) {
	load := func(current context.Context) ([]byte, error) {
		if a.models == nil {
			return nil, access.ErrForbidden
		}
		model, err := a.models.GetModelByID(types.WithExecutionTenant(current, d.TenantID), d.EmbeddingModelID)
		if err != nil {
			return nil, err
		}
		if model == nil || model.ID != d.EmbeddingModelID || model.Type != types.ModelTypeEmbedding ||
			model.Status != types.ModelStatusActive || model.TenantID != d.TenantID && !model.IsBuiltin {
			return nil, access.ErrForbidden
		}
		return json.Marshal(model)
	}
	initial, err := load(ctx)
	if err != nil {
		return nil, err
	}
	return func(current context.Context) error {
		fresh, err := load(current)
		if err != nil {
			return err
		}
		if !bytes.Equal(initial, fresh) {
			return access.ErrForbidden
		}
		return nil
	}, nil
}
