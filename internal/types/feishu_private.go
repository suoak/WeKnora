package types

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrPrivateKnowledgeBase denies access outside a private KB's persisted owner.
var ErrPrivateKnowledgeBase = errors.New("private_knowledge_base_forbidden")

type privateKBCreationKey struct{}

// WithPrivateKBCreation requests an atomic owner marker for a newly created KB.
func WithPrivateKBCreation(ctx context.Context, owner string) context.Context {
	return context.WithValue(ctx, privateKBCreationKey{}, owner)
}

// PrivateKBCreationOwner reads the internal atomic-creation request.
func PrivateKBCreationOwner(ctx context.Context) string {
	owner, _ := ctx.Value(privateKBCreationKey{}).(string)
	return owner
}

// PrivateKBReadUser returns a consistent authenticated human identity. Other
// principal types and contradictory caller contexts cannot inherit its access.
func PrivateKBReadUser(ctx context.Context) string {
	user, ok := UserIDFromContext(ctx)
	if !ok || IsSyntheticUserID(user) || CallerFromContext(ctx).UserID != user {
		return ""
	}
	principal, ok := PrincipalFromContext(ctx)
	if !ok || principal.Type != PrincipalWebUser || principal.ID != user {
		return ""
	}
	return user
}

const privateKBGuard = "knowhub.private_kb_guard"

type privateKBPlugin struct {
	evaluation evaluationCorpusSchema
	private    bool
}

func (privateKBPlugin) Name() string { return privateKBGuard }
func (p privateKBPlugin) Initialize(db *gorm.DB) error {
	filter := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		base, table := resourceQueryIdentity(tx)
		column := "knowledge_base_id"
		switch base {
		case "knowledge_bases":
			column = "id"
		case "knowledges",
			"chunks",
			"embeddings",
			"lite_embeddings",
			"wiki_pages",
			"wiki_page_revisions",
			"wiki_folders",
			"wiki_page_issues":
		default:
			return
		}
		if p.private {
			tx.Statement.AddClause(
				clause.Where{
					Exprs: []clause.Expression{
						privateKBReadExpression(tx.Statement.Context, clause.Column{Table: table, Name: column}),
					},
				},
			)
		}
		if predicate := EvaluationCorpusSQL(tx, "?", "?", "?"); predicate != "" {
			tenant, kb := EvaluationCorpusAccess(tx.Statement.Context)
			tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{clause.Expr{
				SQL: predicate, Vars: []any{clause.Column{Table: table, Name: column}, kb, tenant},
			}}})
		}
	}
	if err := db.Callback().Query().Before("gorm:query").Register(privateKBGuard, filter); err != nil {
		return err
	}
	return db.Callback().Row().Before("gorm:row").Register(privateKBGuard, filter)
}

// privateKBReadExpression shares the persisted owner decision with derived
// source queries; source KBs must not inherit a page KB's broader permission.
func privateKBReadExpression(ctx context.Context, column clause.Column) clause.Expr {
	alias := assetPredicatePrefix(column.Table) + "private"
	return clause.Expr{
		SQL: "NOT EXISTS (SELECT 1 FROM feishu_private_kbs " + alias +
			" WHERE " + alias + ".kb_id = ? AND " + alias + ".owner_id <> ?)",
		Vars: []any{column, PrivateKBReadUser(ctx)},
	}
}

// EnablePrivateKBGuards installs privacy checks that remain active with V2 disabled.
func EnablePrivateKBGuards(db *gorm.DB) *gorm.DB {
	if _, ok := db.Plugins[privateKBGuard]; !ok {
		schema, err := probeEvaluationCorpusSchema(db)
		if err != nil {
			panic("cannot inspect evaluation isolation metadata")
		}
		if err := db.Use(privateKBPlugin{evaluation: schema, private: true}); err != nil {
			panic("cannot install private KB guards")
		}
	}
	return db.Session(&gorm.Session{NewDB: true})
}

// PrivateKBGuardsEnabled reports whether persisted privacy state is protected.
func PrivateKBGuardsEnabled(db *gorm.DB) bool {
	if db == nil || db.Config == nil {
		return false
	}
	guard, ok := db.Plugins[privateKBGuard].(privateKBPlugin)
	return ok && guard.private
}

