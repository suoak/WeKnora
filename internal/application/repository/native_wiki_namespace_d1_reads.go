package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Literal modeled projections. No physical shadow/ignored columns enter the
// driver; the original model scanners and genuine AfterFind still execute.
var d1KBColumns = [...]string{"id", "name", "type", "is_temporary", "description", "tenant_id", "creator_id", "chunking_config", "image_processing_config", "embedding_model_id", "summary_model_id", "vlm_config", "asr_config", "storage_provider_config", "storage_backend_id", "cos_config", "vector_store_id", "extract_config", "faq_config", "question_generation_config", "auto_tag_config", "profile_config", "generated_profile", "wiki_config", "indexing_strategy", "created_at", "updated_at", "deleted_at"}
var d1DocumentColumns = [...]string{"id", "tenant_id", "knowledge_base_id", "type", "title", "description", "source", "channel", "parse_status", "pending_subtasks_count", "summary_status", "profile", "enable_status", "embedding_model_id", "file_name", "folder_path", "file_type", "file_size", "file_hash", "file_path", "storage_size", "metadata", "custom_metadata", "last_faq_import_result", "created_at", "updated_at", "processed_at", "error_message", "deleted_at", "ingestion_record"}

// This closed switch is the entire outer recipe vocabulary. It accepts only
// original bound identifiers; no caller supplies SQL or a destination.
func d1OuterRecipe(kind types.NativeWikiNamespaceD1Kind, tenant *uint64) (table, predicate, tail, projection, size, bad string) {
	switch kind {
	case types.NativeWikiNamespaceD1KnowledgeBase:
		table = "knowledge_bases"
		predicate = "knowledge_bases.id=? AND knowledge_bases.deleted_at IS NULL"
		tail = " ORDER BY knowledge_bases.id ASC LIMIT 1"
		projection = d1BasicSelectManifest(table, d1KBColumns[:])
		size = d1BasicSizeManifest(table, d1KBColumns[:])
		bad = d1BasicBadTypeManifest(table, d1KBColumns[:])
	case types.NativeWikiNamespaceD1Document:
		table = "knowledges"
		predicate = "knowledges.id=? AND knowledges.deleted_at IS NULL"
		tail = " ORDER BY knowledges.id ASC LIMIT 1"
		if tenant != nil {
			predicate = "knowledges.id=? AND knowledges.tenant_id=? AND knowledges.deleted_at IS NULL"
		}
		projection = d1BasicSelectManifest(table, d1DocumentColumns[:])
		size = d1BasicSizeManifest(table, d1DocumentColumns[:])
		bad = d1BasicBadTypeManifest(table, d1DocumentColumns[:])
	}
	return
}

// Numeric-only subquery of the actual model relation. GORM builds it through
// the original Query callbacks, retaining all installed privacy/evaluation and
// asset/source predicates. No model is scanned or AfterFind impersonated here.
func d1OuterMeasuredSource(db *gorm.DB, ctx context.Context, kind types.NativeWikiNamespaceD1Kind, id string, tenant *uint64) *gorm.DB {
	table, predicate, _, _, size, bad := d1OuterRecipe(kind, tenant)
	args := []any{id}
	if tenant != nil {
		args = append(args, *tenant)
	}
	source := db.WithContext(ctx).Unscoped()
	if kind == types.NativeWikiNamespaceD1KnowledgeBase {
		source = source.Model(&types.KnowledgeBase{})
	} else {
		source = source.Model(&types.Knowledge{})
	}
	version := table + ".updated_at"
	return source.Select(size+` AS n,`+bad+` AS bad,CASE WHEN COALESCE(octet_length(`+version+`),0)<=128 THEN CAST(`+version+` AS BLOB) ELSE NULL END AS raw_version,CASE WHEN COALESCE(octet_length(`+version+`),0)>128 THEN 129 ELSE COALESCE(octet_length(`+version+`),0) END AS version_length,CASE typeof(`+version+`) WHEN 'null' THEN 1 WHEN 'text' THEN 2 WHEN 'blob' THEN 3 WHEN 'integer' THEN 4 WHEN 'real' THEN 5 ELSE 0 END AS version_class`).Where(predicate, args...).Order(table + ".id ASC").Limit(1)
}

