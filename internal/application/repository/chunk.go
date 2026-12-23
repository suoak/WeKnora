package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/common"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrChunkRevisionConflict = errors.New("chunk revision conflict")

// ErrChunkNotFound is returned when a chunk lookup finds no row. A typed
// sentinel (matching the ErrXNotFound convention used by the other repos)
// so callers can errors.Is it safely through wrapping — replacing the
// previous bare errors.New("chunk not found") that forced fragile
// string-equality matching in the service layer.
var ErrChunkNotFound = errors.New("chunk not found")

// chunkRepository implements the ChunkRepository interface
type chunkRepository struct {
	db *gorm.DB
}

// NewChunkRepository creates a new chunk repository
func NewChunkRepository(db *gorm.DB) interfaces.ChunkRepository {
	return &chunkRepository{db: db}
}

// createChunksBatchSize is the number of rows per INSERT statement. Chunk rows
// carry long text columns, so the batch is kept well below the bind-parameter
// limits of the supported drivers while still amortizing round trips.
const createChunksBatchSize = 500

// updateChunksBatchSize bounds the rows per batch UPDATE so the bind-parameter
// count (6 per row) stays far below the PostgreSQL limit of 65535.
const updateChunksBatchSize = 1000

// updateByIDsBatchSize bounds the IN list for UPDATE ... WHERE id IN (...).
const updateByIDsBatchSize = 5000

// CreateChunks creates multiple chunks in batches inside a single transaction.
//
// SourceContent is intentionally left empty on create. It records the parser
// output only once a user edits the chunk (see chunkService.UpdateDocumentChunk,
// which backfills it from Content on the first edit). Writing a copy of Content
// for every chunk doubled the insert volume and the TOAST footprint for no
// benefit.
func (r *chunkRepository) CreateChunks(ctx context.Context, chunks []*types.Chunk) error {
	if len(chunks) == 0 {
		return nil
	}
	write := func(db *gorm.DB) error {
		return withAssetChunkInputs(ctx, db, chunks, func(tx *gorm.DB, admitted []*types.Chunk) error {
			return (&chunkRepository{db: tx}).createChunksAdmitted(ctx, admitted)
		})
	}
	if tenant, knowledge, kb, exact := types.ExactDocumentIdentity(ctx); exact {
		for _, chunk := range chunks {
			if chunk == nil || chunk.TenantID != tenant || chunk.KnowledgeID != knowledge ||
				chunk.KnowledgeBaseID != kb {
				return types.ErrExactDocumentScope
			}
		}
		return types.WithExactDocumentWrite(ctx, r.db, tenant, knowledge, kb, write)
	}
	return write(r.db)
}

func withAssetChunkInputs(ctx context.Context, db *gorm.DB, chunks []*types.Chunk,
	write func(*gorm.DB, []*types.Chunk) error,
) error {
	if len(chunks) == 0 {
		return nil
	}
	ids := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		if chunk == nil {
			return types.ErrAssetTaskSuperseded
		}
		ids = append(ids, chunk.KnowledgeID)
	}
	return types.WithAssetTaskRows(ctx, db, "knowledges", "id", ids, func(tx *gorm.DB, allowed []string) error {
		permitted := map[string]bool{}
		for _, id := range allowed {
			permitted[id] = true
		}
		var admitted []*types.Chunk
		for _, chunk := range chunks {
			if !permitted[chunk.KnowledgeID] {
				continue
			}
			if types.AssetLifecycleGuardsEnabled(tx) {
				var parent struct {
					TenantID        uint64
					KnowledgeBaseID string
				}
				if err := tx.Raw("SELECT tenant_id,knowledge_base_id FROM knowledges WHERE id=?", chunk.KnowledgeID).
					Scan(&parent).Error; err != nil {
					return err
				}
				if parent.TenantID != chunk.TenantID || parent.KnowledgeBaseID != chunk.KnowledgeBaseID {
					return types.ErrAssetTaskSuperseded
				}
				var owner struct {
					TenantID    uint64
					KnowledgeID string
				}
				if err := tx.Raw("SELECT tenant_id,knowledge_id FROM chunks WHERE id=?", chunk.ID).
					Scan(&owner).Error; err != nil {
					return err
				}
				if owner.KnowledgeID != "" &&
					(owner.TenantID != chunk.TenantID || owner.KnowledgeID != chunk.KnowledgeID) {
					return types.ErrAssetTaskSuperseded
				}
			}
			admitted = append(admitted, chunk)
		}
		if len(admitted) == 0 {
			return nil
		}
		return write(tx, admitted)
	})
}

func (r *chunkRepository) createChunksAdmitted(ctx context.Context, chunks []*types.Chunk) error {
	if len(chunks) == 0 {
		return nil
	}
	for _, chunk := range chunks {
		chunk.Content = common.CleanInvalidUTF8(chunk.Content)
		chunk.ContextHeader = common.CleanInvalidUTF8(chunk.ContextHeader)
		if chunk.SourceContent != "" {
			chunk.SourceContent = common.CleanInvalidUTF8(chunk.SourceContent)
		}
		if chunk.IndexStatus == "" {
			chunk.IndexStatus = "ready"
		}
	}

	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		stored := chunks
		if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
			stored = make([]*types.Chunk, len(chunks))
			for _, chunk := range chunks {
				if _, err := types.CheckExactDocumentCommit(
					tx, chunk.TenantID, chunk.KnowledgeID, chunk.KnowledgeBaseID,
				); err != nil {
					return err
				}
			}
			for i, chunk := range chunks {
				stagedChunk := *chunk
				stagedChunk.IsEnabled = false
				stored[i] = &stagedChunk
			}
		}
		// SQLite doesn't support autoIncrement on non-PK columns, so SeqIDs are
		// pre-assigned from MAX(seq_id). Doing it inside the write transaction
		// keeps the read and the insert on the same connection.
		// PostgreSQL uses a DB sequence — skip to avoid duplicate key races.
		if tx.Name() == "sqlite" {
			if err := types.AssignChunkSeqIDs(tx, chunks); err != nil {
				return fmt.Errorf("failed to assign chunk seq_ids: %w", err)
			}
		}

		// Select("*") retains all writable columns. GORM still applies model
		// defaults; scoped staging visibility is enforced below before commit.
		// SeqID=0 is skipped by GORM automatically (autoIncrement tag).
		if err := tx.Select("*").CreateInBatches(stored, createChunksBatchSize).Error; err != nil {
			return err
		}
		if tenant, knowledge, kb, scoped := types.ExactDocumentIdentity(ctx); scoped {
			// GORM's bool default:true is applied even with Select("*").
			// Set staging visibility in the SAME transaction, before any row
			// can become visible. Keep the normal model/defaults unchanged.
			ids := make([]string, 0, len(stored))
			for _, chunk := range stored {
				ids = append(ids, chunk.ID)
				chunk.IsEnabled = false
			}
			result := tx.Table("chunks").
				Where("id IN ? AND tenant_id=? AND knowledge_id=? AND knowledge_base_id=?",
					ids, tenant, knowledge, kb).
				Update("is_enabled", false)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != int64(len(stored)) {
				return types.ErrExactDocumentScope
			}
		}
		for i, chunk := range stored {
			enabled := chunks[i].IsEnabled
			*chunks[i] = *chunk
			chunks[i].IsEnabled = enabled
		}
		if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
			for _, chunk := range chunks {
				if _, err := types.CheckExactDocumentCommit(
					tx, chunk.TenantID, chunk.KnowledgeID, chunk.KnowledgeBaseID,
				); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// GetChunkByID retrieves a chunk by its ID and tenant ID
func (r *chunkRepository) GetChunkByID(
	ctx context.Context,
	tenantID uint64,
	id string,
) (*types.Chunk, error) {
	var chunk types.Chunk
	query := r.db.WithContext(ctx).Where("tenant_id = ? AND id = ?", tenantID, id)
	if tenant, knowledge, kb, exact := types.ExactDocumentIdentity(ctx); exact {
		if tenantID != tenant {
			return nil, types.ErrExactDocumentScope
		}
		query = query.Where("knowledge_id=? AND knowledge_base_id=?", knowledge, kb)
	}
	if err := query.First(&chunk).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrChunkNotFound
		}
		return nil, err
	}
	return &chunk, nil
}

// GetChunkByIDOnly retrieves a chunk by ID without tenant filter (for permission resolution).
func (r *chunkRepository) GetChunkByIDOnly(ctx context.Context, id string) (*types.Chunk, error) {
	var chunk types.Chunk
	if err := r.db.WithContext(ctx).Where("id = ?", id).First(&chunk).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrChunkNotFound
		}
		return nil, err
	}
	return &chunk, nil
}

// GetChunkBySeqID retrieves a chunk by its seq_id and tenant ID
func (r *chunkRepository) GetChunkBySeqID(
	ctx context.Context,
	tenantID uint64,
	seqID int64,
) (*types.Chunk, error) {
	var chunk types.Chunk
	if err := r.db.WithContext(ctx).Where("tenant_id = ? AND seq_id = ?", tenantID, seqID).First(&chunk).
		Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrChunkNotFound
		}
		return nil, err
	}
	return &chunk, nil
}

