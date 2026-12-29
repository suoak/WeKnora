package repository

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository/webbody"
	gitlab "github.com/Tencent/WeKnora/internal/infrastructure/gitlabauth"
	"github.com/Tencent/WeKnora/internal/types"
)

type webBodyBatchAuthorizationKey struct{}

type webBodyBatchAuthorization struct {
	store   *EnterpriseAccessRepository
	target  *access.WebTextTarget
	entries map[string]string
}

// WebPendingWikiBodyBatch lives inside one search/preview only. Source checks
// use the existing native verifier's bounded HEAD concurrency once per source,
// before body reads and in each output validation phase (including both sides
// of optional metadata I/O). Every document still reloads its exact
// DB/source/config/version fence at both ends.
type WebPendingWikiBodyBatch struct {
	store   *EnterpriseAccessRepository
	target  *access.WebTextTarget
	initial *webBodyBatchAuthorization
	mu      sync.Mutex
	outputs map[string]bool
}

type webBodyOutputProofKey struct{}

type webBodyOutputProof struct {
	mu     sync.Mutex
	checks map[*WebPendingWikiBodyBatch]*webBodyOutputCheck
}

type webBodyOutputCheck struct {
	once   sync.Once
	result *webBodyBatchAuthorization
}

// WithFreshWebPendingWikiBodyProof starts one output validation phase. All hits
// in that phase share a bounded source batch; later I/O phases must start a new
// proof so an earlier live HEAD never becomes authority for later output.
func WithFreshWebPendingWikiBodyProof(ctx context.Context) context.Context {
	return context.WithValue(ctx, webBodyOutputProofKey{}, &webBodyOutputProof{
		checks: map[*WebPendingWikiBodyBatch]*webBodyOutputCheck{},
	})
}

func (p *webBodyOutputProof) authorize(b *WebPendingWikiBodyBatch,
	load func() *webBodyBatchAuthorization,
) *webBodyBatchAuthorization {
	p.mu.Lock()
	check := p.checks[b]
	if check == nil {
		check = &webBodyOutputCheck{}
		p.checks[b] = check
	}
	p.mu.Unlock()
	check.once.Do(func() { check.result = load() })
	return check.result
}

// PrepareWebPendingWikiBodyBatch captures the initial authority for a bounded document batch.
func (r *EnterpriseAccessRepository) PrepareWebPendingWikiBodyBatch(ctx context.Context,
	target *access.WebTextTarget, ids []string,
) *WebPendingWikiBodyBatch {
	return &WebPendingWikiBodyBatch{
		store: r, target: target,
		initial: r.authorizeWebGitLabBodyBatch(ctx, target, ids), outputs: map[string]bool{},
	}
}

// Fence checks a document against the batch's initial authority.
func (b *WebPendingWikiBodyBatch) Fence(ctx context.Context, id string) (string, error) {
	return b.store.WebMemberPendingWikiBodyFence(
		context.WithValue(ctx, webBodyBatchAuthorizationKey{}, b.initial), b.target, id,
	)
}

// RetainForOutput includes a document in the final authority check.
func (b *WebPendingWikiBodyBatch) RetainForOutput(id string) {
	b.mu.Lock()
	b.outputs[id] = true
	b.mu.Unlock()
}

// Revalidate checks fresh authority before a retained document is returned.
func (b *WebPendingWikiBodyBatch) Revalidate(ctx context.Context, id string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	load := func() *webBodyBatchAuthorization {
		b.mu.Lock()
		ids := make([]string, 0, len(b.outputs))
		for id := range b.outputs {
			ids = append(ids, id)
		}
		b.mu.Unlock()
		return b.store.authorizeWebGitLabBodyBatch(ctx, b.target, ids)
	}
	var final *webBodyBatchAuthorization
	if phase, ok := ctx.Value(webBodyOutputProofKey{}).(*webBodyOutputProof); ok {
		final = phase.authorize(b, load)
	} else {
		// Unscoped callers get fresh authority, never a batch-lifetime cache.
		final = load()
	}
	return b.store.WebMemberPendingWikiBodyFence(
		context.WithValue(ctx, webBodyBatchAuthorizationKey{}, final), b.target, id,
	)
}

func (r *EnterpriseAccessRepository) authorizeWebGitLabBodyBatch(ctx context.Context,
	target *access.WebTextTarget, ids []string,
) *webBodyBatchAuthorization {
	result := &webBodyBatchAuthorization{store: r, target: target, entries: map[string]string{}}
	if r == nil || r.db == nil || r.db.Name() != "postgres" || target == nil || len(ids) == 0 || len(ids) > 256 {
		return result
	}
	read, err := target.Context(access.WithoutPortalSnapshotReads(ctx))
	if err != nil || !access.WebMemberTextRead(read) {
		return result
	}
	d := target.Descriptor()
	var docs []webPendingBodySource
	if err := r.db.WithContext(read).Raw(`SELECT k.id,k.channel,k.metadata,k.file_hash FROM knowledges k
 WHERE k.tenant_id=? AND k.knowledge_base_id=? AND k.id IN ? AND `+
		webbody.PendingGitLabWikiPredicate("k"), d.TenantID, d.ID, ids).Scan(&docs).Error; err != nil {
		return result
	}
	type sourceGroup struct {
		config  *types.DataSourceConfig
		targets []gitlab.ReadTarget
		entries map[string]string
	}
	groups := map[string]*sourceGroup{}
	for i := range docs {
		doc := &docs[i]
		if err := target.CheckDocumentID(read, doc.ID); err != nil {
			continue
		}
		config, binding, fence, err := r.loadWebGitLabBodySource(read, target, doc)
		if err != nil {
			continue
		}
		var metadata map[string]string
		if json.Unmarshal(doc.Metadata, &metadata) != nil {
			continue
		}
		key := metadata["datasource_id"] + ":" + wikiDigest(config)
		group := groups[key]
		if group == nil {
			group = &sourceGroup{config: config, entries: map[string]string{}}
			groups[key] = group
		}
		group.targets = append(group.targets, binding)
		group.entries[doc.ID] = fence
	}
	for _, group := range groups {
		// VerifyReadAccess batches identity/project checks and bounds file HEADs
		// to eight concurrent requests. Never perform one serial HEAD per hit.
		if err := gitlab.VerifyReadAccess(read, group.config, group.targets); err != nil {
			continue
		}
		for id, fence := range group.entries {
			result.entries[id] = fence
		}
	}
	return result
}
