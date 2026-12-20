package types

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Tencent/WeKnora/internal/assetlifecycle/wikiref"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrAssetNotVisible is a lifecycle denial, independent of source and document ACL.
var ErrAssetNotVisible = errors.New("knowledge asset is not active")

// ErrAssetPurgeDisabled protects formal knowledge from unapproved physical destruction.
var ErrAssetPurgeDisabled = errors.New("permanent knowledge asset destruction is disabled")

const assetLifecyclePluginName = "knowhub.asset_lifecycle_read"

// Ownership is part of observed authority even when the numeric lifecycle
// version is unchanged. Knowledge IDs alone cannot carry a previous KB grant.
type assetReadVersion struct {
	TenantID uint64
	KBID     string
	Version  int64
}

// WithAssetReadScope preserves an existing response/worker ledger or creates
// one for direct service calls. It records provenance and grants no authority.
func WithAssetReadScope(ctx context.Context) context.Context {
	if scope, ok := ctx.Value(legacyReadScopeContextKey).(*legacyReadScope); ok && scope != nil {
		return ctx
	}
	return WithLegacyReadScope(ctx)
}

type assetLifecyclePlugin struct{}

func (assetLifecyclePlugin) Name() string { return assetLifecyclePluginName }

func (assetLifecyclePlugin) Initialize(db *gorm.DB) error {
	filter := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		table, qualifier := assetQueryScope(tx)
		prefix := assetPredicatePrefix(qualifier)
		var predicate string
		var arguments []any
		switch table {
		case "knowledges":
			predicate = fmt.Sprintf(`%[1]s.deleted_at IS NULL AND NOT EXISTS(
SELECT 1 FROM knowledge_asset_lifecycles %[2]sa WHERE %[2]sa.tenant_id=%[1]s.tenant_id
AND %[2]sa.knowledge_id=%[1]s.id AND %[2]sa.state<>'active')`, qualifier, prefix)
			_, alias := resourceQueryIdentity(tx)
			source, err := AssetSourceReadPredicate(tx, alias)
			if err != nil {
				_ = tx.AddError(err)
				return
			}
			predicate += " AND (" + source.SQL + ")"
		case "chunks":
			source, err := AssetSourceReadPredicate(tx, prefix+"k")
			if err != nil {
				_ = tx.AddError(err)
				return
			}
			predicate = fmt.Sprintf(`EXISTS(SELECT 1 FROM knowledges %[2]sk WHERE %[2]sk.id=%[1]s.knowledge_id
AND %[2]sk.tenant_id=%[1]s.tenant_id AND %[2]sk.deleted_at IS NULL AND (%[3]s)) AND
NOT EXISTS(SELECT 1 FROM knowledge_asset_lifecycles %[2]sa WHERE %[2]sa.tenant_id=%[1]s.tenant_id
AND %[2]sa.knowledge_id=%[1]s.knowledge_id AND %[2]sa.state<>'active')`, qualifier, prefix, source.SQL)
		case "wiki_pages":
			_, alias := resourceQueryIdentity(tx)
			visible, err := WikiPageReadPredicate(tx, alias)
			if err != nil {
				_ = tx.AddError(err)
				return
			}
			tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{visible}})
			return
		case "wiki_page_revisions":
			// Legacy revisions carry no source refs. Neither a document restore
			// nor a proof for the current page proves any historical body safe.
			predicate = fmt.Sprintf(`NOT EXISTS(
SELECT 1 FROM knowledge_asset_wiki_holds %[2]sh
WHERE %[2]sh.tenant_id=%[1]s.tenant_id AND %[2]sh.page_id=%[1]s.page_id)`, qualifier, prefix)
		default:
			return
		}
		tx.Statement.AddClause(clause.Where{Exprs: []clause.Expression{clause.Expr{SQL: predicate, Vars: arguments}}})
	}
	if err := db.Callback().Query().Before("gorm:query").Register(assetLifecyclePluginName, filter); err != nil {
		return err
	}
	if err := db.Callback().Row().Before("gorm:row").Register(assetLifecyclePluginName, filter); err != nil {
		return err
	}
	write := func(tx *gorm.DB) {
		if tx.Statement == nil {
			return
		}
		id, _, scoped := AssetTaskFence(tx.Statement.Context)
		if !scoped || id == "" {
			return
		}
		table, _ := assetQueryScope(tx)
		if table != "knowledges" && table != "chunks" && table != "wiki_pages" &&
			!strings.HasPrefix(table, "embeddings") {
			return
		}
		if err := CheckAssetDocumentRead(tx.Session(&gorm.Session{NewDB: true}), id, ""); err != nil {
			_ = tx.AddError(err)
		}
	}
	if err := db.Callback().Create().Before("gorm:create").Register(assetLifecyclePluginName, write); err != nil {
		return err
	}
	if err := db.Callback().Update().Before("gorm:update").Register(assetLifecyclePluginName, write); err != nil {
		return err
	}
	return db.Callback().Delete().Before("gorm:delete").Register(assetLifecyclePluginName, write)
}