// ListChunksByID retrieves multiple chunks by their IDs
func (r *chunkRepository) ListChunksByID(
	ctx context.Context, tenantID uint64, ids []string,
) ([]*types.Chunk, error) {
	if tenant, _, _, exact, err := types.ParsedPublicationReadTarget(ctx); exact {
		if err != nil {
			return nil, err
		}
		if tenantID != tenant {
			return nil, types.ErrExactDocumentScope
		}
		return r.listExactPublishedChunks(ctx, ids)
	}
	if tenant, knowledge, kb, worker := types.ExactDocumentIdentity(ctx); worker {
		if tenantID != tenant {
			return nil, types.ErrExactDocumentScope
		}
		return r.listExactWorkerChunks(ctx, tenant, knowledge, kb, ids)
	}
	var chunks []*types.Chunk
	if err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND id IN ?", tenantID, ids).
		Find(&chunks).Error; err != nil {
		return nil, err
	}
	return chunks, nil
}

// ListChunksByIDOnly retrieves multiple chunks by their IDs without tenant filter (for shared KB resolution).
func (r *chunkRepository) ListChunksByIDOnly(ctx context.Context, ids []string) ([]*types.Chunk, error) {
	if _, _, _, exact, err := types.ParsedPublicationReadTarget(ctx); exact {
		if err != nil {
			return nil, err
		}
		return r.listExactPublishedChunks(ctx, ids)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var chunks []*types.Chunk
	query := r.db.WithContext(ctx).Where("id IN ?", ids)
	if scope, strict, err := access.WebKnowledgeReadScopeFromContext(ctx); strict {
		if err != nil {
			return nil, err
		}
		branches := r.db.WithContext(ctx).Where("1=0")
		for _, kb := range scope.KnowledgeBaseIDs() {
			tenant := scope.KnowledgeBaseTenant(kb)
			selection, err := scope.Documents(ctx, kb, tenant)
			if err != nil {
				return nil, err
			}
			if selection.Mode == access.WebDocumentsNone {
				continue
			}
			branch := r.db.Where("tenant_id=? AND knowledge_base_id=?", tenant, kb)
			if selection.Mode == access.WebDocumentsSelected {
				branch = branch.Where("knowledge_id IN ?", selection.IDs)
			}
			branches = branches.Or(branch)
		}
		liveDocuments := r.db.Model(&types.Knowledge{}).Select("id").
			Where("knowledges.tenant_id=chunks.tenant_id AND knowledges.knowledge_base_id=chunks.knowledge_base_id").
			Where("parse_status <> ? AND (enable_status IS NULL OR enable_status <> ?)",
				types.ParseStatusDeleting, "disabled")
		query = query.Where(branches).Where("is_enabled=? AND knowledge_id IN (?)", true, liveDocuments)
		if err := query.Find(&chunks).Error; err != nil {
			return nil, err
		}
		for _, chunk := range chunks {
			if err := scope.CheckSourceDocuments(ctx, chunk.KnowledgeBaseID, []string{chunk.KnowledgeID}); err != nil {
				return nil, err
			}
		}
		if err := scope.ValidateOutput(ctx); err != nil {
			return nil, err
		}
		return chunks, nil
	}
	if err := query.Find(&chunks).Error; err != nil {
		return nil, err
	}
	return chunks, nil
}

// Batch source checks bracket this SQL read, as for the paged reader. Row
// hooks keep the same exact identity without repeating remote ACL requests.
// Every requested row must belong to this document before any body is selected.
func (r *chunkRepository) listExactPublishedChunks(
	ctx context.Context,
	ids []string,
) ([]*types.Chunk, error) {
	tenant, knowledge, kb, exact, proofErr := types.ParsedPublicationReadTarget(ctx)
	if proofErr != nil {
		return nil, proofErr
	}
	if !exact {
		return nil, types.ErrExactDocumentScope
	}
	if len(ids) == 0 {
		return nil, nil
	}
	unique := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" {
			return nil, types.ErrExactDocumentScope
		}
		unique[id] = true
	}
	var chunks []*types.Chunk
	err := types.ReadExactPublishedPage(ctx, knowledge, func(page context.Context) error {
		if err := r.db.WithContext(page).
			Where("tenant_id=? AND knowledge_id=? AND knowledge_base_id=? AND id IN ?", tenant, knowledge, kb, ids).
			Find(&chunks).Error; err != nil {
			return err
		}
		if len(chunks) != len(unique) {
			return types.ErrExactDocumentScope
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return chunks, nil
}

// ListChunksBySeqID retrieves multiple chunks by their seq_ids
func (r *chunkRepository) ListChunksBySeqID(
	ctx context.Context, tenantID uint64, seqIDs []int64,
) ([]*types.Chunk, error) {
	if len(seqIDs) == 0 {
		return []*types.Chunk{}, nil
	}
	var chunks []*types.Chunk
	if err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND seq_id IN ?", tenantID, seqIDs).
		Find(&chunks).Error; err != nil {
		return nil, err
	}
	return chunks, nil
}

// ListChunksByKnowledgeID lists all chunks for a knowledge ID
func (r *chunkRepository) ListChunksByKnowledgeID(
	ctx context.Context, tenantID uint64, knowledgeID string,
) ([]*types.Chunk, error) {
	if tenant, knowledge, kb, worker := types.ExactDocumentIdentity(ctx); worker {
		if _, _, _, published, _ := types.ParsedPublicationReadTarget(ctx); !published {
			if tenantID != tenant || knowledgeID != knowledge {
				return nil, types.ErrExactDocumentScope
			}
			var rows []*types.Chunk
			for offset := 0; ; offset += 100 {
				var page []*types.Chunk
				err := types.ReadExactWorkerPage(
					ctx,
					tenant,
					knowledge,
					kb,
					func(current context.Context) error {
						return r.db.WithContext(current).
							Where("tenant_id=? AND knowledge_id=? AND knowledge_base_id=? AND chunk_type=?",
								tenant, knowledge, kb, types.ChunkTypeText).
							Order("chunk_index ASC, id ASC").Offset(offset).Limit(100).Find(&page).Error
					},
				)
				if err != nil {
					return nil, err
				}
				rows = append(rows, page...)
				if len(page) < 100 {
					return rows, nil
				}
			}
		}
	}
	var chunks []*types.Chunk
	if err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND knowledge_id = ? and chunk_type = ?", tenantID, knowledgeID, "text").
		Order("chunk_index ASC").
		Find(&chunks).Error; err != nil {
		return nil, err
	}
	return chunks, nil
}

// ListChunksByKnowledgeIDAndTypes lists a knowledge's chunks restricted to the
// given chunk types. ListChunksByKnowledgeID is text-only by design, so callers
// that also need summary / parent_text / image chunks come through here rather
// than widening that query underneath its existing callers.
func (r *chunkRepository) ListChunksByKnowledgeIDAndTypes(
	ctx context.Context, tenantID uint64, knowledgeID string, chunkTypes []types.ChunkType,
) ([]*types.Chunk, error) {
	if len(chunkTypes) == 0 {
		return nil, nil
	}
	var chunks []*types.Chunk
	if err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND knowledge_id = ? AND chunk_type IN ?", tenantID, knowledgeID, chunkTypes).
		Order("chunk_index ASC").
		Find(&chunks).Error; err != nil {
		return nil, err
	}
	return chunks, nil
}

// ListPagedChunksByKnowledgeID lists chunks for a knowledge ID with pagination
func (r *chunkRepository) ListPagedChunksByKnowledgeID(
	ctx context.Context,
	tenantID uint64,
	knowledgeID string,
	page *types.Pagination,
	chunkType []types.ChunkType,
	tagIDs []string,
	keyword string,
	searchField string,
	sortOrder string,
	knowledgeType string,
	isEnabled *bool,
) ([]*types.Chunk, int64, error) {
	if boundTenant, _, _, exact, proofErr := types.ParsedPublicationReadTarget(ctx); exact {
		if proofErr != nil {
			return nil, 0, proofErr
		}
		if tenantID != boundTenant || page == nil || page.Limit() < 1 || page.Limit() > 100 {
			return nil, 0, types.ErrExactDocumentScope
		}
		var rows []*types.Chunk
		var count int64
		err := types.ReadExactPublishedPage(ctx, knowledgeID, func(pageCtx context.Context) error {
			var err error
			rows, count, err = r.listPagedChunksByKnowledgeID(pageCtx, tenantID, knowledgeID, page,
				chunkType, tagIDs, keyword, searchField, sortOrder, knowledgeType, isEnabled)
			return err
		})
		if err != nil {
			return nil, 0, err
		}
		return rows, count, nil
	}
	return r.listPagedChunksByKnowledgeID(ctx, tenantID, knowledgeID, page,
		chunkType, tagIDs, keyword, searchField, sortOrder, knowledgeType, isEnabled)
}

func (r *chunkRepository) listPagedChunksByKnowledgeID(
	ctx context.Context, tenantID uint64, knowledgeID string, page *types.Pagination,
	chunkType []types.ChunkType, tagIDs []string, keyword, searchField, sortOrder, knowledgeType string,
	isEnabled *bool,
) ([]*types.Chunk, int64, error) {
	// Source and private-KB checks precede SQL body selection, including empty pages.
	if err := types.CheckLegacySourceRead(r.db.WithContext(ctx), knowledgeID, ""); err != nil {
		return nil, 0, err
	}
	var chunks []*types.Chunk
	var total int64
	keyword = strings.TrimSpace(keyword)

	baseFilter := func(db *gorm.DB) *gorm.DB {
		db = db.Where(
			"tenant_id = ? AND knowledge_id = ? AND chunk_type IN (?) AND status in (?)",
			tenantID,
			knowledgeID,
			chunkType,
			[]int{int(types.ChunkStatusIndexed), int(types.ChunkStatusDefault)},
		)
		if len(tagIDs) > 0 {
			db = db.Where("tag_id IN ?", tagIDs)
		}
		if isEnabled != nil {
			db = db.Where("is_enabled = ?", *isEnabled)
		}
		if keyword != "" {
			like := "%" + escapeLikeKeyword(keyword) + "%"

			// Document type: search content only
			if knowledgeType != types.KnowledgeTypeFAQ {
				db = db.Where("content LIKE ? ESCAPE ?", like, likeEscapeChar)
				return db
			}

			// FAQ type: search based on searchField
			// 根据数据库类型使用不同的 JSON 查询语法
			isPostgres := db.Dialector.Name() == "postgres"

			switch searchField {
			case "standard_question":
				// Search only in standard_question field of metadata
				if isPostgres {
					db = db.Where("metadata->>'standard_question' ILIKE ? ESCAPE ?", like, likeEscapeChar)
				} else {
					// MySQL: metadata->>'$.standard_question' (MySQL 5.7.13+)
					// 也可以用 JSON_UNQUOTE(JSON_EXTRACT(metadata, '$.standard_question'))
					db = db.Where("metadata->>'$.standard_question' LIKE ? ESCAPE ?", like, likeEscapeChar)
				}
			case "similar_questions":
				// Search in similar_questions array of metadata
				if isPostgres {
					db = db.Where(
						"(metadata->'similar_questions')::text ILIKE ? ESCAPE ?",
						like,
						likeEscapeChar,
					)
				} else {
					db = db.Where("JSON_EXTRACT(metadata, '$.similar_questions') LIKE ? ESCAPE ?",
						like, likeEscapeChar)
				}
			case "answers":
				// Search in answers array of metadata
				if isPostgres {
					db = db.Where("(metadata->'answers')::text ILIKE ? ESCAPE ?", like, likeEscapeChar)
				} else {
					db = db.Where("JSON_EXTRACT(metadata, '$.answers') LIKE ? ESCAPE ?", like, likeEscapeChar)
				}
			default:
				// Search in all fields (content and metadata)
				if isPostgres {
					db = db.Where("(content ILIKE ? ESCAPE ? OR metadata::text ILIKE ? ESCAPE ?)",
						like, likeEscapeChar, like, likeEscapeChar)
				} else {
					db = db.Where("(content LIKE ? ESCAPE ? OR CAST(metadata AS CHAR) LIKE ? ESCAPE ?)",
						like, likeEscapeChar, like, likeEscapeChar)
				}
			}
		}
		return db
	}

	query := baseFilter(r.db.WithContext(ctx).Model(&types.Chunk{}))

	// First query the total count
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	// Then query the paginated data
	dataQuery := baseFilter(r.db.WithContext(ctx))

	// Determine sort order based on knowledge type
	var orderClause string
	if knowledgeType == types.KnowledgeTypeFAQ {
		// FAQ: sort by updated_at
		orderClause = "updated_at DESC"
		if sortOrder == "asc" {
			orderClause = "updated_at ASC"
		}
	} else {
		// Document: sort by chunk_index
		orderClause = "chunk_index ASC"
		if sortOrder == "desc" {
			orderClause = "chunk_index DESC"
		}
	}

	if err := dataQuery.
		Order(orderClause).
		Offset(page.Offset()).
		Limit(page.Limit()).
		Find(&chunks).Error; err != nil {
		return nil, 0, err
	}

	return chunks, total, nil
}

func (r *chunkRepository) ListChunkByParentID(
	ctx context.Context,
	tenantID uint64,
	parentID string,
) ([]*types.Chunk, error) {
	var chunks []*types.Chunk
	if err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND parent_chunk_id = ?", tenantID, parentID).
		Find(&chunks).Error; err != nil {
		return nil, err
	}
	return chunks, nil
}

// ListChunkNeighbors implements interfaces.ChunkRepository.
func (r *chunkRepository) ListChunkNeighbors(
	ctx context.Context,
	tenantID uint64,
	knowledgeID string,
	chunkIndex int,
	before int,
	after int,
	chunkTypes []types.ChunkType,
) ([]*types.Chunk, error) {
	base := func() *gorm.DB {
		return r.db.WithContext(ctx).
			Where("tenant_id = ? AND knowledge_id = ? AND chunk_type IN (?) AND status in (?) AND is_enabled = ?",
				tenantID, knowledgeID, chunkTypes,
				[]int{int(types.ChunkStatusIndexed), int(types.ChunkStatusDefault)}, true)
	}
	var preceding, following []*types.Chunk
	if before > 0 {
		if err := base().Where("chunk_index < ?", chunkIndex).
			Order("chunk_index DESC").Limit(before).Find(&preceding).Error; err != nil {
			return nil, err
		}
	}
	if after > 0 {
		if err := base().Where("chunk_index > ?", chunkIndex).
			Order("chunk_index ASC").Limit(after).Find(&following).Error; err != nil {
			return nil, err
		}
	}
	out := make([]*types.Chunk, 0, len(preceding)+len(following))
	for i := len(preceding) - 1; i >= 0; i-- {
		out = append(out, preceding[i])
	}
	return append(out, following...), nil
}

func (r *chunkRepository) ListChunksByParentIDs(
	ctx context.Context,
	tenantID uint64,
	parentIDs []string,
) ([]*types.Chunk, error) {
	if len(parentIDs) == 0 {
		return nil, nil
	}
	var chunks []*types.Chunk
	if err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND parent_chunk_id IN ?", tenantID, parentIDs).
		Find(&chunks).Error; err != nil {
		return nil, err
	}
	return chunks, nil
}

// ListChunksByParentIDsOnly retrieves chunks by parent IDs without tenant
// filter, for expansions whose parent IDs come from org-shared KB retrieval
// results owned by another workspace (#3342).
func (r *chunkRepository) ListChunksByParentIDsOnly(
	ctx context.Context, parentIDs []string,
) ([]*types.Chunk, error) {
	if len(parentIDs) == 0 {
		return nil, nil
	}
	var chunks []*types.Chunk
	if err := r.db.WithContext(ctx).
		Where("parent_chunk_id IN ?", parentIDs).
		Find(&chunks).Error; err != nil {
		return nil, err
	}
	return chunks, nil
}

// UpdateChunk updates a chunk using GORM Save, which updates ALL fields
// except SeqID (auto-increment, must not be overwritten).
// Make sure the chunk object is complete (e.g., fetched from DB) before calling this method.
func (r *chunkRepository) UpdateChunk(ctx context.Context, chunk *types.Chunk) error {
	if chunk == nil {
		return types.ErrAssetTaskSuperseded
	}
	return types.WithExactDocumentWrite(ctx, r.db, chunk.TenantID, chunk.KnowledgeID, chunk.KnowledgeBaseID,
		func(parent *gorm.DB) error {
			return withAssetChunkInputs(ctx, parent, []*types.Chunk{chunk},
				func(tx *gorm.DB, _ []*types.Chunk) error {
					stored := chunk
					if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
						if err := checkExactChunkRows(tx, []string{chunk.ID}); err != nil {
							return err
						}
						stagedChunk := *chunk
						stagedChunk.IsEnabled = false
						stored = &stagedChunk
					}
					return tx.Omit("SeqID").Save(stored).Error
				})
		})
}

// Lock persisted identity, not just caller-supplied fields. A forged Chunk with
// a foreign ID and the approved KnowledgeID must not overwrite that foreign row.
func checkExactChunkRows(tx *gorm.DB, ids []string) error {
	tenant, knowledge, kb, scoped := types.ExactDocumentIdentity(tx.Statement.Context)
	if !scoped {
		return nil
	}
	unique := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" {
			return types.ErrExactDocumentScope
		}
		unique[id] = true
	}
	var rows []struct{ ID string }
	err := tx.Table("chunks").Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Where(
		"id IN ? AND tenant_id=? AND knowledge_id=? AND knowledge_base_id=?",
		ids, tenant, knowledge, kb,
	).Find(&rows).Error
	if err != nil {
		return err
	}
	if len(rows) != len(unique) {
		return types.ErrExactDocumentScope
	}
	_, err = types.CheckExactDocumentCommit(tx, tenant, knowledge, kb)
	return err
}

