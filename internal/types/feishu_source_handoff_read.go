package types

import (
	"encoding/json"
	"errors"
	"fmt"

	"gorm.io/gorm"
)

// VerifiedSourceHandoff identifies the published first import handed to the
// ordinary source pipeline. It is not a grant: private KB, document ACL and
// legacy source/revocation checks must still run. Exact personal publications
// and API/MCP callers retain their existing serving-proof path.
const nativeD1HandoffFrom = `
FROM knowledges k
JOIN feishu_personal_imports i ON i.knowledge_id=k.id AND i.kb_id=k.knowledge_base_id AND i.status='source_managed'
JOIN data_sources d ON d.id=i.id AND d.tenant_id=k.tenant_id
 AND d.knowledge_base_id=k.knowledge_base_id AND d.deleted_at IS NULL
JOIN feishu_personal_resources r ON r.import_id=i.id AND r.logical_knowledge_id=k.id
JOIN feishu_personal_attempts a ON a.id=r.current_attempt_id AND a.import_id=i.id
 AND a.logical_knowledge_id=k.id AND a.caller_tenant_id=k.tenant_id
JOIN task_pending_ops o ON o.tenant_id=k.tenant_id AND o.scope='personal_index_receipt'
 AND o.scope_id=k.id AND o.dedup_key='index-' || a.id AND o.op='verified'
WHERE k.id=? AND k.knowledge_base_id=? AND k.tenant_id=? AND k.deleted_at IS NULL
 AND k.channel='feishu_personal' AND k.parse_status=? AND k.enable_status='enabled'
 AND d.type IN ('feishu','feishu_drive','lark','lark_drive')
 AND d.legacy_access_state IN ('unmanaged','active','hold')
 AND a.status='obsolete' AND a.owner_nonce='' AND a.lease_until IS NULL AND r.active_version_id=''
 AND r.candidate_version_id=a.candidate_version_id AND a.candidate_version_id<>''
 AND NOT EXISTS(SELECT 1 FROM feishu_legacy_resources lr WHERE lr.knowledge_id=k.id)
 AND NOT EXISTS(SELECT 1 FROM task_pending_ops exact_receipt
 WHERE exact_receipt.scope=? AND exact_receipt.scope_id=k.id)
 AND EXISTS(SELECT 1 FROM tenant_members m JOIN users u ON u.id=m.user_id JOIN tenants t ON t.id=m.tenant_id
 WHERE m.user_id=? AND m.tenant_id=k.tenant_id AND m.role=? AND m.status='active' AND m.deleted_at IS NULL
 AND u.is_active AND u.deleted_at IS NULL AND t.status='active' AND t.deleted_at IS NULL)`
const nativeD1HandoffProjection = `SELECT k.metadata,k.file_hash,a.id AS attempt_id,a.manifest_hash,o.payload,i.id AS source_id`
const nativeD1HandoffMeasure = `SELECT COALESCE(octet_length(k.metadata),0)+COALESCE(octet_length(k.file_hash),0)+COALESCE(octet_length(a.id),0)+COALESCE(octet_length(a.manifest_hash),0)+COALESCE(octet_length(o.payload),0)+COALESCE(octet_length(i.id),0) AS n,CASE WHEN typeof(k.metadata) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END+CASE WHEN typeof(k.file_hash) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END+CASE WHEN typeof(a.id) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END+CASE WHEN typeof(a.manifest_hash) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END+CASE WHEN typeof(o.payload) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END+CASE WHEN typeof(i.id) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END AS bad` + nativeD1HandoffFrom + ` LIMIT 2`