// EnableAssetLifecycleGuards installs visibility checks on a migrated database.
// Neither internal source-sync contexts nor Unscoped confer a read exemption.
func EnableAssetLifecycleGuards(db *gorm.DB) (*gorm.DB, error) {
	if !AssetLifecycleGuardsEnabled(db) {
		if err := db.Use(assetLifecyclePlugin{}); err != nil {
			return nil, err
		}
	}
	return db.Session(&gorm.Session{NewDB: true}), nil
}

// AssetLifecycleGuardsEnabled is a database property, never a request flag.
func AssetLifecycleGuardsEnabled(db *gorm.DB) bool {
	if db == nil || db.Config == nil {
		return false
	}
	_, enabled := db.Plugins[assetLifecyclePluginName]
	return enabled
}

// CheckAssetObservedVersions prevents a trash/restore cycle from validating an
// earlier response merely because the asset is active again by output time.
func CheckAssetObservedVersions(db *gorm.DB) (err error) {
	if !AssetLifecycleGuardsEnabled(db) {
		return nil
	}
	scope, ok := db.Statement.Context.Value(legacyReadScopeContextKey).(*legacyReadScope)
	if !ok {
		return nil
	}
	scope.mu.Lock()
	if scope.assetConflict {
		scope.mu.Unlock()
		return ErrAssetTaskSuperseded
	}
	observed := make(map[string]assetReadVersion, len(scope.assetVersions))
	for id, version := range scope.assetVersions {
		observed[id] = version
	}
	scope.mu.Unlock()
	if len(observed) == 0 {
		return nil
	}
	ids := make([]string, 0, len(observed))
	for id := range observed {
		ids = append(ids, id)
	}
	if db != nil && db.Statement != nil && db.Statement.Context != nil {
		if replaced, released, relErr := nativeReleasedWalkDB(db, releasedSlotAssets, NativeWikiNamespaceD1ReleasedAssets); released {
			if relErr != nil {
				err = relErr
				return err
			}
			db = replaced
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedAssets, "", "")
			if rootErr != nil {
				err = rootErr
				return err
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedAssets, &err)
			}
		} else if m, _ := db.Statement.Context.Value(nativeNContextKey{}).(*nativeNMarker); m != nil && m.d1Released != nil {
			db = db.Session(&gorm.Session{NewDB: true, Context: db.Statement.Context})
			owned, rootErr := beginNativeD1Released(db, NativeWikiNamespaceD1ReleasedAssets, "", "")
			if rootErr != nil {
				err = rootErr
				return err
			}
			if owned {
				defer finishNativeD1Released(db, NativeWikiNamespaceD1ReleasedAssets, &err)
			}
		}
	}

	var rows []struct {
		ID       string
		TenantID uint64
		KBID     string
		Version  int64
	}
	source, err := AssetSourceReadPredicate(db, "k")
	if err != nil {
		return err
	}
	query := `SELECT k.id,k.tenant_id,k.knowledge_base_id AS kb_id,COALESCE(a.version,0) AS version
FROM knowledges k LEFT JOIN knowledge_asset_lifecycles a ON a.tenant_id=k.tenant_id AND a.knowledge_id=k.id
WHERE k.id IN ? AND k.deleted_at IS NULL AND COALESCE(a.state,'active')='active' AND (` +
		source.SQL + `)`
	args := []any{ids}
	var terminal NativeWikiNamespaceD1Terminal
	var header NativeWikiNamespaceD1Header
	selected := nativeD1ReadIssued(db)
	if selected {
		terminal, err = CheckNativeWikiNamespaceD1RepositoryRead(db, db.Statement.Context, NativeWikiNamespaceD1ObservedAssetVersions)
		if err != nil {
			return err
		}
		if err = terminal.HeaderBegin(); err != nil {
			return err
		}
		h, cause := nativeD1ObservedAssetHeader(db, ids, false)
		header = h
		p, readErr := terminal.HeaderDone(h, cause)
		if readErr != nil {
			return errors.Join(cause, readErr)
		}
		if h.Count == 0 {
			if err = terminal.HeaderBegin(); err != nil {
				return err
			}
			f, cause := nativeD1ObservedAssetHeader(db, ids, true)
			p, readErr = terminal.HeaderDone(f, cause)
			if readErr != nil {
				return errors.Join(cause, readErr)
			}
		}
		if err = terminal.MaterialBegin(p); err != nil {
			return err
		}
		aggregate := `SELECT COUNT(*) AS c,COALESCE(MAX(n),0) AS mx,COALESCE(SUM(n),0) AS total,COALESCE(SUM(bad),0) AS bad FROM (` + nativeD1ObservedAssetMeasure + ` AND (` + source.SQL + `) LIMIT 4097) measured`
		query += ` AND EXISTS(SELECT 1 FROM (` + aggregate + `) gate WHERE gate.c=? AND gate.mx=? AND gate.total=? AND gate.bad=0 AND gate.mx<=?) LIMIT 4097`
		args = append(args, ids, h.Count, h.MaxRowBytes, h.TotalBytes, p.RowLimit)
	}
	read := db.Raw(query, args...).Scan(&rows)
	err = read.Error
	if selected {
		if err == nil && uint64(read.RowsAffected) != header.Count {
			err = fmt.Errorf("%w: observed asset count drift", ErrNativeWikiNamespaceD1)
		}
		err = errors.Join(err, terminal.MaterialDone(err))
	}
	if err != nil {
		return err
	}
	current := make(map[string]assetReadVersion, len(rows))
	for _, row := range rows {
		current[row.ID] = assetReadVersion{TenantID: row.TenantID, KBID: row.KBID, Version: row.Version}
	}
	for id, version := range observed {
		if value, exists := current[id]; !exists || value != version {
			return ErrAssetTaskSuperseded
		}
	}
	return nil
}