const d1OuterWholeGate = `EXISTS(SELECT 1 FROM (SELECT COUNT(*) AS c,COALESCE(MAX(n),0) AS mx,COALESCE(SUM(n),0) AS total,COALESCE(SUM(bad),0) AS bad FROM (?) AS measured) gate WHERE gate.c=? AND gate.mx=? AND gate.total=? AND gate.bad=0 AND gate.mx<=?)`

func d1OuterZeroFence(db *gorm.DB, ctx context.Context, t types.NativeWikiNamespaceD1Terminal, kind types.NativeWikiNamespaceD1Kind, id string, tenant *uint64) (types.NativeWikiNamespaceD1Predicate, error) {
	if err := t.HeaderBegin(); err != nil {
		return types.NativeWikiNamespaceD1Predicate{}, err
	}
	h := types.NativeWikiNamespaceD1Header{Kind: kind}
	rows, cause := db.WithContext(ctx).Table("(?) AS measured", d1OuterMeasuredSource(db, ctx, kind, id, tenant)).Select("COUNT(*)").Rows()
	if cause == nil {
		var count int64
		if !rows.Next() {
			cause = errors.Join(types.ErrNativeWikiNamespaceD1, rows.Err())
		} else {
			cause = rows.Scan(&count)
		}
		if count < 0 || rows.Next() {
			cause = errors.Join(cause, types.ErrNativeWikiNamespaceD1)
		} else {
			h.Count = uint64(count)
		}
		cause = errors.Join(cause, rows.Close(), rows.Err())
	}
	p, err := t.HeaderDone(h, cause)
	return p, errors.Join(cause, err)
}

func d1OuterMeasure(db *gorm.DB, ctx context.Context, kind types.NativeWikiNamespaceD1Kind, id string, tenant *uint64) (header types.NativeWikiNamespaceD1Header, result error) {
	header.Kind = kind
	source := d1OuterMeasuredSource(db, ctx, kind, id, tenant)
	rows, err := db.WithContext(ctx).Table("(?) AS measured", source).Select(`COUNT(*) AS n_count,COALESCE(MAX(n),0) AS max_row_bytes,COALESCE(SUM(n),0) AS total_bytes,COALESCE(SUM(bad),0) AS bad_types,MAX(raw_version) AS raw_version,COALESCE(MAX(version_length),0) AS version_length,COALESCE(MAX(version_class),0) AS version_class`).Rows()
	if err != nil {
		return header, err
	}
	defer func() { result = errors.Join(result, rows.Close(), rows.Err()) }()
	if !rows.Next() {
		return header, errors.Join(types.ErrNativeWikiNamespaceD1, rows.Err())
	}
	var count, max, total, badTypes, length, class int64
	var raw []byte
	if err = rows.Scan(&count, &max, &total, &badTypes, &raw, &length, &class); err != nil {
		return header, err
	}
	if count < 0 || max < 0 || total < 0 || badTypes < 0 || length < 0 || length > 129 || class < 0 || class > 5 || len(raw) > 128 {
		return header, types.ErrNativeWikiNamespaceD1
	}
	header.Count = uint64(count)
	header.MaxRowBytes = uint64(max)
	header.TotalBytes = uint64(total)
	header.BadTypes = uint64(badTypes)
	header.VersionLength = uint8(length)
	header.VersionClass = uint8(class)
	copy(header.Version[:], raw)
	if rows.Next() {
		return header, types.ErrNativeWikiNamespaceD1
	}
	return header, rows.Err()
}