func (r *chunkRepository) CreateChunkRevision(ctx context.Context, revision *types.ChunkRevision) error {
	return r.db.WithContext(ctx).Create(revision).Error
}

func (r *chunkRepository) SaveChunkRevision(
	ctx context.Context, chunk *types.Chunk, revision *types.ChunkRevision, expectedRevision int,
) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&types.Chunk{}).
			Where("id = ? AND tenant_id = ? AND content_revision = ?", chunk.ID, chunk.TenantID, expectedRevision).
			Updates(map[string]interface{}{
				"content":          common.CleanInvalidUTF8(chunk.Content),
				"source_content":   common.CleanInvalidUTF8(chunk.SourceContent),
				"source_locators":  chunk.SourceLocators,
				"content_revision": chunk.ContentRevision,
				"is_enabled":       chunk.IsEnabled,
				"metadata":         chunk.Metadata,
				"index_status":     chunk.IndexStatus,
				"last_editor_id":   chunk.LastEditorID,
				"updated_at":       chunk.UpdatedAt,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrChunkRevisionConflict
		}
		return tx.Create(revision).Error
	})
}

func (r *chunkRepository) ListChunkRevisions(
	ctx context.Context, tenantID uint64, chunkID string,
) ([]*types.ChunkRevision, error) {
	var revisions []*types.ChunkRevision
	err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND chunk_id = ?", tenantID, chunkID).
		Order("revision DESC").Find(&revisions).Error
	return revisions, err
}