const nativeD1ObservedAssetMeasure = `SELECT COALESCE(octet_length(k.id),0)+` + nativeD1AssetSize + ` AS n,CASE WHEN typeof(k.id) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END+` + nativeD1AssetBad + ` AS bad FROM ` + nativeD1AssetFrom + ` WHERE k.id IN ? AND k.deleted_at IS NULL AND COALESCE(a.state,'active')='active'`

func nativeD1ObservedAssetHeader(db *gorm.DB, ids []string, fence bool) (h NativeWikiNamespaceD1Header, result error) {
	h.Kind = NativeWikiNamespaceD1ObservedAssetVersions
	source, err := AssetSourceReadPredicate(db, "k")
	if err != nil {
		return h, err
	}
	query := `SELECT COUNT(*),COALESCE(MAX(n),0),COALESCE(SUM(n),0),COALESCE(SUM(bad),0) FROM (` + nativeD1ObservedAssetMeasure + ` AND (` + source.SQL + `) LIMIT 4097) measured`
	if fence {
		query = `SELECT COUNT(*) FROM (SELECT 1 FROM ` + nativeD1AssetFrom + ` WHERE k.id IN ? AND k.deleted_at IS NULL AND COALESCE(a.state,'active')='active' AND (` + source.SQL + `) LIMIT 4097)`
	}
	rows, err := db.Raw(query, ids).Rows()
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

// CheckAssetDocumentRead covers direct-ID/hydrated reads and final response
// validation. It deliberately precedes all legacy source bypass paths.
func CheckAssetDocumentRead(db *gorm.DB, id, kb string) (err error) {
	started, beginErr := beginNativeNBusiness(db, id, kb, NativeWikiNamespaceNAssetBusiness)
	if beginErr != nil {
		return beginErr
	}
	if started {
		defer finishNativeNBusiness(db, id, kb, NativeWikiNamespaceNAssetBusiness, &err)
	}

	if err := checkNativeWikiKBSourceShape(db, id); err != nil {
		return err
	}
	if !AssetLifecycleGuardsEnabled(db) || id == "" {
		return nil
	}
	var current assetReadVersion
	if nativeD1ReadIssued(db) {
		current, err = readNativeAssetVersion(db, id, kb)
		if err != nil {
			return err
		}
	} else {
		source, err := AssetSourceReadPredicate(db, "k")
		if err != nil {
			return err
		}
		if err = beginNativeNRead(db, kb, NativeWikiNamespaceNAssetSQL); err != nil {
			return err
		}
		err = db.Raw(`SELECT k.tenant_id,k.knowledge_base_id AS kb_id,COALESCE(a.version,0) AS version
FROM knowledges k LEFT JOIN knowledge_asset_lifecycles a ON a.tenant_id=k.tenant_id AND a.knowledge_id=k.id
WHERE k.id=? AND k.deleted_at IS NULL AND COALESCE(a.state,'active')='active' AND (`+
			source.SQL+`)`, id).Scan(&current).Error
		err = endNativeNRead(db, kb, NativeWikiNamespaceNAssetSQL, err)
		if err != nil {
			return err
		}
	}
	if current.TenantID == 0 || current.KBID == "" || (kb != "" && kb != current.KBID) {
		return ErrAssetNotVisible
	}
	return recordAssetDocumentVersion(db, id, current)
}

const nativeD1AssetFrom = `knowledges k LEFT JOIN knowledge_asset_lifecycles a ON a.tenant_id=k.tenant_id AND a.knowledge_id=k.id`
const nativeD1AssetSize = `COALESCE(octet_length(k.tenant_id),0)+COALESCE(octet_length(k.knowledge_base_id),0)+CASE WHEN a.version IS NULL THEN 1 ELSE COALESCE(octet_length(a.version),0) END`
const nativeD1AssetBad = `CASE WHEN typeof(k.tenant_id) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END+CASE WHEN typeof(k.knowledge_base_id) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END+CASE WHEN typeof(a.version) IN ('null','integer','real','text','blob') THEN 0 ELSE 1 END`

func nativeD1AssetHeader(db *gorm.DB, id string, fence bool) (h NativeWikiNamespaceD1Header, result error) {
	h.Kind = NativeWikiNamespaceD1AssetVersion
	source, err := AssetSourceReadPredicate(db, "k")
	if err != nil {
		return h, err
	}
	where := `k.id=? AND k.deleted_at IS NULL AND COALESCE(a.state,'active')='active' AND (` + source.SQL + `)`
	query := `SELECT COUNT(*),COALESCE(MAX(n),0),COALESCE(SUM(n),0),COALESCE(SUM(bad),0) FROM (SELECT ` + nativeD1AssetSize + ` AS n,` + nativeD1AssetBad + ` AS bad FROM ` + nativeD1AssetFrom + ` WHERE ` + where + ` LIMIT 2) measured`
	if fence {
		query = `SELECT COUNT(*) FROM (SELECT 1 FROM ` + nativeD1AssetFrom + ` WHERE ` + where + ` LIMIT 2)`
	}
	rows, err := db.Raw(query, id).Rows()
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
	h.Count = uint64(count)
	h.MaxRowBytes = uint64(max)
	h.TotalBytes = uint64(total)
	h.BadTypes = uint64(bad)
	if rows.Next() {
		return h, ErrNativeWikiNamespaceD1
	}
	return h, rows.Err()
}

func readNativeAssetVersion(db *gorm.DB, id, kb string) (current assetReadVersion, err error) {
	source, err := AssetSourceReadPredicate(db, "k")
	if err != nil {
		return current, err
	}
	if err = beginNativeNRead(db, kb, NativeWikiNamespaceNAssetSQL); err != nil {
		return current, err
	}
	defer func() { err = endNativeNRead(db, kb, NativeWikiNamespaceNAssetSQL, err) }()
	selected, err := NativeWikiNamespaceD1Selected(db, db.Statement.Context)
	if err != nil {
		return current, err
	}
	where := `k.id=? AND k.deleted_at IS NULL AND COALESCE(a.state,'active')='active' AND (` + source.SQL + `)`
	if !selected {
		return current, ErrNativeWikiNamespaceD1
	}
	t, err := CheckNativeWikiNamespaceD1RepositoryRead(db, db.Statement.Context, NativeWikiNamespaceD1AssetVersion)
	if err != nil {
		return current, err
	}
	if err = t.HeaderBegin(); err != nil {
		return current, err
	}
	h, cause := nativeD1AssetHeader(db, id, false)
	p, err := t.HeaderDone(h, cause)
	if err != nil {
		return current, errors.Join(cause, err)
	}
	if h.Count == 0 {
		if err = t.HeaderBegin(); err != nil {
			return current, err
		}
		f, cause := nativeD1AssetHeader(db, id, true)
		p, err = t.HeaderDone(f, cause)
		if err != nil {
			return current, errors.Join(cause, err)
		}
	}
	if err = t.MaterialBegin(p); err != nil {
		return current, err
	}
	aggregate := `SELECT COUNT(*) AS c,COALESCE(MAX(n),0) AS mx,COALESCE(SUM(n),0) AS total,COALESCE(SUM(bad),0) AS bad FROM (SELECT ` + nativeD1AssetSize + ` AS n,` + nativeD1AssetBad + ` AS bad FROM ` + nativeD1AssetFrom + ` WHERE ` + where + ` LIMIT 2) measured`
	read := db.Raw(`SELECT k.tenant_id,k.knowledge_base_id AS kb_id,COALESCE(a.version,0) AS version FROM `+nativeD1AssetFrom+` WHERE `+where+` AND EXISTS(SELECT 1 FROM (`+aggregate+`) gate WHERE gate.c=? AND gate.mx=? AND gate.total=? AND gate.bad=0 AND gate.mx<=?) LIMIT 2`, id, id, h.Count, h.MaxRowBytes, h.TotalBytes, p.RowLimit).Scan(&current)
	cause = read.Error
	if cause == nil && uint64(read.RowsAffected) != h.Count {
		cause = fmt.Errorf("%w: asset version count drift", ErrNativeWikiNamespaceD1)
	}
	if err = t.MaterialDone(cause); err != nil {
		return assetReadVersion{}, errors.Join(cause, err)
	}
	return current, cause
}

func recordAssetDocumentVersion(db *gorm.DB, id string, value assetReadVersion) error {
	started, binding, recordErr := beginNativeNObservation(db.Statement.Context, NativeWikiNamespaceNAssetRecord, NativeWikiNamespaceNBinding{ID: id, KB: value.KBID, Tenant: value.TenantID, Version: value.Version})
	if recordErr != nil {
		return recordErr
	}
	if started {
		defer finishNativeNObservation(db.Statement.Context, NativeWikiNamespaceNAssetRecord, binding)
	}

	version := value.Version
	if taskID, expected, task := AssetTaskFence(db.Statement.Context); task && (taskID != id || expected != version) {
		if taskID == id || version != 0 {
			return ErrAssetTaskSuperseded
		}
	}
	if scope, ok := db.Statement.Context.Value(legacyReadScopeContextKey).(*legacyReadScope); ok {
		scope.mu.Lock()
		if scope.assetVersions == nil {
			scope.assetVersions = map[string]assetReadVersion{}
		}
		previous, observed := scope.assetVersions[id]
		if !observed {
			scope.assetVersions[id] = value
			scope.nativeMutationLocked()
		} else if previous != value {
			scope.assetConflict = true
			scope.nativeFailureLocked()
		}
		scope.mu.Unlock()
		if observed && previous != value {
			return ErrAssetTaskSuperseded
		}
	}
	recordLegacyDocumentRead(db.Statement.Context, id, value.KBID)
	return nil
}

// WikiPageReadPredicate applies existing serving policies to a server-owned
// Wiki row alias. Trusted projections must apply it AFTER selecting the actual
// returned row; arbitrary SQL expressions are not recognized or granted access.
func WikiPageReadPredicate(db *gorm.DB, alias string) (clause.Expression, error) {
	if db == nil || db.Statement == nil || !assetSQLIdentifier.MatchString(alias) {
		return nil, fmt.Errorf("invalid Wiki page alias")
	}
	column := clause.Column{Table: alias, Name: "knowledge_base_id"}
	predicates := []clause.Expression{clause.Expr{SQL: "1=1"}}
	if PrivateKBGuardsEnabled(db) {
		predicates = append(predicates, privateKBReadExpression(db.Statement.Context, column))
	}
	if evaluation := EvaluationCorpusSQL(db, "?", "?", "?"); evaluation != "" {
		tenant, kb := EvaluationCorpusAccess(db.Statement.Context)
		predicates = append(predicates, clause.Expr{SQL: evaluation, Vars: []any{column, kb, tenant}})
	}
	if assetSourceProjectionRequired(db) {
		predicates = append(predicates, legacySourceKBReadExpression(db.Statement.Context, column))
	}
	if AssetLifecycleGuardsEnabled(db) {
		var quoted strings.Builder
		db.Statement.QuoteTo(&quoted, alias)
		qualifier := quoted.String()
		prefix := assetPredicatePrefix(qualifier)
		visible, args, err := assetWikiVisibleSQL(db, qualifier, prefix)
		if err != nil {
			return nil, err
		}
		predicates = append(predicates, clause.Expr{SQL: visible + fmt.Sprintf(` AND NOT EXISTS(
SELECT 1 FROM knowledge_asset_wiki_holds %[2]sh
WHERE %[2]sh.tenant_id=%[1]s.tenant_id AND %[2]sh.page_id=%[1]s.id
AND %[2]sh.resolved_at IS NULL)`, qualifier, prefix), Vars: args})
		predicates = append(predicates, wikiProducerClosurePredicate{
			alias: alias, qualifier: qualifier, prefix: prefix,
		})
		metadata, err := WikiAssetMetadataReadPredicate(db, alias)
		if err != nil {
			return nil, err
		}
		predicates = append(predicates, metadata)
	}
	return clause.And(predicates...), nil
}

func assetWikiVisibleSQL(db *gorm.DB, qualifier, prefix string) (string, []any, error) {
	dialect := db.Name()
	sources, err := wikiref.SourceArraySQL(dialect, qualifier)
	if err != nil {
		return "", nil, err
	}
	var expand string
	if dialect == "postgres" {
		expand = fmt.Sprintf(
			`jsonb_array_elements_text(%s) %sr(id)`, sources, prefix)
	} else {
		expand = fmt.Sprintf(`json_each(%s) %sr`, sources, prefix)
	}
	id, err := wikiref.KnowledgeIDSQL(dialect, prefix+"r")
	if err != nil {
		return "", nil, err
	}
	var denied string
	var arguments []any
	if PrivateKBGuardsEnabled(db) {
		access := privateKBReadExpression(db.Statement.Context, clause.Column{Table: prefix + "b", Name: "id"})
		denied = " OR NOT (" + access.SQL + ")"
		arguments = access.Vars
	}
	if assetSourceProjectionRequired(db) {
		access := legacySourceKBReadExpression(db.Statement.Context, clause.Column{Table: prefix + "b", Name: "id"})
		denied += " OR NOT (" + access.SQL + ")"
		arguments = append(arguments, access.Vars...)
	}
	explicit, err := AssetSourceReadPredicate(db, prefix+"k")
	if err != nil {
		return "", nil, err
	}
	denied += " OR NOT (" + explicit.SQL + ")"
	return fmt.Sprintf(`(%[6]s) IS NOT NULL AND NOT EXISTS(SELECT 1 FROM %[1]s
LEFT JOIN knowledges %[4]sk ON %[4]sk.id=%[2]s AND %[4]sk.tenant_id=%[3]s.tenant_id
LEFT JOIN knowledge_bases %[4]sb ON %[4]sb.id=%[4]sk.knowledge_base_id AND %[4]sb.tenant_id=%[4]sk.tenant_id
LEFT JOIN knowledge_asset_lifecycles %[4]sa ON %[4]sa.knowledge_id=%[4]sk.id AND %[4]sa.tenant_id=%[4]sk.tenant_id
WHERE %[4]sk.id IS NULL OR %[4]sk.deleted_at IS NOT NULL
OR %[4]sb.id IS NULL OR %[4]sb.deleted_at IS NOT NULL OR %[4]sa.state<>'active'%[5]s)`,
		expand, id, qualifier, prefix, denied, sources), arguments, nil
}

type wikiProducerClosurePredicate struct {
	alias     string
	qualifier string
	prefix    string
}

func (p wikiProducerClosurePredicate) Build(builder clause.Builder) {
	statement, ok := builder.(*gorm.Statement)
	if ok && statement != nil && statement.DB == nil {
		statement.DB = &gorm.DB{Config: &gorm.Config{}}
		builder.AddError(fmt.Errorf("invalid Wiki producer closure execution database"))
		return
	}
	if ok && statement == nil {
		return
	}
	if !ok || statement.Context == nil {
		builder.AddError(fmt.Errorf("unsupported Wiki producer closure SQL builder"))
		return
	}
	if statement.Context.Value(wikiProducerClosureInternalKey{}) != nil {
		builder.AddError(ErrAssetNotVisible)
		return
	}
	clean, err := cleanProducerClosureDB(statement.DB, statement.Context)
	if err != nil {
		builder.AddError(err)
		return
	}
	outerCtx := context.WithValue(statement.Context, wikiManualFiltersKey{}, wikiManualStatementFilters(statement, p.alias))
	expr, err := buildWikiProducerClosureExpr(clean, outerCtx, p.alias, p.qualifier, p.prefix)
	if err != nil {
		builder.AddError(err)
		return
	}
	expr.Build(builder)
}

func buildWikiProducerClosureExpr(
	clean *gorm.DB, outerCtx context.Context, alias, qualifier, prefix string,
) (clause.Expression, error) {
	hasProvenance, err := wikiProducerHasProvenanceTable(clean)
	if err != nil {
		return nil, err
	}
	if !hasProvenance {
		// Explicit legacy partial-schema compatibility ONLY when catalog query
		// cleanly confirmed wiki_mcp_provenance does not exist.
		return clause.Expr{SQL: "1=1"}, nil
	}
	softJSON, err := wikiProducerSoftJSONCapability(clean)
	if err != nil {
		return nil, err
	}
	manualExpr, manualVars, err := verifyManualClosurePins(clean, outerCtx, alias, prefix, softJSON)
	if err != nil {
		return nil, err
	}
	mp := prefix + "mp"
	if !softJSON {
		// Older PG (< 16 without pg_input_is_valid) or SQLite without JSON1:
		// never reference unavailable functions or cast JSON. Conservatively
		// exclude non-manual provenance-bearing rows while preserving exact
		// physically-pinned manual pages and unsealed legacy rows.
		if manualExpr != "" {
			return clause.Expr{
				SQL: fmt.Sprintf(`NOT EXISTS(SELECT 1 FROM wiki_mcp_provenance %[1]s
WHERE %[1]s.page_id=%[2]s.id AND NOT COALESCE((%[1]s.tenant_id=%[2]s.tenant_id
 AND %[1]s.knowledge_base_id=%[2]s.knowledge_base_id AND (%[3]s)),false))`, mp, qualifier, manualExpr),
				Vars: manualVars,
			}, nil
		}
		return clause.Expr{
			SQL: fmt.Sprintf(`NOT EXISTS(SELECT 1 FROM wiki_mcp_provenance %[1]s WHERE %[1]s.page_id=%[2]s.id)`,
				mp, qualifier),
		}, nil
	}
	dialect := clean.Name()
	validSQL, err := wikiref.ProducerSourcesValidSQL(dialect, mp, true)
	if err != nil {
		return nil, err
	}
	fromExpr, keyExpr, err := wikiref.ProducerSourcesEachKeySQL(dialect, mp, prefix+"pr", true)
	if err != nil {
		return nil, err
	}
	outerDB := clean.Session(&gorm.Session{NewDB: true, Context: outerCtx, Initialized: true}).Session(&gorm.Session{})
	var denied string
	var arguments []any
	if len(manualVars) > 0 {
		arguments = append(arguments, manualVars...)
	}
	if PrivateKBGuardsEnabled(outerDB) {
		access := privateKBReadExpression(outerCtx, clause.Column{Table: prefix + "pb", Name: "id"})
		denied = " OR NOT (" + access.SQL + ")"
		arguments = append(arguments, access.Vars...)
	}
	if assetSourceProjectionRequired(outerDB) {
		access := legacySourceKBReadExpression(outerCtx, clause.Column{Table: prefix + "pb", Name: "id"})
		denied += " OR NOT (" + access.SQL + ")"
		arguments = append(arguments, access.Vars...)
	}
	explicit, err := AssetSourceReadPredicate(outerDB, prefix+"pk")
	if err != nil {
		return nil, err
	}
	denied += " OR NOT (" + explicit.SQL + ")"

	nonManual := fmt.Sprintf(`((%[1]s) AND NOT EXISTS(SELECT 1 FROM %[2]s
LEFT JOIN knowledges %[5]spk ON %[5]spk.id=%[3]s AND %[5]spk.tenant_id=%[4]s.tenant_id AND %[5]spk.knowledge_base_id=%[4]s.knowledge_base_id
LEFT JOIN knowledge_bases %[5]spb ON %[5]spb.id=%[5]spk.knowledge_base_id AND %[5]spb.tenant_id=%[5]spk.tenant_id
LEFT JOIN knowledge_asset_lifecycles %[5]spa ON %[5]spa.knowledge_id=%[5]spk.id AND %[5]spa.tenant_id=%[5]spk.tenant_id
WHERE %[5]spk.id IS NULL OR %[5]spk.deleted_at IS NOT NULL
 OR %[5]spb.id IS NULL OR %[5]spb.deleted_at IS NOT NULL
 OR %[5]spa.state<>'active'%[6]s))`, validSQL, fromExpr, keyExpr, qualifier, prefix, denied)

	allowed := nonManual
	if manualExpr != "" {
		allowed = "((" + manualExpr + ") OR " + nonManual + ")"
	}
	return clause.Expr{
		SQL: fmt.Sprintf(`NOT EXISTS(SELECT 1 FROM wiki_mcp_provenance %[1]s
WHERE %[1]s.page_id=%[2]s.id AND NOT COALESCE((
 %[1]s.tenant_id=%[2]s.tenant_id AND %[1]s.knowledge_base_id=%[2]s.knowledge_base_id AND %[3]s
),false))`, mp, qualifier, allowed),
		Vars: arguments,
	}, nil
}

// CheckAssetWikiPageRead refuses the entire stale body if any contribution is
// inactive. The surviving source records and page identity remain intact.
func CheckAssetWikiPageRead(db *gorm.DB, page *WikiPage) error {
	if !AssetLifecycleGuardsEnabled(db) || page == nil {
		return nil
	}
	// Holds outlive the document's lifecycle transition. Only verified targeted
	// page reconciliation can release them; request-supplied source refs cannot.
	var held int64
	if err := db.Table("knowledge_asset_wiki_holds").
		Where("tenant_id=? AND page_id=? AND resolved_at IS NULL", page.TenantID, page.ID).
		Count(&held).Error; err != nil {
		return err
	}
	if held != 0 {
		return fmt.Errorf("wiki contribution reconciliation required: %w", ErrAssetNotVisible)
	}
	ctx := context.Background()
	if db.Statement != nil && db.Statement.Context != nil {
		ctx = db.Statement.Context
	}
	clean, err := cleanProducerClosureDB(db, ctx)
	if err != nil {
		return err
	}
	hasProvenance, err := wikiProducerHasProvenanceTable(clean)
	if err != nil {
		return err
	}
	sealedIDs := map[string]bool{}
	if hasProvenance {
		seal, err := loadWikiProvenanceByPageID(clean, page.ID)
		if err != nil {
			return err
		}
		if seal != nil {
			if seal.TenantID != page.TenantID || seal.KnowledgeBaseID != page.KnowledgeBaseID {
				return fmt.Errorf("wiki provenance ownership mismatch: %w", ErrAssetNotVisible)
			}
			parsed, err := wikiref.ParseProducerSources(seal.SourceVersions)
			if err != nil {
				return fmt.Errorf("wiki producer provenance invalid: %w", ErrAssetNotVisible)
			}
			if parsed[wikiref.ManualProofKey] != "" {
				if !verifyWikiManualClosureSeal(page, seal, parsed) {
					return fmt.Errorf("wiki manual seal invalid: %w", ErrAssetNotVisible)
				}
				return checkWikiAssetMetadataPage(db, page)
			}
			for id := range parsed {
				sealedIDs[id] = true
			}
		}
	}
	if len(page.SourceRefs) == 0 && len(sealedIDs) == 0 {
		return checkWikiAssetMetadataPage(db, page)
	}
	unique := make(map[string]struct{}, len(page.SourceRefs)+len(sealedIDs))
	for _, ref := range page.SourceRefs {
		id := WikiSourceKnowledgeID(ref)
		if id == "" {
			return fmt.Errorf("wiki contribution missing: %w", ErrAssetNotVisible)
		}
		unique[id] = struct{}{}
	}
	for id := range sealedIDs {
		unique[id] = struct{}{}
	}
	ids := make([]string, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var blocked int64
	err = db.Table("knowledge_asset_lifecycles").Where("tenant_id=? AND knowledge_id IN ? AND state<>'active'",
		page.TenantID, ids).Count(&blocked).Error
	if err != nil {
		return err
	}
	if blocked != 0 {
		return fmt.Errorf("wiki contribution invalid: %w", ErrAssetNotVisible)
	}
	var known []struct {
		ID              string
		KnowledgeBaseID string
		Version         int64
	}
	sources := db.Table("knowledges k").Select("k.id,k.knowledge_base_id,COALESCE(al.version,0) AS version").
		Joins("JOIN knowledge_bases kb ON kb.id=k.knowledge_base_id AND kb.tenant_id=k.tenant_id").
		Joins("LEFT JOIN knowledge_asset_lifecycles al ON al.knowledge_id=k.id AND al.tenant_id=k.tenant_id").
		Where("k.tenant_id=? AND k.id IN ? AND k.deleted_at IS NULL AND kb.deleted_at IS NULL",
			page.TenantID, ids)
	// Only the fixed synchronous PG native verifier can establish this exact
	// page phase. It independently checks original per-document authority before
	// reaching here. Every lifecycle/private/explicit-source/metadata fence below
	// remains in place; ordinary callers retain the whole-KB fallback.
	candidateProjection := false
	if phase, present := ctx.Value(pgBrowserCandidateKey{}).(*pgBrowserCandidatePhase); present {
		if !phase.matches(db, page) {
			return ErrAssetNotVisible
		}
		candidateProjection = true
	}
	if phase, present := ctx.Value(pgGenerationMetadataKey{}).(*pgGenerationMetadataPhase); present {
		if !phase.matches(db, page) {
			return ErrAssetNotVisible
		}
		candidateProjection = true
	}
	if assetSourceProjectionRequired(db) && !candidateProjection {
		sources = sources.Where(legacySourceKBReadExpression(db.Statement.Context,
			clause.Column{Table: "k", Name: "knowledge_base_id"}))
	}
	if err := sources.Find(&known).Error; err != nil {
		return err
	}
	if len(known) != len(unique) {
		return fmt.Errorf("wiki contribution missing or deleted: %w", ErrAssetNotVisible)
	}
	for _, source := range known {
		if sealedIDs[source.ID] && source.KnowledgeBaseID != page.KnowledgeBaseID {
			return fmt.Errorf("wiki sealed contribution cross-kb: %w", ErrAssetNotVisible)
		}
		value := assetReadVersion{TenantID: page.TenantID, KBID: source.KnowledgeBaseID, Version: source.Version}
		if err := recordAssetDocumentVersion(db, source.ID, value); err != nil {
			return err
		}
	}
	return checkWikiAssetMetadataPage(db, page)
}