func d1OuterHeader(db *gorm.DB, ctx context.Context, kind types.NativeWikiNamespaceD1Kind, id string, tenant *uint64) (types.NativeWikiNamespaceD1Terminal, types.NativeWikiNamespaceD1Header, types.NativeWikiNamespaceD1Predicate, error) {
	var zero types.NativeWikiNamespaceD1Header
	var noPredicate types.NativeWikiNamespaceD1Predicate
	t, err := types.CheckNativeWikiNamespaceD1RepositoryRead(db, ctx, kind)
	if err != nil {
		return nil, zero, noPredicate, err
	}
	if err = t.HeaderBegin(); err != nil {
		return nil, zero, noPredicate, err
	}
	h, cause := d1OuterMeasure(db, ctx, kind, id, tenant)
	p, err := t.HeaderDone(h, cause)
	if err != nil {
		return nil, h, noPredicate, errors.Join(cause, err)
	}
	if h.Count == 0 {
		p, err = d1OuterZeroFence(db, ctx, t, kind, id, tenant)
		if err != nil {
			return nil, h, noPredicate, err
		}
	}
	return t, h, p, nil
}

func d1OuterVersionGate(table string, h types.NativeWikiNamespaceD1Header) (string, []any) {
	classes := [...]string{"", "null", "text", "blob", "integer", "real"}
	var raw any
	if h.VersionClass != types.NativeWikiNamespaceD1VersionNull {
		raw = h.Version[:h.VersionLength]
	}
	return `typeof(` + table + `.updated_at)=? AND CASE WHEN COALESCE(octet_length(` + table + `.updated_at),0)<=128 THEN CAST(` + table + `.updated_at AS BLOB) ELSE NULL END IS ?`, []any{classes[h.VersionClass], raw}
}

func (r *nativeNDocumentRead) readD1Document(ctx context.Context, id string, tenant *uint64) (*types.Knowledge, error) {
	kind := types.NativeWikiNamespaceD1Document
	t, h, p, err := d1OuterHeader(r.frame, ctx, kind, id, tenant)
	if err != nil {
		return nil, err
	}
	if err = t.MaterialBegin(p); err != nil {
		return nil, err
	}
	table, predicate, _, projection, _, _ := d1OuterRecipe(kind, tenant)
	args := []any{id}
	if tenant != nil {
		args = append(args, *tenant)
	}
	gateArgs := []any{d1OuterMeasuredSource(r.frame, ctx, kind, id, tenant), h.Count, h.MaxRowBytes, h.TotalBytes, p.RowLimit}
	query := r.frame.WithContext(ctx).Model(&types.Knowledge{}).Unscoped().Select(projection).Where(predicate, args...).Where(d1OuterWholeGate, gateArgs...)
	if h.Count > 0 {
		gate, vargs := d1OuterVersionGate(table, h)
		query = query.Where(gate, vargs...)
	}
	var row types.Knowledge
	read := query.First(&row)
	cause := read.Error
	if cause == nil && uint64(read.RowsAffected) != h.Count {
		cause = fmt.Errorf("%w: document count drift", types.ErrNativeWikiNamespaceD1)
	}
	if cause == nil && h.Count == 0 {
		cause = types.ErrNativeWikiNamespaceD1
	}
	if err = t.MaterialDone(cause); err != nil {
		return nil, errors.Join(cause, err)
	}
	if errors.Is(cause, gorm.ErrRecordNotFound) {
		return nil, ErrKnowledgeNotFound
	}
	if cause != nil {
		return nil, cause
	}
	return &row, nil
}

func d1ClockRecipe(kind types.NativeWikiNamespaceD1Kind, entries bool) (table, predicate, tail, size, bad string) {
	switch kind {
	case types.NativeWikiNamespaceD1KnowledgeBaseClock:
		table = "knowledge_base_content_clocks clock"
		predicate = "clock.knowledge_base_id=?"
		tail = " LIMIT 2"
		size = "COALESCE(octet_length(clock.changed_at),0)"
		bad = "CASE WHEN typeof(clock.changed_at) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END"
	case types.NativeWikiNamespaceD1KnowledgeBaseAddition:
		table = "knowledges k JOIN knowledge_bases selected_kb ON selected_kb.id=k.knowledge_base_id AND selected_kb.tenant_id=k.tenant_id"
		predicate = "selected_kb.id=? AND k.deleted_at IS NULL AND " + nativeContentClockVisibility(entries)
		tail = " ORDER BY k.created_at DESC LIMIT 1"
		size = "COALESCE(octet_length(k.created_at),0)"
		bad = "CASE WHEN typeof(k.created_at) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END"
	}
	return
}