func VerifiedSourceHandoff(db *gorm.DB, knowledge, kb string) (result bool, err error) {
	if db != nil && db.Statement != nil && db.Statement.Context != nil {
		if replaced, released, relErr := nativeReleasedWalkDB(db, releasedSlotHandoff, NativeWikiNamespaceD1ReleasedHandoff); released {
			if relErr != nil {
				err = relErr
				return false, err
			}
			db = replaced
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedHandoff, knowledge, kb)
			if rootErr != nil {
				err = rootErr
				return false, err
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedHandoff, &err)
			}
		} else if m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker); m != nil && m.d1Released != nil {
			db = db.Session(&gorm.Session{NewDB: true, Context: db.Statement.Context})
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedHandoff, knowledge, kb)
			if rootErr != nil {
				err = rootErr
				return false, err
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedHandoff, &err)
			}
		}
	}

	started, beginErr := beginNativeNBusiness(db, knowledge, kb, NativeWikiNamespaceNHandoffBusiness)
	if beginErr != nil {
		return false, beginErr
	}
	if started {
		defer finishNativeNBusiness(db, knowledge, kb, NativeWikiNamespaceNHandoffBusiness, &err)
	}

	tenant := WorkspaceWebReadTenant(db.Statement.Context)
	effective, ok := TenantIDFromContext(db.Statement.Context)
	if tenant == 0 || !ok || effective != tenant {
		return false, nil
	}
	if replaced, released, relErr := nativeReleasedWalkDB(db, releasedSlotHandoffBody, NativeWikiNamespaceD1ReleasedHandoff); released {
		if relErr != nil {
			return false, relErr
		}
		if admitErr := admitNativeReleasedBodyView(replaced, NativeWikiNamespaceD1ReleasedHandoff); admitErr != nil {
			return false, admitErr
		}
		db = replaced
	} else {
		db = db.Session(&gorm.Session{NewDB: true, Context: db.Statement.Context})
	}
	var rows []struct {
		Metadata                                    JSON
		FileHash, AttemptID, ManifestHash, SourceID string
		Payload                                     json.RawMessage
	}
	caller := CallerFromContext(db.Statement.Context)
	if err = beginNativeNRead(db, kb, NativeWikiNamespaceNHandoffSQL); err != nil {
		return false, err
	}
	args := []any{knowledge, kb, tenant, ParseStatusCompleted, PersonalExactReceiptScope, caller.UserID, caller.Role}
	query := nativeD1HandoffProjection + nativeD1HandoffFrom + ` LIMIT 2`
	var terminal NativeWikiNamespaceD1Terminal
	var header NativeWikiNamespaceD1Header
	selected := nativeD1ReadIssued(db)
	if err == nil && selected {
		terminal, err = CheckNativeWikiNamespaceD1RepositoryRead(db, db.Statement.Context, NativeWikiNamespaceD1SourceHandoff)
		if err == nil {
			err = terminal.HeaderBegin()
		}
		if err == nil {
			h, cause := nativeD1HandoffHeader(db, knowledge, kb, false)
			header = h
			p, terminalErr := terminal.HeaderDone(h, cause)
			err = errors.Join(cause, terminalErr)
			if err == nil && h.Count == 0 {
				err = terminal.HeaderBegin()
				if err == nil {
					f, fenceCause := nativeD1HandoffHeader(db, knowledge, kb, true)
					p, terminalErr = terminal.HeaderDone(f, fenceCause)
					err = errors.Join(fenceCause, terminalErr)
				}
			}
			if err == nil {
				err = terminal.MaterialBegin(p)
			}
			if err == nil {
				aggregate := `SELECT COUNT(*) AS c,COALESCE(MAX(n),0) AS mx,COALESCE(SUM(n),0) AS total,COALESCE(SUM(bad),0) AS bad FROM (` + nativeD1HandoffMeasure + `) measured`
				query = nativeD1HandoffProjection + nativeD1HandoffFrom + ` AND EXISTS(SELECT 1 FROM (` + aggregate + `) gate WHERE gate.c=? AND gate.mx=? AND gate.total=? AND gate.bad=0 AND gate.mx<=?) LIMIT 2`
				original := append([]any(nil), args...)
				args = append(args, original...)
				args = append(args, h.Count, h.MaxRowBytes, h.TotalBytes, p.RowLimit)
			}
		}
	}
	if err == nil {
		read := db.Raw(query, args...).Scan(&rows)
		err = read.Error
		if selected {
			if err == nil && uint64(read.RowsAffected) != header.Count {
				err = fmt.Errorf("%w: handoff count drift", ErrNativeWikiNamespaceD1)
			}
			err = errors.Join(err, terminal.MaterialDone(err))
		}
	}

	err = endNativeNRead(db, kb, NativeWikiNamespaceNHandoffSQL, err)
	if err != nil {
		return false, err
	}
	if len(rows) != 1 {
		return false, nil
	}
	// Match the persisted handoff binding without relying on JSON SQL dialects.
	var metadata map[string]any
	var receipt struct {
		Version     int    `json:"payload_version"`
		KnowledgeID string `json:"knowledge_id"`
		AttemptID   string `json:"attempt_id"`
		Manifest    string `json:"manifest_sha256"`
		FileHash    string `json:"file_hash"`
		Chunks      int    `json:"text_chunks"`
		Vectors     bool   `json:"pg_vector_rows_verified"`
		BM25        bool   `json:"bm25_document_readback"`
	}
	row := rows[0]
	if json.Unmarshal(row.Metadata, &metadata) != nil || json.Unmarshal(row.Payload, &receipt) != nil {
		return false, nil
	}
	valid := row.SourceID != "" && metadata["datasource_id"] == row.SourceID &&
		metadata["feishu_mvp_attempt"] == row.AttemptID && metadata["feishu_manifest_sha256"] == row.ManifestHash &&
		receipt.Version == 1 && receipt.KnowledgeID == knowledge && receipt.AttemptID == row.AttemptID &&
		receipt.Manifest != "" && receipt.Manifest == row.ManifestHash &&
		receipt.FileHash != "" && receipt.FileHash == row.FileHash &&
		receipt.Chunks > 0 && receipt.Vectors && receipt.BM25
	if valid {
		if err = nativeNHandoffVerified(db, NativeWikiNamespaceNBinding{ID: knowledge, KB: kb, Tenant: tenant, Source: row.SourceID, Attempt: row.AttemptID, Manifest: row.ManifestHash, FileHash: row.FileHash}); err != nil {
			return false, err
		}
	}
	return valid, nil
}