func (r *chunkRepository) GetChunkRevision(
	ctx context.Context, tenantID uint64, chunkID string, revision int,
) (*types.ChunkRevision, error) {
	var item types.ChunkRevision
	err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND chunk_id = ? AND revision = ?", tenantID, chunkID, revision).
		First(&item).Error
	return &item, err
}

// SaveChunks persists full chunk objects in a single transaction using GORM Save (UPDATE).
func (r *chunkRepository) SaveChunks(ctx context.Context, chunks []*types.Chunk) error {
	if len(chunks) == 0 {
		return nil
	}
	return withAssetChunkInputs(ctx, r.db, chunks, func(tx *gorm.DB, admitted []*types.Chunk) error {
		for _, chunk := range admitted {
			if err := tx.Omit("SeqID").Save(chunk).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// UpdateChunks updates chunks in batch using raw SQL for efficiency.
// Uses raw SQL to bypass GORM's default value handling for boolean fields.
//
// IMPORTANT: This method only updates the following fields:
//   - content
//   - is_enabled
//   - tag_id
//   - flags
//   - status
//   - updated_at
//
// Fields NOT updated by this method (will retain their original values):
//   - metadata
//   - content_hash
//   - embedding-related fields
//   - other fields not listed above
//
// If you need to update metadata or content_hash, use UpdateChunk (single) instead.
//
// On PostgreSQL the rows are joined against a VALUES list, so the statement
// costs O(N) instead of the O(N²) of a CASE-per-column chain. Other dialects
// run one small UPDATE per row inside a single transaction, which is also
// O(N) and keeps the statement well within their bind-parameter limits.
func (r *chunkRepository) UpdateChunks(ctx context.Context, chunks []*types.Chunk) error {
	if len(chunks) == 0 {
		return nil
	}

	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
			staged := make([]*types.Chunk, len(chunks))
			ids := make([]string, 0, len(chunks))
			for i, chunk := range chunks {
				if chunk == nil {
					return types.ErrExactDocumentScope
				}
				if _, err := types.CheckExactDocumentCommit(
					tx, chunk.TenantID, chunk.KnowledgeID, chunk.KnowledgeBaseID,
				); err != nil {
					return err
				}
				ids = append(ids, chunk.ID)
				stagedChunk := *chunk
				stagedChunk.IsEnabled = false
				staged[i] = &stagedChunk
			}
			if err := checkExactChunkRows(tx, ids); err != nil {
				return err
			}
			chunks = staged
		}
		for start := 0; start < len(chunks); start += updateChunksBatchSize {
			end := start + updateChunksBatchSize
			if end > len(chunks) {
				end = len(chunks)
			}
			batch := chunks[start:end]

			var err error
			if tx.Name() == "postgres" {
				err = updateChunksPostgres(tx, batch)
			} else {
				err = updateChunksRowByRow(tx, batch)
			}
			if err != nil {
				return err
			}
		}
		if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
			for _, chunk := range chunks {
				if _, err := types.CheckExactDocumentCommit(
					tx, chunk.TenantID, chunk.KnowledgeID, chunk.KnowledgeBaseID,
				); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// updateChunksPostgres issues a single UPDATE ... FROM (VALUES ...) statement.
// Every value is cast explicitly so PostgreSQL can type the VALUES columns
// without inspecting the bind parameters.
func updateChunksPostgres(tx *gorm.DB, chunks []*types.Chunk) error {
	ids := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		if chunk == nil {
			return types.ErrAssetTaskSuperseded
		}
		ids = append(ids, chunk.ID)
	}
	return types.WithAssetTaskRows(tx.Statement.Context, tx, "chunks", "id", ids,
		func(locked *gorm.DB, allowed []string) error {
			permitted := map[string]bool{}
			for _, id := range allowed {
				permitted[id] = true
			}
			filtered := make([]*types.Chunk, 0, len(chunks))
			for _, chunk := range chunks {
				if permitted[chunk.ID] {
					filtered = append(filtered, chunk)
				}
			}
			if len(filtered) == 0 {
				return nil
			}
			return updateChunksPostgresAdmitted(locked, filtered)
		})
}

func updateChunksPostgresAdmitted(tx *gorm.DB, chunks []*types.Chunk) error {
	rows := make([]string, 0, len(chunks))
	ids := make([]string, 0, len(chunks))
	args := make([]interface{}, 0, len(chunks)*6)
	for _, chunk := range chunks {
		ids = append(ids, chunk.ID)
		rows = append(rows, "(?::varchar, ?::text, ?::boolean, ?::varchar, ?::integer, ?::integer)")
		args = append(args,
			chunk.ID,
			common.CleanInvalidUTF8(chunk.Content),
			chunk.IsEnabled,
			chunk.TagID,
			int(chunk.Flags),
			chunk.Status,
		)
	}

	sql := fmt.Sprintf(`
		UPDATE chunks AS c SET
			content = v.content,
			is_enabled = v.is_enabled,
			tag_id = v.tag_id,
			flags = v.flags,
			status = v.status,
			updated_at = NOW()
		FROM (VALUES %s) AS v(id, content, is_enabled, tag_id, flags, status)
		WHERE c.id = v.id AND c.id IN (?)
	`, strings.Join(rows, ",\n"))

	owned := tx.Table("chunks").Select("id").Where(types.AssetTaskRowPredicate(tx, "chunks", ids))
	return tx.Exec(sql, append(args, owned)...).Error
}

// updateChunksRowByRow updates each chunk with its own statement. GORM sets
// updated_at automatically for map-based Updates, which also sidesteps the
// NOW() vs datetime('now') dialect difference.
func updateChunksRowByRow(tx *gorm.DB, chunks []*types.Chunk) error {
	for _, chunk := range chunks {
		err := tx.Unscoped().Model(&types.Chunk{}).
			Where("id = ?", chunk.ID).
			Updates(map[string]interface{}{
				"content":    common.CleanInvalidUTF8(chunk.Content),
				"is_enabled": chunk.IsEnabled,
				"tag_id":     chunk.TagID,
				"flags":      int(chunk.Flags),
				"status":     chunk.Status,
			}).Error
		if err != nil {
			return err
		}
	}
	return nil
}

// UpdateChunkFieldsByIDs sets the same column values on every listed chunk
// with one UPDATE per batch of IDs. Use it for uniform state transitions
// (for example flipping status after indexing) instead of UpdateChunks, which
// has to ship every row's content back to the database.
//
// fields maps column names to values. updated_at is set automatically.
func (r *chunkRepository) UpdateChunkFieldsByIDs(
	ctx context.Context, tenantID uint64, ids []string, fields map[string]interface{},
) error {
	if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
		return types.ErrExactDocumentScope
	}
	if len(ids) == 0 || len(fields) == 0 {
		return nil
	}
	updates := make(map[string]interface{}, len(fields)+1)
	for column, value := range fields {
		updates[column] = value
	}
	if _, ok := updates["updated_at"]; !ok {
		updates["updated_at"] = time.Now()
	}

	return types.WithAssetTaskRows(ctx, r.db, "chunks", "id", ids, func(tx *gorm.DB, allowed []string) error {
		for start := 0; start < len(allowed); start += updateByIDsBatchSize {
			end := start + updateByIDsBatchSize
			if end > len(allowed) {
				end = len(allowed)
			}
			err := tx.Model(&types.Chunk{}).
				Where(types.AssetTaskRowPredicate(tx, "chunks", allowed[start:end])).
				Where("tenant_id = ? AND id IN ?", tenantID, allowed[start:end]).
				Updates(updates).Error
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// DeleteChunk deletes a chunk by its ID
func (r *chunkRepository) DeleteChunk(ctx context.Context, tenantID uint64, id string) error {
	if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
		return types.ErrExactDocumentScope
	}
	return types.WithAssetTaskRows(ctx, r.db, "chunks", "id", []string{id}, func(tx *gorm.DB, allowed []string) error {
		return tx.Where(types.AssetTaskRowPredicate(tx, "chunks", allowed)).
			Where("tenant_id=? AND id IN ?", tenantID, allowed).Delete(&types.Chunk{}).Error
	})
}

// DeleteChunks deletes chunks by IDs in batch.
// To avoid MySQL Error 1390 (too many placeholders), IDs are split into batches.
func (r *chunkRepository) DeleteChunks(ctx context.Context, tenantID uint64, ids []string) error {
	if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
		return types.ErrExactDocumentScope
	}
	if len(ids) == 0 {
		return nil
	}
	const batchSize = 5000
	for i := 0; i < len(ids); i += batchSize {
		end := i + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		if err := types.WithAssetTaskRows(ctx, r.db, "chunks", "id", ids[i:end],
			func(tx *gorm.DB, allowed []string) error {
				return tx.Where(types.AssetTaskRowPredicate(tx, "chunks", allowed)).
					Where("tenant_id=? AND id IN ?", tenantID, allowed).Delete(&types.Chunk{}).Error
			}); err != nil {
			return err
		}
	}
	return nil
}

// DeleteChunksByKnowledgeID deletes all chunks for a knowledge ID
func (r *chunkRepository) DeleteChunksByKnowledgeID(
	ctx context.Context,
	tenantID uint64,
	knowledgeID string,
) error {
	if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
		return types.ErrExactDocumentScope
	}
	return types.WithAssetTaskRows(ctx, r.db, "chunks", "knowledge_id", []string{knowledgeID},
		func(tx *gorm.DB, allowed []string) error {
			return tx.Where(types.AssetTaskRowPredicate(tx, "chunks", allowed)).
				Where("tenant_id=? AND id IN ?", tenantID, allowed).Delete(&types.Chunk{}).Error
		})
}

// ListImageInfoByKnowledgeIDs returns non-empty image_info values for the given knowledge IDs.
// No chunk_type filter — collects from text, image_ocr, and image_caption chunks.
func (r *chunkRepository) ListImageInfoByKnowledgeIDs(
	ctx context.Context, tenantID uint64, knowledgeIDs []string,
) ([]interfaces.ChunkImageInfo, error) {
	var results []interfaces.ChunkImageInfo
	err := r.db.WithContext(ctx).
		Model(&types.Chunk{}).
		Select("knowledge_id, image_info").
		Where("tenant_id = ? AND knowledge_id IN ? AND image_info != ''", tenantID, knowledgeIDs).
		Scan(&results).Error
	return results, err
}

// DeleteByKnowledgeList deletes all chunks for a knowledge list
func (r *chunkRepository) ListChunkIDsForDeletion(
	ctx context.Context,
	tenantID uint64,
	knowledgeID string,
) ([]string, error) {
	if err := types.CheckPrivateKBRead(r.db.WithContext(ctx), knowledgeID, ""); err != nil {
		return nil, err
	}
	var ids []string
	err := r.db.WithContext(ctx).Table("chunks").Where(
		"tenant_id=? AND knowledge_id=? AND deleted_at IS NULL", tenantID, knowledgeID).
		Pluck("id", &ids).Error
	return ids, err
}

func (r *chunkRepository) DeleteByKnowledgeList(
	ctx context.Context,
	tenantID uint64,
	knowledgeIDs []string,
) error {
	if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
		return types.ErrExactDocumentScope
	}
	return types.WithAssetTaskRows(ctx, r.db, "chunks", "knowledge_id", knowledgeIDs,
		func(tx *gorm.DB, allowed []string) error {
			return tx.Where(types.AssetTaskRowPredicate(tx, "chunks", allowed)).
				Where("tenant_id=? AND id IN ?", tenantID, allowed).Delete(&types.Chunk{}).Error
		})
}

// MoveChunksByKnowledgeID updates knowledge_base_id for all chunks of a knowledge item
func (r *chunkRepository) MoveChunksByKnowledgeID(
	ctx context.Context,
	tenantID uint64,
	knowledgeID string,
	targetKBID string,
) error {
	if resources, strict := types.AssetTaskResources(ctx); strict {
		proof, ok := resources[knowledgeID]
		if !ok || proof.TenantID != tenantID || proof.TargetKBID != targetKBID {
			return types.ErrAssetTaskSuperseded
		}
	}
	return types.WithAssetTaskRows(ctx, r.db, "chunks", "knowledge_id", []string{knowledgeID},
		func(tx *gorm.DB, allowed []string) error {
			return tx.Model(&types.Chunk{}).Where(types.AssetTaskRowPredicate(tx, "chunks", allowed)).
				Where("tenant_id=? AND id IN ?", tenantID, allowed).
				Updates(map[string]any{"knowledge_base_id": targetKBID, "tag_id": ""}).Error
		})
}

// DeleteChunksByTagID deletes all chunks with the specified tag ID
// Returns the IDs of deleted chunks for index cleanup
func (r *chunkRepository) SnapshotAssetTagDelete(ctx context.Context, tenant uint64, kb, tag string,
	exclude []string,
) (types.AssetTaskContext, []string, error) {
	var ids []string
	query := r.db.WithContext(ctx).Model(&types.Chunk{}).
		Where("tenant_id=? AND knowledge_base_id=? AND tag_id=?", tenant, kb, tag)
	if len(exclude) != 0 {
		query = query.Where("id NOT IN ?", exclude)
	}
	if err := query.Pluck("id", &ids).Error; err != nil {
		return types.AssetTaskContext{}, nil, err
	}
	proof, err := types.CaptureAssetTaskResources(ctx, r.db, tenant, kb, nil, ids)
	return proof, ids, err
}

// Persist immutable cleanup proof in the existing dispatch outbox atomically
// with chunk removal, so a crash before queue delivery cannot lose the owner.
func (r *chunkRepository) DeleteChunksByTagIDWithAssetTask(ctx context.Context, tenant uint64, kb, tag string,
	exclude []string, payload types.IndexDeletePayload,
) ([]string, error) {
	if !types.AssetLifecycleGuardsEnabled(r.db) {
		return r.DeleteChunksByTagID(ctx, tenant, kb, tag, exclude)
	}
	if payload.DispatchKey == "" || payload.TenantID != tenant || payload.KnowledgeBaseID != kb {
		return nil, types.ErrAssetTaskSuperseded
	}
	var deleted []string
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		deleted, err = (&chunkRepository{db: tx}).DeleteChunksByTagID(ctx, tenant, kb, tag, exclude)
		if err != nil || len(deleted) == 0 {
			return err
		}
		payload.ChunkIDs = deleted
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		return tx.Create(&types.TaskPendingOp{
			TenantID: tenant, TaskType: types.TypeIndexDelete,
			Scope: "asset_index_delete_v1", ScopeID: payload.DispatchKey, DedupKey: payload.DispatchKey,
			Op: "pending", Payload: encoded, EnqueuedAt: time.Now(),
		}).Error
	})
	return deleted, err
}

func (r *chunkRepository) DeleteChunksByTagID(
	ctx context.Context,
	tenantID uint64,
	kbID string,
	tagID string,
	excludeIDs []string,
) ([]string, error) {
	// Build exclude set for O(1) lookup
	excludeSet := make(map[string]struct{}, len(excludeIDs))
	for _, id := range excludeIDs {
		excludeSet[id] = struct{}{}
	}

	// Get all chunk IDs for this tag
	var allIDs []string
	if err := r.db.WithContext(ctx).Model(&types.Chunk{}).
		Where("tenant_id = ? AND knowledge_base_id = ? AND tag_id = ?", tenantID, kbID, tagID).
		Pluck("id", &allIDs).Error; err != nil {
		return nil, err
	}

	// Filter out excluded IDs
	toDelete := make([]string, 0, len(allIDs))
	for _, id := range allIDs {
		if _, excluded := excludeSet[id]; !excluded {
			toDelete = append(toDelete, id)
		}
	}

	if len(toDelete) == 0 {
		return nil, nil
	}

	// Delete in batches
	const batchSize = 1000
	var deleted []string
	for i := 0; i < len(toDelete); i += batchSize {
		end := i + batchSize
		if end > len(toDelete) {
			end = len(toDelete)
		}
		batch := toDelete[i:end]

		if err := types.WithAssetTaskRows(ctx, r.db, "chunks", "id", batch, func(tx *gorm.DB, allowed []string) error {
			if err := tx.Where(types.AssetTaskRowPredicate(tx, "chunks", allowed)).
				Where("tenant_id=? AND id IN ?", tenantID, allowed).Delete(&types.Chunk{}).Error; err != nil {
				return err
			}
			deleted = append(deleted, allowed...)
			return nil
		}); err != nil {
			// Return already planned deletions up to this point for index cleanup
			return deleted, err
		}
	}

	return deleted, nil
}

// CountChunksByKnowledgeBaseID counts the number of chunks in a knowledge base
func (r *chunkRepository) CountChunksByKnowledgeBaseID(
	ctx context.Context,
	tenantID uint64,
	kbID string,
) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).Model(&types.Chunk{}).
		Where("tenant_id = ? AND knowledge_base_id = ?", tenantID, kbID).
		Count(&count).Error
	return count, err
}

