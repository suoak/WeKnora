package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"sync"

	"golang.org/x/sync/singleflight"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/service/retriever"
	"github.com/Tencent/WeKnora/internal/perftrace"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

type (
	portalQueryEmbeddingKey struct{}
	portalQueryEmbeddings   struct {
		group   singleflight.Group
		mu      sync.Mutex
		vectors map[string][]float32
	}
)

func withPortalQueryEmbeddings(ctx context.Context) context.Context {
	return context.WithValue(ctx, portalQueryEmbeddingKey{}, &portalQueryEmbeddings{vectors: map[string][]float32{}})
}

func (c *portalQueryEmbeddings) embed(
	ctx context.Context,
	key string,
	embed func(context.Context) ([]float32, error),
) ([]float32, error) {
	call := c.group.DoChan(key, func() (any, error) {
		c.mu.Lock()
		v, ok := c.vectors[key]
		c.mu.Unlock()
		if ok {
			return v, nil
		}
		bounded, cancel := context.WithTimeout(ctx, portalSearchModeTimeout)
		defer cancel()
		v, err := embed(bounded)
		if err == nil {
			c.mu.Lock()
			c.vectors[key] = append([]float32(nil), v...)
			c.mu.Unlock()
		}
		return v, err
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-call:
		if r.Err != nil {
			return nil, r.Err
		}
		return append([]float32(nil), r.Val.([]float32)...), nil
	}
}

// BindPortalMCPAdapters uses the application's actual model and store registries.
// It does not enable a server or approve any KB. There is no fallback to an
// arbitrary model/store when the target's owner, binding or dimension changes.
func BindPortalMCPAdapters(
	s *PortalMCPKnowledge,
	kbs interfaces.KnowledgeBaseRepository,
	tenants interfaces.TenantRepository,
	models interfaces.ModelService,
	registry interfaces.RetrieveEngineRegistry,
	ownership retriever.TenantStoreOwnership,
) {
	load := func(ctx context.Context, d access.PortalKBDescriptor) (*types.KnowledgeBase, error) {
		if kbs == nil {
			return nil, access.ErrForbidden
		}
		kb, err := kbs.GetKnowledgeBaseByID(ctx, d.ID)
		if err != nil || kb == nil || kb.TenantID != d.TenantID || kb.EmbeddingModelID != d.EmbeddingModelID ||
			kb.DeletedAt.Valid ||
			kb.IsTemporary {
			return nil, access.ErrForbidden
		}
		return kb, nil
	}
	bindPortalRetrievalAdapters(s, tenants, models, registry, ownership, load)
}

// Credential admission stays in each caller. This helper shares only the
// existing registry, ownership, model-identity and embedding implementation.
func bindPortalRetrievalAdapters(s *PortalMCPKnowledge, tenants interfaces.TenantRepository,
	models interfaces.ModelService, registry interfaces.RetrieveEngineRegistry,
	ownership retriever.TenantStoreOwnership,
	load func(context.Context, access.PortalKBDescriptor) (*types.KnowledgeBase, error),
) {
	s.SearchCapabilities = func(ctx context.Context, d access.PortalKBDescriptor) ([]string, error) {
		kb, err := load(ctx, d)
		if err != nil {
			return nil, err
		}
		strategy := kb.IndexingStrategy
		if kb.IndexingStrategy.IsZero() && d.IndexingStrategy == nil {
			// GORM does not invoke Scanner for SQL NULL. Preserve the documented
			// legacy default, while retaining explicit all-disabled configurations.
			strategy = types.DefaultIndexingStrategy()
		}
		return (access.PortalKBDescriptor{Type: kb.Type, IndexingStrategy: &strategy}).SearchCapabilities(), nil
	}
	s.Engine = func(ctx context.Context, d access.PortalKBDescriptor) (access.DocumentRetriever, error) {
		kb, err := load(ctx, d)
		if err != nil || registry == nil || tenants == nil {
			return nil, access.ErrForbidden
		}
		var engine interfaces.RetrieveEngineService
		if kb.VectorStoreID != nil && *kb.VectorStoreID != "" {
			if ownership == nil {
				return nil, access.ErrForbidden
			}
			ok, e := ownership.StoreOwnedBy(ctx, *kb.VectorStoreID, d.TenantID)
			if e != nil || !ok {
				return nil, access.ErrForbidden
			}
			engine, err = registry.GetOrLoadByStoreID(ctx, d.TenantID, *kb.VectorStoreID)
		} else {
			tenant, e := tenants.GetTenantByID(ctx, d.TenantID)
			if e != nil || tenant == nil || tenant.Status != "active" || tenant.DeletedAt.Valid {
				return nil, access.ErrForbidden
			}
			engines := tenant.GetEffectiveEngines()
			if len(engines) == 0 {
				return nil, access.ErrForbidden
			}
			for _, e := range engines {
				if e.RetrieverEngineType != types.PostgresRetrieverEngineType {
					return nil, access.ErrForbidden
				}
			}
			engine, err = registry.GetRetrieveEngineService(types.PostgresRetrieverEngineType)
		}
		if err != nil || engine == nil || engine.EngineType() != types.PostgresRetrieverEngineType {
			return nil, access.ErrForbidden
		}
		return engine, nil
	}
	s.Embed = func(ctx context.Context, d access.PortalKBDescriptor, query string) ([]float32, error) {
		if _, err := load(ctx, d); err != nil || models == nil {
			return nil, access.ErrForbidden
		}
		owner := types.WithExecutionTenant(ctx, d.TenantID)
		model, err := models.GetModelByID(owner, d.EmbeddingModelID)
		if err != nil || model == nil || model.ID != d.EmbeddingModelID ||
			(model.TenantID != d.TenantID && !model.IsBuiltin) ||
			model.Type != types.ModelTypeEmbedding || model.Status != types.ModelStatusActive {
			return nil, access.ErrForbidden
		}
		dimension := model.Parameters.EmbeddingParameters.Dimension
		if dimension <= 0 || dimension > 4096 {
			return nil, access.ErrForbidden
		}
		embedder, err := models.GetEmbeddingModelForTenant(owner, d.EmbeddingModelID, d.TenantID)
		if err != nil {
			return nil, err
		}
		embed := func(callCtx context.Context) ([]float32, error) {
			done := perftrace.Measure(callCtx, perftrace.Embedding)
			vector, err := embedder.Embed(types.WithEmbedQuery(types.WithExecutionTenant(callCtx, d.TenantID)), query)
			done()
			if err != nil {
				return nil, err
			}
			if len(vector) != dimension {
				return nil, access.ErrForbidden
			}
			for _, x := range vector {
				if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
					return nil, access.ErrForbidden
				}
			}
			return vector, nil
		}
		if cache, ok := ctx.Value(portalQueryEmbeddingKey{}).(*portalQueryEmbeddings); ok {
			// Full persisted model identity includes endpoint, provider, credentials,
			// dimensions and version. Never share by display/model name alone.
			identity, err := json.Marshal(model)
			if err != nil {
				return nil, err
			}
			key := fmt.Sprintf("%x:%d:%s", sha256.Sum256(identity), dimension, query)
			return cache.embed(ctx, key, embed)
		}
		return embed(ctx)
	}
}