func nativeD1HandoffHeader(db *gorm.DB, id, kb string, fence bool) (h NativeWikiNamespaceD1Header, result error) {
	h.Kind = NativeWikiNamespaceD1SourceHandoff
	query := `SELECT COUNT(*),COALESCE(MAX(n),0),COALESCE(SUM(n),0),COALESCE(SUM(bad),0) FROM (` + nativeD1HandoffMeasure + `) measured`
	if fence {
		query = `SELECT COUNT(*) FROM (SELECT 1` + nativeD1HandoffFrom + ` LIMIT 2)`
	}
	caller := CallerFromContext(db.Statement.Context)
	rows, err := db.Raw(query, id, kb, WorkspaceWebReadTenant(db.Statement.Context), ParseStatusCompleted, PersonalExactReceiptScope, caller.UserID, caller.Role).Rows()
	if err != nil {
		return h, err
	}
	defer func() { result = errors.Join(result, rows.Close(), rows.Err()) }()
	if !rows.Next() {
		return h, errors.Join(ErrNativeWikiNamespaceD1, rows.Err())
	}
	var count, max, total, bad int64
	if fence {
		err = rows.Scan(&count)
	} else {
		err = rows.Scan(&count, &max, &total, &bad)
	}
	if err != nil {
		return h, err
	}
	if count < 0 || max < 0 || total < 0 || bad < 0 {
		return h, ErrNativeWikiNamespaceD1
	}
	h.Count, h.MaxRowBytes, h.TotalBytes, h.BadTypes = uint64(count), uint64(max), uint64(total), uint64(bad)
	if rows.Next() {
		return h, ErrNativeWikiNamespaceD1
	}
	return h, rows.Err()
}