// DeleteUnindexedChunks by knowledge id and chunk index range
func (r *chunkRepository) DeleteUnindexedChunks(
	ctx context.Context,
	tenantID uint64,
	knowledgeID string,
) ([]*types.Chunk, error) {
	var deleted []*types.Chunk
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Discover only primary keys: body reads must follow exact owner admission.
		var ids []string
		if err := tx.Model(&types.Chunk{}).
			Where("tenant_id = ? AND knowledge_id = ? AND status = ?", tenantID, knowledgeID, types.ChunkStatusStored).
			Pluck("id", &ids).Error; err != nil {
			return err
		}
		return types.WithAssetTaskRows(ctx, tx, "chunks", "id", ids,
			func(admitted *gorm.DB, allowed []string) error {
				query := admitted.Where(types.AssetTaskRowPredicate(admitted, "chunks", allowed)).
					Where("tenant_id=? AND knowledge_id=? AND status=? AND id IN ?",
						tenantID, knowledgeID, types.ChunkStatusStored, allowed)
				if admitted.Name() == "postgres" {
					query = query.Clauses(clause.Locking{Strength: "UPDATE"})
				}
				var chunks []*types.Chunk
				if err := query.Find(&chunks).Error; err != nil {
					return err
				}
				if len(chunks) == 0 {
					return nil
				}
				loaded := make([]string, 0, len(chunks))
				for _, chunk := range chunks {
					loaded = append(loaded, chunk.ID)
				}
				if err := admitted.Where(types.AssetTaskRowPredicate(admitted, "chunks", loaded)).
					Where("tenant_id=? AND knowledge_id=? AND status=? AND id IN ?",
						tenantID, knowledgeID, types.ChunkStatusStored, loaded).
					Delete(&types.Chunk{}).Error; err != nil {
					return err
				}
				deleted = append(deleted, chunks...)
				return nil
			})
	})
	if err != nil {
		return nil, err
	}
	return deleted, nil
}