// PrivateKBOwner loads the persisted owner; an ordinary KB has no private owner.
func PrivateKBOwner(db *gorm.DB, kb string) (result string, err error) {
	if db != nil && db.Statement != nil && db.Statement.Context != nil {
		if replaced, released, relErr := nativeReleasedWalkDB(db, releasedSlotOwner, NativeWikiNamespaceD1ReleasedOwner); released {
			if relErr != nil {
				tok := NativeEnabledReleasedTokenOf(db.Statement.Context)
				_, issued, rel := releasedIssuedView(db)
				if tok != nil {
					tok.mu.Lock()
					_, inMap := tok.issued[db]
					println("PROBE owner walkdb err tok!=nil rel", rel, "issued", issued, "inMap", inMap, "active", tok.active, "stmtdb", db.Statement.DB == db)
					tok.mu.Unlock()
				}
				println("PROBE owner walkdb err", relErr.Error())
				err = relErr
				return "", err
			}
			db = replaced
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedOwner, "", kb)
			println("PROBE owner begin", owned, rootErr != nil)
			if rootErr != nil {
				println("PROBE owner begin err", rootErr.Error())
				err = rootErr
				return "", err
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedOwner, &err)
			}
		} else if m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker); m != nil && m.d1Released != nil {
			db = db.Session(&gorm.Session{NewDB: true, Context: db.Statement.Context})
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedOwner, "", kb)
			if rootErr != nil {
				err = rootErr
				return "", err
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedOwner, &err)
			}
		}
	}

	started, beginErr := beginNativeNBusiness(db, "", kb, NativeWikiNamespaceNOwnerBusiness)
	if beginErr != nil {
		return "", beginErr
	}
	if started {
		defer finishNativeNBusiness(db, "", kb, NativeWikiNamespaceNOwnerBusiness, &err)
	}

	if err := checkNativeWikiKBPresence(db); err != nil {
		return "", err
	}
	if started {
		defer finishNativeNPrivateOwner(db, kb, &result, &err)
	}
	if !PrivateKBGuardsEnabled(db) {
		return "", nil
	}
	load := func() (string, error) {
		if err := beginNativeWikiKBStep(db, kb, NativeWikiKBPrivateOwner); err != nil {
			return "", err
		}
		var owner string
		var err error
		if nativeD1ReadIssued(db) {
			owner, err = readNativePrivateOwner(db, kb)
		} else {
			err = db.Raw("SELECT owner_id FROM feishu_private_kbs WHERE kb_id=?", kb).Scan(&owner).Error
		}
		err = endNativeWikiKBStep(db, kb, NativeWikiKBPrivateOwner, err)
		return owner, err
	}
	if db.Statement != nil && db.Statement.Context != nil {
		return readPrivateKBOwnerFact(db.Statement.Context, db.ConnPool, kb, load)
	}
	return load()
}

const nativeD1OwnerAggregate = `SELECT COUNT(*) AS n_count,COALESCE(MAX(n),0) AS max_bytes,COALESCE(SUM(n),0) AS total_bytes,COALESCE(SUM(bad),0) AS bad_types
FROM (SELECT COALESCE(octet_length(owner_id),0) AS n,CASE WHEN typeof(owner_id) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END AS bad
FROM feishu_private_kbs WHERE kb_id=? LIMIT 2) measured`

func nativeD1PrivateOwnerHeader(db *gorm.DB, kb string, fence bool) (header NativeWikiNamespaceD1Header, result error) {
	header.Kind = NativeWikiNamespaceD1PrivateOwner
	query := nativeD1OwnerAggregate
	if fence {
		query = `SELECT COUNT(*) FROM (SELECT 1 FROM feishu_private_kbs WHERE kb_id=? LIMIT 2)`
	}
	rows, err := db.Raw(query, kb).Rows()
	if err != nil {
		return header, err
	}
	defer func() { result = errors.Join(result, rows.Close(), rows.Err()) }()
	if !rows.Next() {
		return header, errors.Join(ErrNativeWikiNamespaceD1, rows.Err())
	}
	var count, max, total, bad int64
	if fence {
		err = rows.Scan(&count)
	} else {
		err = rows.Scan(&count, &max, &total, &bad)
	}
	if err != nil {
		return header, err
	}
	if count < 0 || max < 0 || total < 0 || bad < 0 {
		return header, ErrNativeWikiNamespaceD1
	}
	header.Count = uint64(count)
	header.MaxRowBytes = uint64(max)
	header.TotalBytes = uint64(total)
	header.BadTypes = uint64(bad)
	if rows.Next() {
		return header, ErrNativeWikiNamespaceD1
	}
	return header, rows.Err()
}