func (r *nativeNKBRead) d1ClockHeader(ctx context.Context, id string, kind types.NativeWikiNamespaceD1Kind) (string, []any, error) {
	table, predicate, tail, size, bad := d1ClockRecipe(kind, r.entries)
	if table == "" {
		return "", nil, types.ErrNativeWikiNamespaceD1
	}
	t, err := types.CheckNativeWikiNamespaceD1RepositoryRead(r.frame, ctx, kind)
	if err != nil {
		return "", nil, err
	}
	p, h, err := d1BasicHeader(r.frame, ctx, t, kind, d1BasicHeaderSQL(size, bad, table, predicate, tail), []any{id})
	if err != nil {
		return "", nil, err
	}
	if h.Count == 0 {
		p, _, err = d1BasicZeroFence(r.frame, ctx, t, kind, d1BasicZeroFenceSQL(table, predicate, tail), []any{id})
		if err != nil {
			return "", nil, err
		}
	}
	// These are metadata for aliases consumed by the real outer model query.
	// There is no invented alias fetch or MaterialDone success callback here.
	return d1BasicWholeGateSQL(size, bad, table, predicate, tail), []any{id, h.Count, h.MaxRowBytes, h.TotalBytes, p.RowLimit}, nil
}

func (r *nativeNKBRead) readD1KB(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	kind := types.NativeWikiNamespaceD1KnowledgeBase
	t, h, p, err := d1OuterHeader(r.frame, ctx, kind, id, nil)
	if err != nil {
		return nil, err
	}
	table, predicate, _, projection, _, _ := d1OuterRecipe(kind, nil)
	query := r.frame.WithContext(ctx).Model(&types.KnowledgeBase{}).Unscoped()
	if h.Count > 0 {
		if r.clocks {
			gate, args, err := r.d1ClockHeader(ctx, id, types.NativeWikiNamespaceD1KnowledgeBaseClock)
			if err != nil {
				return nil, err
			}
			query = query.Where(gate, args...)
		}
		if r.documents {
			gate, args, err := r.d1ClockHeader(ctx, id, types.NativeWikiNamespaceD1KnowledgeBaseAddition)
			if err != nil {
				return nil, err
			}
			query = query.Where(gate, args...)
		}
	}
	if err = t.MaterialBegin(p); err != nil {
		return nil, err
	}
	if r.clocks || r.documents {
		clock, added := nativeContentClockExpressions(r.clocks, r.documents, r.entries)
		projection += "," + clock + " AS content_updated_at," + added + " AS latest_document_added_at"
	}
	query = query.Select(projection).Where(predicate, id).Where(d1OuterWholeGate, d1OuterMeasuredSource(r.frame, ctx, kind, id, nil), h.Count, h.MaxRowBytes, h.TotalBytes, p.RowLimit)
	if h.Count > 0 {
		gate, args := d1OuterVersionGate(table, h)
		query = query.Where(gate, args...)
	}
	var row types.KnowledgeBase
	read := query.First(&row)
	cause := read.Error
	if cause == nil && uint64(read.RowsAffected) != h.Count {
		cause = fmt.Errorf("%w: KB count drift", types.ErrNativeWikiNamespaceD1)
	}
	if cause == nil && h.Count == 0 {
		cause = types.ErrNativeWikiNamespaceD1
	}
	if err = t.MaterialDone(cause); err != nil {
		return nil, errors.Join(cause, err)
	}
	if errors.Is(cause, gorm.ErrRecordNotFound) {
		return nil, ErrKnowledgeBaseNotFound
	}
	if cause != nil {
		return nil, cause
	}
	return &row, nil
}