// ListAllFAQChunksByKnowledgeID lists all FAQ chunks for a knowledge ID (only essential fields for efficiency)
// Uses batch query to handle large datasets
func (r *chunkRepository) ListAllFAQChunksByKnowledgeID(
	ctx context.Context,
	tenantID uint64,
	knowledgeID string,
) ([]*types.Chunk, error) {
	const batchSize = 1000 // 每批查询1000条
	var allChunks []*types.Chunk
	offset := 0

	for {
		var batchChunks []*types.Chunk
		if err := r.db.WithContext(ctx).
			Select("id, content_hash").
			Where("tenant_id = ? AND knowledge_id = ? AND chunk_type = ?", tenantID, knowledgeID, types.
				ChunkTypeFAQ).
			Offset(offset).
			Limit(batchSize).
			Find(&batchChunks).Error; err != nil {
			return nil, err
		}

		// 如果没有查询到数据，说明已经查询完毕
		if len(batchChunks) == 0 {
			break
		}

		allChunks = append(allChunks, batchChunks...)

		// 如果返回的数据少于批次大小，说明已经是最后一批
		if len(batchChunks) < batchSize {
			break
		}

		offset += batchSize
	}

	return allChunks, nil
}

// ListAllFAQChunksWithMetadataByKnowledgeBaseID lists all FAQ chunks for a knowledge base ID
// Returns ID and Metadata fields for duplicate question checking
// Uses batch query to handle large datasets
func (r *chunkRepository) ListAllFAQChunksWithMetadataByKnowledgeBaseID(
	ctx context.Context,
	tenantID uint64,
	kbID string,
) ([]*types.Chunk, error) {
	const batchSize = 1000 // 每批查询1000条
	var allChunks []*types.Chunk
	offset := 0

	for {
		var batchChunks []*types.Chunk
		if err := r.db.WithContext(ctx).
			Select("id, metadata").
			Where("tenant_id = ? AND knowledge_base_id = ? AND chunk_type = ? AND status = ?",
				tenantID, kbID, types.ChunkTypeFAQ, types.ChunkStatusIndexed).
			Offset(offset).
			Limit(batchSize).
			Find(&batchChunks).Error; err != nil {
			return nil, err
		}

		// 如果没有查询到数据，说明已经查询完毕
		if len(batchChunks) == 0 {
			break
		}

		allChunks = append(allChunks, batchChunks...)

		// 如果返回的数据少于批次大小，说明已经是最后一批
		if len(batchChunks) < batchSize {
			break
		}

		offset += batchSize
	}

	return allChunks, nil
}

// FindFAQChunkWithDuplicateQuestion finds a single FAQ chunk whose standard_question or
// similar_questions overlap with the given question list.
// Uses dialect-specific JSON queries (MySQL / PostgreSQL / SQLite).
func (r *chunkRepository) FindFAQChunkWithDuplicateQuestion(
	ctx context.Context,
	tenantID uint64,
	kbID string,
	excludeChunkID string,
	questions []string,
) (*types.Chunk, error) {
	if len(questions) == 0 {
		return nil, nil
	}

	// Every non-deleted status counts, including ChunkStatusStored: a chunk that
	// is written but not yet indexed is a sibling create still in flight, and
	// skipping it lets a retried request insert a second row for the same
	// question. Soft-deleted rows are excluded by GORM.
	db := r.db.WithContext(ctx).
		Select("id, metadata").
		Where("tenant_id = ? AND knowledge_base_id = ? AND chunk_type = ? AND status IN (?) AND id != ?",
			tenantID, kbID, types.ChunkTypeFAQ,
			[]int{
				int(types.ChunkStatusDefault),
				int(types.ChunkStatusStored),
				int(types.ChunkStatusIndexed),
			},
			excludeChunkID)

	switch r.db.Name() {
	case "mysql":
		// MySQL 5.7+: JSON_EXTRACT for standard_question, JSON_CONTAINS for similar_questions
		parts := []string{
			"JSON_UNQUOTE(JSON_EXTRACT(metadata, '$.standard_question')) IN ?",
		}
		args := []interface{}{questions}
		for _, q := range questions {
			parts = append(parts,
				"JSON_CONTAINS(metadata, ?, '$.similar_questions')")
			jsonVal, _ := json.Marshal(q)
			args = append(args, string(jsonVal))
		}
		db = db.Where(strings.Join(parts, " OR "), args...)
	case "postgres":
		db = db.Where(
			"(metadata->>'standard_question' IN ? OR EXISTS ("+
				"SELECT 1 FROM jsonb_array_elements_text("+
				"COALESCE(metadata->'similar_questions', '[]'::jsonb)) elem "+
				"WHERE elem.value IN ?))",
			questions, questions)
	default: // sqlite
		db = db.Where(
			"(json_extract(metadata, '$.standard_question') IN ? OR EXISTS ("+
				"SELECT 1 FROM json_each("+
				"CASE WHEN json_extract(metadata, '$.similar_questions') IS NOT NULL "+
				"THEN json_extract(metadata, '$.similar_questions') ELSE '[]' END) "+
				"WHERE value IN ?))",
			questions, questions)
	}

	var chunk types.Chunk
	if err := db.Limit(1).Find(&chunk).Error; err != nil {
		return nil, err
	}
	if chunk.ID == "" {
		return nil, nil
	}
	return &chunk, nil
}

// ListAllFAQChunksForExport lists all FAQ chunks for export with full metadata, tag_id, is_enabled, and flags.
// Uses batch query to handle large datasets.
func (r *chunkRepository) ListAllFAQChunksForExport(
	ctx context.Context,
	tenantID uint64,
	knowledgeID string,
) ([]*types.Chunk, error) {
	const batchSize = 1000 // 每批查询1000条
	var allChunks []*types.Chunk
	offset := 0

	for {
		var batchChunks []*types.Chunk
		if err := r.db.WithContext(ctx).
			Select("id, metadata, tag_id, is_enabled, flags").
			Where("tenant_id = ? AND knowledge_id = ? AND chunk_type = ? AND status = ?",
				tenantID, knowledgeID, types.ChunkTypeFAQ, types.ChunkStatusIndexed).
			Order("created_at ASC").
			Offset(offset).
			Limit(batchSize).
			Find(&batchChunks).Error; err != nil {
			return nil, err
		}

		// 如果没有查询到数据，说明已经查询完毕
		if len(batchChunks) == 0 {
			break
		}

		allChunks = append(allChunks, batchChunks...)

		// 如果返回的数据少于批次大小，说明已经是最后一批
		if len(batchChunks) < batchSize {
			break
		}

		offset += batchSize
	}

	return allChunks, nil
}