func readNativePrivateOwner(db *gorm.DB, kb string) (string, error) {
	selected, err := NativeWikiNamespaceD1Selected(db, db.Statement.Context)
	if err != nil {
		return "", err
	}
	if !selected {
		return "", ErrNativeWikiNamespaceD1
	}
	t, err := CheckNativeWikiNamespaceD1RepositoryRead(db, db.Statement.Context, NativeWikiNamespaceD1PrivateOwner)
	if err != nil {
		return "", err
	}
	if err = t.HeaderBegin(); err != nil {
		return "", err
	}
	h, cause := nativeD1PrivateOwnerHeader(db, kb, false)
	p, err := t.HeaderDone(h, cause)
	if err != nil {
		return "", errors.Join(cause, err)
	}
	if h.Count == 0 {
		if err = t.HeaderBegin(); err != nil {
			return "", err
		}
		f, cause := nativeD1PrivateOwnerHeader(db, kb, true)
		p, err = t.HeaderDone(f, cause)
		if err != nil {
			return "", errors.Join(cause, err)
		}
	}
	if err = t.MaterialBegin(p); err != nil {
		return "", err
	}
	var owner string
	read := db.Raw(`SELECT owner_id FROM feishu_private_kbs WHERE kb_id=? AND EXISTS(SELECT 1 FROM (`+nativeD1OwnerAggregate+`) gate
WHERE gate.n_count=? AND gate.max_bytes=? AND gate.total_bytes=? AND gate.bad_types=0 AND gate.max_bytes<=?) LIMIT 2`, kb, kb, h.Count, h.MaxRowBytes, h.TotalBytes, p.RowLimit).Scan(&owner)
	cause = read.Error
	if cause == nil && uint64(read.RowsAffected) != h.Count {
		cause = fmt.Errorf("%w: owner material count drift", ErrNativeWikiNamespaceD1)
	}
	if err = t.MaterialDone(cause); err != nil {
		return "", errors.Join(cause, err)
	}
	return owner, cause
}

// CheckPrivateKBRead rejects callers other than the persisted human owner.
func CheckPrivateKBRead(db *gorm.DB, knowledge, kb string) (err error) {
	if db != nil && db.Statement != nil && db.Statement.Context != nil {
		if replaced, released, relErr := nativeReleasedWalkDB(db, releasedSlotPrivate, NativeWikiNamespaceD1ReleasedPrivate); released {
			if relErr != nil {
				println("PROBE priv walkdb err", relErr.Error())
				err = relErr
				return err
			}
			db = replaced
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedPrivate, knowledge, kb)
			println("PROBE priv begin", owned, rootErr != nil, "kb", kb)
			if rootErr != nil {
				println("PROBE priv begin err", rootErr.Error())
				err = rootErr
				return err
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedPrivate, &err)
			}
		} else if m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker); m != nil && m.d1Released != nil {
			db = db.Session(&gorm.Session{NewDB: true, Context: db.Statement.Context})
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedPrivate, knowledge, kb)
			if rootErr != nil {
				err = rootErr
				return err
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedPrivate, &err)
			}
		}
	}

	started, beginErr := beginNativeNBusiness(db, knowledge, kb, NativeWikiNamespaceNPrivateBusiness)
	if beginErr != nil {
		println("PROBE priv nbusiness begin err", beginErr.Error())
		return beginErr
	}
	println("PROBE priv nbusiness started", started)
	if started {
		defer finishNativeNBusiness(db, knowledge, kb, NativeWikiNamespaceNPrivateBusiness, &err)
	}

	if err := checkNativeWikiKBSourceShape(db, knowledge); err != nil {
		println("PROBE priv shape err", err.Error())
		return err
	}
	if _, ok := db.Plugins[privateKBGuard]; !ok {
		return nil
	}
	if kb == "" && knowledge != "" {
		if err := db.Raw("SELECT knowledge_base_id FROM knowledges WHERE id=?", knowledge).Scan(&kb).Error; err != nil {
			return err
		}
	}
	if kb == "" {
		return nil
	}
	if err := CheckEvaluationCorpusRead(db, kb); err != nil {
		println("PROBE priv eval err", err.Error())
		return err
	}
	owner, err := PrivateKBOwner(db, kb)
	if err != nil { println("PROBE priv owner err", err.Error()) }
	println("PROBE priv owner err?", err != nil, "owner", owner)
	if err != nil {
		return err
	}
	if owner == "" {
		return nil
	}
	if PrivateKBReadUser(db.Statement.Context) != owner {
		return ErrPrivateKnowledgeBase
	}
	metadata, metadataOnly := db.Statement.Context.Value(legacyKBAdminMetadataKey{}).(string)
	if metadataOnly && knowledge == "" && metadata == kb {
		recordPrivateMetadataRead(db.Statement.Context, kb)
	} else {
		recordLegacyRead(db.Statement.Context, kb)
	}
	return nil
}