// UpdateChunkFlagsBatch updates flags for multiple chunks in batch using SQL CASE expressions.
// This is more efficient than updating chunks one by one.
// setFlags: map of chunk ID to flags to set (OR operation)
// clearFlags: map of chunk ID to flags to clear (AND NOT operation)
func (r *chunkRepository) UpdateChunkFlagsBatch(
	ctx context.Context,
	tenantID uint64,
	kbID string,
	setFlags map[string]types.ChunkFlags,
	clearFlags map[string]types.ChunkFlags,
) error {
	if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
		return types.ErrExactDocumentScope
	}
	if _, _, _, scoped := types.ExactDocumentIdentity(ctx); scoped {
		return types.ErrExactDocumentScope
	}
	if len(setFlags) == 0 && len(clearFlags) == 0 {
		return nil
	}

	// Collect all IDs
	allIDs := make([]string, 0, len(setFlags)+len(clearFlags))
	for id := range setFlags {
		allIDs = append(allIDs, id)
	}
	for id := range clearFlags {
		if _, exists := setFlags[id]; !exists {
			allIDs = append(allIDs, id)
		}
	}

	if len(allIDs) == 0 {
		return nil
	}

	return types.WithAssetTaskRows(ctx, r.db, "chunks", "id", allIDs, func(tx *gorm.DB, allowed []string) error {
		if len(allowed) == 0 {
			return nil
		}
		// Build CASE expression for flags update
		// flags = (flags | setFlag) & ~clearFlag
		var setCases, clearCases []string
		var args []interface{}

		// Build SET cases: flags | value
		for _, id := range allowed {
			flag, exists := setFlags[id]
			if !exists {
				continue
			}
			setCases = append(setCases, "WHEN id = ? THEN ?")
			args = append(args, id, int(flag))
		}

		// Build CLEAR cases: flags & ~value
		for _, id := range allowed {
			flag, exists := clearFlags[id]
			if !exists {
				continue
			}
			clearCases = append(clearCases, "WHEN id = ? THEN ?")
			args = append(args, id, int(flag))
		}

		setExpr := "0"
		clearExpr := "0"

		if len(setCases) > 0 {
			setExpr = fmt.Sprintf("CASE %s ELSE 0 END", strings.Join(setCases, " "))
		}

		if len(clearCases) > 0 {
			clearExpr = fmt.Sprintf("CASE %s ELSE 0 END", strings.Join(clearCases, " "))
		}

		// Build IN clause placeholders manually for raw SQL
		inPlaceholders := make([]string, len(allowed))
		for i := range allowed {
			inPlaceholders[i] = "?"
		}

		nowFunc := "NOW()"
		if tx.Name() == "sqlite" {
			nowFunc = "datetime('now')"
		}
		sql := fmt.Sprintf(`
		UPDATE chunks
	    SET flags = (flags | (%s)) & ~(%s),
	        updated_at = %s
	    WHERE tenant_id = ?
	      AND knowledge_base_id = ?
	      AND id IN (%s)
	`, setExpr, clearExpr, nowFunc, strings.Join(inPlaceholders, ","))

		args = append(args, tenantID, kbID)
		for _, id := range allowed {
			args = append(args, id)
		}
		owned := tx.Table("chunks").Select("id").Where(types.AssetTaskRowPredicate(tx, "chunks", allowed))
		return tx.Exec(sql+" AND id IN (?)", append(args, owned)...).Error
	})
}

// UpdateChunkFieldsByTagID updates fields for all chunks with the specified tag ID.
// Returns the list of affected chunk IDs for syncing with retriever engines.
// newTagID: if not nil, updates tag_id to this value (empty string means uncategorized)
func (r *chunkRepository) UpdateChunkFieldsByTagID(
	ctx context.Context,
	tenantID uint64,
	kbID string,
	tagID string,
	isEnabled *bool,
	setFlags types.ChunkFlags,
	clearFlags types.ChunkFlags,
	newTagID *string,
	excludeIDs []string,
) ([]string, error) {
	if isEnabled == nil && setFlags == 0 && clearFlags == 0 && newTagID == nil {
		return nil, nil
	}
	// Return every affected entry, including tag-only and flag-only changes.
	// Callers use these IDs for index synchronization and subsequent patches.
	var affectedIDs []string
	selection := r.db.WithContext(ctx).Model(&types.Chunk{}).
		Where("tenant_id = ? AND knowledge_base_id = ? AND chunk_type = ?", tenantID, kbID, types.ChunkTypeFAQ)
	if tagID != "" {
		selection = selection.Where("tag_id = ?", tagID)
	}
	if len(excludeIDs) > 0 {
		selection = selection.Where("id NOT IN ?", excludeIDs)
	}
	if err := selection.Pluck("id", &affectedIDs).Error; err != nil {
		return nil, err
	}

	// Build update query
	updates := map[string]interface{}{
		"updated_at": time.Now(),
	}

	if isEnabled != nil {
		updates["is_enabled"] = *isEnabled
	}

	// Handle newTagID update
	if newTagID != nil {
		updates["tag_id"] = *newTagID
	}

	// Handle flags update
	if setFlags != 0 || clearFlags != 0 {
		flagsExpr := "flags"
		if setFlags != 0 {
			flagsExpr = fmt.Sprintf("(%s | %d)", flagsExpr, int(setFlags))
		}
		if clearFlags != 0 {
			flagsExpr = fmt.Sprintf("(%s & ~%d)", flagsExpr, int(clearFlags))
		}
		updates["flags"] = r.db.Raw(flagsExpr)
	}

	var admittedIDs []string
	if err := types.WithAssetTaskRows(ctx, r.db, "chunks", "id", affectedIDs,
		func(tx *gorm.DB, allowed []string) error {
			admittedIDs = append(admittedIDs, allowed...)
			query := tx.Model(&types.Chunk{}).
				Where(types.AssetTaskRowPredicate(tx, "chunks", allowed)).
				Where("tenant_id=? AND knowledge_base_id=? AND chunk_type=? AND id IN ?",
					tenantID, kbID, types.ChunkTypeFAQ, allowed)
			if tagID != "" {
				query = query.Where("tag_id=?", tagID)
			}
			return query.Updates(updates).Error
		}); err != nil {
		return nil, err
	}

	return admittedIDs, nil
}

type chunkIDHash struct {
	ID          string `gorm:"column:id"`
	ContentHash string `gorm:"column:content_hash"`
}

const faqChunkDiffBatchSize = 5000

// listFAQChunkIDHashesByKB loads id/content_hash pairs for all FAQ chunks in a KB.
func (r *chunkRepository) listFAQChunkIDHashesByKB(
	ctx context.Context,
	tenantID uint64,
	kbID string,
) ([]chunkIDHash, error) {
	var all []chunkIDHash
	var lastID string

	for {
		var batch []chunkIDHash
		query := r.db.WithContext(ctx).Model(&types.Chunk{}).
			Select("id, content_hash").
			Where("tenant_id = ? AND knowledge_base_id = ? AND chunk_type = ?",
				tenantID, kbID, types.ChunkTypeFAQ).
			Order("id ASC").
			Limit(faqChunkDiffBatchSize)
		if lastID != "" {
			query = query.Where("id > ?", lastID)
		}
		if err := query.Find(&batch).Error; err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		all = append(all, batch...)
		lastID = batch[len(batch)-1].ID
		if len(batch) < faqChunkDiffBatchSize {
			break
		}
	}
	return all, nil
}

func diffFAQChunkIDsByContentHash(src, dst []chunkIDHash) (
	chunksToAdd, chunksToDelete []string,
	matched []types.FAQChunkSyncPair,
) {
	dstHashes := make(map[string]struct{}, len(dst))
	dstIDByHash := make(map[string]string, len(dst))
	dstIDsByHash := make(map[string][]string, len(dst))
	for _, pair := range dst {
		dstHashes[pair.ContentHash] = struct{}{}
		if _, ok := dstIDByHash[pair.ContentHash]; !ok {
			dstIDByHash[pair.ContentHash] = pair.ID
		}
		dstIDsByHash[pair.ContentHash] = append(dstIDsByHash[pair.ContentHash], pair.ID)
	}
	srcHashes := make(map[string]struct{}, len(src))
	for _, pair := range src {
		srcHashes[pair.ContentHash] = struct{}{}
	}

	for _, pair := range src {
		if _, exists := dstHashes[pair.ContentHash]; !exists {
			chunksToAdd = append(chunksToAdd, pair.ID)
			continue
		}
		if dstID, ok := dstIDByHash[pair.ContentHash]; ok {
			matched = append(matched, types.FAQChunkSyncPair{
				SrcChunkID: pair.ID,
				DstChunkID: dstID,
			})
		}
	}
	for _, pair := range dst {
		if _, exists := srcHashes[pair.ContentHash]; !exists {
			chunksToDelete = append(chunksToDelete, pair.ID)
		}
	}
	for hash, ids := range dstIDsByHash {
		if hash == "" || len(ids) <= 1 {
			continue
		}
		if _, inSrc := srcHashes[hash]; !inSrc {
			continue
		}
		canonical := dstIDByHash[hash]
		for _, id := range ids {
			if id != canonical {
				chunksToDelete = append(chunksToDelete, id)
			}
		}
	}
	return chunksToAdd, chunksToDelete, matched
}

// FAQChunkDiff compares FAQ chunks between two knowledge bases and returns the differences.
// Returns: chunksToAdd (IDs of chunks in src whose content_hash is not in dst),
//
//	chunksToDelete (IDs of chunks in dst whose content_hash is not in src, plus
//	duplicate dst chunks that share a content_hash with another dst chunk when
//	that hash still exists in src)
func (r *chunkRepository) FAQChunkDiff(
	ctx context.Context,
	srcTenantID uint64, srcKBID string,
	dstTenantID uint64, dstKBID string,
) (*types.FAQChunkDiffResult, error) {
	srcPairs, err := r.listFAQChunkIDHashesByKB(ctx, srcTenantID, srcKBID)
	if err != nil {
		return nil, fmt.Errorf("failed to list source FAQ chunks: %w", err)
	}
	dstPairs, err := r.listFAQChunkIDHashesByKB(ctx, dstTenantID, dstKBID)
	if err != nil {
		return nil, fmt.Errorf("failed to list destination FAQ chunks: %w", err)
	}

	add, del, matched := diffFAQChunkIDsByContentHash(srcPairs, dstPairs)
	return &types.FAQChunkDiffResult{
		ChunksToAdd:    add,
		ChunksToDelete: del,
		MatchedPairs:   matched,
	}, nil
}

// ListFAQChunkStatusByIDs loads status fields for FAQ clone sync.
func (r *chunkRepository) ListFAQChunkStatusByIDs(
	ctx context.Context,
	tenantID uint64,
	ids []string,
) (map[string]*types.FAQChunkStatus, error) {
	if len(ids) == 0 {
		return map[string]*types.FAQChunkStatus{}, nil
	}
	const batchSize = 5000
	var chunks []*types.Chunk
	for i := 0; i < len(ids); i += batchSize {
		end := i + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		var batch []*types.Chunk
		if err := r.db.WithContext(ctx).
			Select("id, tag_id, is_enabled, flags, metadata").
			Where("tenant_id = ? AND id IN ?", tenantID, ids[i:end]).
			Find(&batch).Error; err != nil {
			return nil, err
		}
		chunks = append(chunks, batch...)
	}
	out := make(map[string]*types.FAQChunkStatus, len(chunks))
	for _, chunk := range chunks {
		strategy := types.AnswerStrategyAll
		if meta, err := chunk.FAQMetadata(); err == nil && meta != nil {
			strategy = meta.AnswerStrategy
		}
		out[chunk.ID] = &types.FAQChunkStatus{
			ID:             chunk.ID,
			TagID:          chunk.TagID,
			IsEnabled:      chunk.IsEnabled,
			Flags:          chunk.Flags,
			AnswerStrategy: strategy,
			Metadata:       chunk.Metadata,
		}
	}
	return out, nil
}

// ListRecommendedFAQChunks lists FAQ chunks with the recommended flag set.
// Filter by explicitly selected kbIDs, knowledgeIDs, and/or FAQ tagIDs (OR relationship).
// Returns up to `limit` chunks sorted by updated_at descending.
func (r *chunkRepository) ListRecommendedFAQChunks(
	ctx context.Context,
	tenantID uint64,
	kbIDs []string,
	knowledgeIDs []string,
	tagIDs []string,
	limit int,
) ([]*types.Chunk, error) {
	if limit <= 0 {
		limit = 10
	}
	if len(kbIDs) == 0 && len(knowledgeIDs) == 0 && len(tagIDs) == 0 {
		return nil, nil
	}
	var chunks []*types.Chunk
	query := r.db.WithContext(ctx).
		Select("id, knowledge_id, knowledge_base_id, chunk_type, metadata, flags, updated_at").
		Where("tenant_id = ? AND chunk_type = ? AND status IN ? AND is_enabled = ? AND flags & ? != 0",
			tenantID, types.ChunkTypeFAQ, []int{int(types.ChunkStatusIndexed), int(types.
				ChunkStatusDefault)}, true, int(types.ChunkFlagRecommended))
	var scopeClauses []string
	var scopeArgs []interface{}
	if len(kbIDs) > 0 {
		scopeClauses = append(scopeClauses, "knowledge_base_id IN ?")
		scopeArgs = append(scopeArgs, kbIDs)
	}
	if len(knowledgeIDs) > 0 {
		scopeClauses = append(scopeClauses, "knowledge_id IN ?")
		scopeArgs = append(scopeArgs, knowledgeIDs)
	}
	if len(tagIDs) > 0 {
		scopeClauses = append(scopeClauses, "tag_id IN ?")
		scopeArgs = append(scopeArgs, tagIDs)
	}
	query = query.Where("("+strings.Join(scopeClauses, " OR ")+")", scopeArgs...)

	orderClause := "RANDOM()"
	if r.db.Dialector.Name() == "mysql" {
		orderClause = "RAND()"
	}

	if err := query.
		Order(orderClause).
		Limit(limit).
		Find(&chunks).Error; err != nil {
		return nil, err
	}
	return chunks, nil
}

// ListRecentDocumentChunksWithQuestions lists recent document chunks that have generated questions.
// Filter by kbIDs and/or knowledgeIDs (OR relationship). At least one must be non-empty.
// Returns up to `limit` chunks sorted by updated_at descending.
func (r *chunkRepository) ListRecentDocumentChunksWithQuestions(
	ctx context.Context,
	tenantID uint64,
	kbIDs []string,
	knowledgeIDs []string,
	limit int,
) ([]*types.Chunk, error) {
	if limit <= 0 {
		limit = 10
	}
	if len(kbIDs) == 0 && len(knowledgeIDs) == 0 {
		return nil, nil
	}
	var chunks []*types.Chunk

	baseQuery := r.db.WithContext(ctx).
		Select("id, knowledge_id, knowledge_base_id, chunk_type, metadata, updated_at").
		Where("tenant_id = ? AND chunk_type = ? AND status IN ? AND is_enabled = ?",
			tenantID, types.ChunkTypeText, []int{int(types.ChunkStatusIndexed), int(types.
				ChunkStatusDefault)}, true)

	if len(kbIDs) > 0 && len(knowledgeIDs) > 0 {
		baseQuery = baseQuery.Where("knowledge_base_id IN ? OR knowledge_id IN ?", kbIDs, knowledgeIDs)
	} else if len(knowledgeIDs) > 0 {
		// 指定了具体知识文档，直接按 knowledge_id 过滤（忽略 kbIDs）
		baseQuery = baseQuery.Where("knowledge_id IN ?", knowledgeIDs)
	} else if len(kbIDs) > 0 {
		baseQuery = baseQuery.Where("knowledge_base_id IN ?", kbIDs)
	}

	orderClause := "RANDOM()"
	if r.db.Dialector.Name() == "mysql" {
		orderClause = "RAND()"
	}

	// Query chunks that have non-empty generated_questions in metadata
	switch r.db.Name() {
	case "postgres":
		if err := baseQuery.
			Where("metadata IS NOT NULL AND metadata::text != '{}' AND " +
				"jsonb_array_length(COALESCE(metadata->'generated_questions', " +
				"'[]'::jsonb)) > 0").
			Order(orderClause).
			Limit(limit).
			Find(&chunks).Error; err != nil {
			return nil, err
		}
	case "mysql":
		if err := baseQuery.
			Where("metadata IS NOT NULL AND JSON_LENGTH(JSON_EXTRACT(metadata, '$.generated_questions')) > 0").
			Order(orderClause).
			Limit(limit).
			Find(&chunks).Error; err != nil {
			return nil, err
		}
	default: // sqlite
		if err := baseQuery.
			Where("metadata IS NOT NULL AND json_array_length(json_extract(metadata," +
				" '$.generated_questions')) > 0").
			Order(orderClause).
			Limit(limit).
			Find(&chunks).Error; err != nil {
			return nil, err
		}
	}

	return chunks, nil
}

func (r *chunkRepository) ListAllChunksByKnowledgeID(
	ctx context.Context,
	tenantID uint64,
	knowledgeID string,
) ([]*types.Chunk, error) {
	var chunks []*types.Chunk
	err := r.db.WithContext(ctx).
		Where("tenant_id = ? AND knowledge_id = ?", tenantID, knowledgeID).
		Order("id ASC").
		Find(&chunks).
		Error
	return chunks, err
}
