package types

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"

	"gorm.io/gorm"
	gormcallbacks "gorm.io/gorm/callbacks"
)

// Fixed Document-only literal descriptors shared by the original non-enabled
// D1 branch and the private enabled material scanner. These are not authority.
var nativeD1DocumentColumns = [...]string{"id", "tenant_id", "knowledge_base_id", "type", "title", "description", "source", "channel", "parse_status", "pending_subtasks_count", "summary_status", "profile", "enable_status", "embedding_model_id", "file_name", "folder_path", "file_type", "file_size", "file_hash", "file_path", "storage_size", "metadata", "custom_metadata", "last_faq_import_result", "created_at", "updated_at", "processed_at", "error_message", "deleted_at", "ingestion_record"}

const NativeWikiNamespaceD1OuterWholeGateSQL = `EXISTS(SELECT 1 FROM (SELECT COUNT(*) AS c,COALESCE(MAX(n),0) AS mx,COALESCE(SUM(n),0) AS total,COALESCE(SUM(bad),0) AS bad FROM (?) AS measured) gate WHERE gate.c=? AND gate.mx=? AND gate.total=? AND gate.bad=0 AND gate.mx<=?)`

func nativeD1ManifestSelect(table string, columns []string) string {
	parts := make([]string, len(columns))
	for i, column := range columns {
		parts[i] = table + "." + column + " AS " + column
	}
	return strings.Join(parts, ",")
}

func nativeD1ManifestSize(table string, columns []string) string {
	parts := make([]string, len(columns))
	for i, column := range columns {
		parts[i] = "COALESCE(octet_length(" + table + "." + column + "),0)"
	}
	return strings.Join(parts, "+")
}

func nativeD1ManifestBad(table string, columns []string) string {
	parts := make([]string, len(columns))
	for i, column := range columns {
		parts[i] = "CASE typeof(" + table + "." + column +
			") WHEN 'null' THEN 0 WHEN 'integer' THEN 0 WHEN 'real' THEN 0 WHEN 'text' THEN 0 WHEN 'blob' THEN 0 ELSE 1 END"
	}
	return strings.Join(parts, "+")
}

func nativeD1DocumentRecipe(tenant *uint64) (table, predicate, projection, size, bad string) {
	table = "knowledges"
	predicate = "knowledges.id=? AND knowledges.deleted_at IS NULL"
	if tenant != nil {
		predicate = "knowledges.id=? AND knowledges.tenant_id=? AND knowledges.deleted_at IS NULL"
	}
	projection = nativeD1ManifestSelect(table, nativeD1DocumentColumns[:])
	size = nativeD1ManifestSize(table, nativeD1DocumentColumns[:])
	bad = nativeD1ManifestBad(table, nativeD1DocumentColumns[:])
	return
}

// NativeWikiNamespaceD1DocumentOuterRecipe exposes only the closed Document
// projection manifest to the original non-enabled repository branch.
func NativeWikiNamespaceD1DocumentOuterRecipe(tenant *uint64) (table, predicate, projection, size, bad string) {
	return nativeD1DocumentRecipe(tenant)
}

func nativeD1DocumentMeasuredSource(db *gorm.DB, ctx context.Context, id string, tenant *uint64) *gorm.DB {
	table, predicate, _, size, bad := nativeD1DocumentRecipe(tenant)
	args := []any{id}
	if tenant != nil {
		args = append(args, *tenant)
	}
	source := db.WithContext(ctx).Unscoped().Model(&Knowledge{})
	version := table + ".updated_at"
	return source.Select(size + ` AS n,` + bad + ` AS bad,CASE WHEN COALESCE(octet_length(` + version + `),0)<=128 THEN CAST(` + version + ` AS BLOB) ELSE NULL END AS raw_version,CASE WHEN COALESCE(octet_length(` + version + `),0)>128 THEN 129 ELSE COALESCE(octet_length(` + version + `),0) END AS version_length,CASE typeof(` + version + `) WHEN 'null' THEN 1 WHEN 'text' THEN 2 WHEN 'blob' THEN 3 WHEN 'integer' THEN 4 WHEN 'real' THEN 5 ELSE 0 END AS version_class`).Where(predicate, args...).Order(table + ".id ASC").Limit(1)
}

// NativeWikiNamespaceD1DocumentMeasuredSource exposes only the closed Document
// measured-source subquery to the original non-enabled repository branch.
func NativeWikiNamespaceD1DocumentMeasuredSource(db *gorm.DB, ctx context.Context, id string, tenant *uint64) *gorm.DB {
	return nativeD1DocumentMeasuredSource(db, ctx, id, tenant)
}

func nativeD1DocumentVersionGate(h NativeWikiNamespaceD1Header) (string, []any) {
	classes := [...]string{"", "null", "text", "blob", "integer", "real"}
	var raw any
	if h.VersionClass != NativeWikiNamespaceD1VersionNull {
		raw = h.Version[:h.VersionLength]
	}
	return `typeof(knowledges.updated_at)=? AND CASE WHEN COALESCE(octet_length(knowledges.updated_at),0)<=128 THEN CAST(knowledges.updated_at AS BLOB) ELSE NULL END IS ?`, []any{classes[h.VersionClass], raw}
}

// NativeWikiNamespaceD1DocumentVersionGate exposes only the closed Document
// version gate to the original non-enabled repository branch.
func NativeWikiNamespaceD1DocumentVersionGate(h NativeWikiNamespaceD1Header) (string, []any) {
	return nativeD1DocumentVersionGate(h)
}

// BindNativeEnabledDocumentTenant records the optional original tenant
// predicate as plain scalars on the sealed issued Document terminal. It grants
// nothing and may be called only once before MaterialBegin.
func BindNativeEnabledDocumentTenant(terminal NativeWikiNamespaceD1Terminal, tenant *uint64) error {
	t, ok := terminal.(*nativeD1Terminal)
	if !ok || t == nil || t.kind != NativeWikiNamespaceD1Document || t.enabledOriginal == nil || t.enabledPending || t.db == nil || t.ctx == nil || t.scanTenantSet {
		return ErrNativeWikiNamespaceD1
	}
	t.scanTenantSet = true
	if tenant != nil {
		t.scanHasTenant = true
		t.scanTenant = *tenant
	}
	return nil
}

// IsNativeEnabledD1Terminal reports whether terminal is the concrete enabled
// D1 terminal produced by CheckNativeWikiNamespaceD1RepositoryRead.
func IsNativeEnabledD1Terminal(terminal NativeWikiNamespaceD1Terminal) bool {
	t, ok := terminal.(*nativeD1Terminal)
	return ok && t != nil && t.enabledOriginal != nil && !t.enabledPending
}

// NativeEnabledD1ScanRecord is a plain scalar record supplied by the exact
// owner during the one-time scan rebinding. It contains no SQL, DB, transaction,
// context, callback or grant authority.
type NativeEnabledD1ScanRecord struct {
	ID, KB             string
	Tenant             uint64
	HasQueryTenant     bool
	QueryTenant        uint64
	Header             NativeWikiNamespaceD1Header
	Predicate          NativeWikiNamespaceD1Predicate
}

// NativeEnabledKnowledgeHookExpectation is the narrow identity set returned
// from the types-owned sealed witness and validated by the owner. It is not
// authority.
type NativeEnabledKnowledgeHookExpectation struct {
	Frame     *gorm.DB
	View      *gorm.DB
	Statement *gorm.Statement
	Dest      *Knowledge
	Context   context.Context
	ID, KB    string
	Tenant    uint64
	Header    NativeWikiNamespaceD1Header
	Predicate NativeWikiNamespaceD1Predicate
}

type NativeEnabledKnowledgeHookState uint8

const (
	NativeEnabledKnowledgeHookEnter NativeEnabledKnowledgeHookState = iota + 1
	NativeEnabledKnowledgeHookExit
)

type (
	nativeEnabledScanSettingKey    struct{}
	nativeEnabledWitnessSettingKey struct{}
	nativeEnabledScanPhase         uint8
)

const (
	nativeEnabledScanArmed nativeEnabledScanPhase = iota + 1
	nativeEnabledScanWitness
	nativeEnabledScanEnded
)

// One private scan binding, stored only in the exact private Statement.Settings
// for the synchronous material First call. It is invalidated before deletion.
type nativeEnabledScan struct {
	mu           sync.Mutex
	installation *legacyReadGuardPlugin
	frame        *gorm.DB
	view         *gorm.DB
	config       *gorm.Config
	statement    *gorm.Statement
	dest         *Knowledge
	ctx          context.Context
	id, kb       string
	tenant       uint64
	hasTenant    bool
	queryTenant  uint64
	header       NativeWikiNamespaceD1Header
	predicate    NativeWikiNamespaceD1Predicate
	phase        nativeEnabledScanPhase
	witness      *nativeEnabledAfterQueryWitness
	hookExpected bool
	panicked     bool
}

func (s *nativeEnabledScan) deadLocked() bool {
	return s == nil || s.phase == nativeEnabledScanEnded
}

// Witness state is guarded by scan.mu (single lock order: scan.mu only).
type nativeEnabledAfterQueryWitness struct {
	scan        *nativeEnabledScan
	view        *gorm.DB
	statement   *gorm.Statement
	live        bool
	invalidated bool
	hookDB      *gorm.DB
	hookEntered bool
	hookExited  bool
}

// hookWitnessLocked validates the live witness bound to db. Caller holds scan.mu.
func (s *nativeEnabledScan) hookWitnessLocked(db *gorm.DB, w *nativeEnabledAfterQueryWitness) error {
	if s == nil || s.deadLocked() || s.phase != nativeEnabledScanWitness || s.witness != w || s.installation == nil || s.panicked {
		return ErrNativeWikiNamespaceD1
	}
	if w == nil || w.scan != s || !w.live || w.invalidated || w.view != s.view || w.statement != s.statement {
		return ErrNativeWikiNamespaceD1
	}
	if db == nil || db.Config == nil || db.Statement == nil || db.Statement.Context == nil {
		return ErrNativeWikiNamespaceD1
	}
	if db.Statement != s.statement || db == s.view || db.Statement.DB != s.view {
		return ErrNativeWikiNamespaceD1
	}
	if db.Config == s.view.Config || s.frame == nil || db.Config == s.frame.Config || db.Config.ConnPool != db.Statement.ConnPool {
		return ErrNativeWikiNamespaceD1
	}
	if db.Config.Plugins[legacyReadGuardSetting] != s.installation {
		return ErrNativeWikiNamespaceD1
	}
	if db.Statement.Context != s.ctx || s.ctx == nil || s.ctx.Err() != nil {
		return ErrNativeWikiNamespaceD1
	}
	if db.Statement.Dest != s.dest || db.Statement.CurDestIndex != 0 {
		return ErrNativeWikiNamespaceD1
	}
	model, modelOK := db.Statement.Model.(*Knowledge)
	if !modelOK || model == nil || db.Statement.Schema == nil || db.Statement.Schema.ModelType != reflect.TypeOf(Knowledge{}) {
		return ErrNativeWikiNamespaceD1
	}
	rv := db.Statement.ReflectValue
	if !rv.IsValid() || rv.Kind() != reflect.Struct || !rv.CanAddr() || rv.Addr().Interface() != s.dest {
		return ErrNativeWikiNamespaceD1
	}
	return nil
}

func nativeEnabledWitnessOf(db *gorm.DB) *nativeEnabledAfterQueryWitness {
	if db == nil || db.Config == nil || db.Statement == nil || db.Statement.Context == nil {
		return nil
	}
	raw, present := db.Statement.Settings.Load(nativeEnabledWitnessSettingKey{})
	w, ok := raw.(*nativeEnabledAfterQueryWitness)
	if !present || !ok || w == nil || w.scan == nil {
		return nil
	}
	return w
}

// NativeEnabledKnowledgeHookOf returns the identity of the live sealed
// witness when db is exactly the genuine hook transaction currently inside the
// trusted adapter interval. It never binds or mutates witness state.
func NativeEnabledKnowledgeHookOf(db *gorm.DB) (NativeEnabledKnowledgeHookExpectation, bool) {
	var zero NativeEnabledKnowledgeHookExpectation
	w := nativeEnabledWitnessOf(db)
	if w == nil {
		return zero, false
	}
	scan := w.scan
	scan.mu.Lock()
	defer scan.mu.Unlock()
	if scan.hookWitnessLocked(db, w) != nil {
		return zero, false
	}
	return NativeEnabledKnowledgeHookExpectation{Frame: scan.frame, View: scan.view, Statement: scan.statement, Dest: scan.dest,
		Context: scan.ctx, ID: scan.id, KB: scan.kb, Tenant: scan.tenant, Header: scan.header, Predicate: scan.predicate}, true
}

// CheckNativeEnabledKnowledgeHook validates and advances the one live, sealed,
// synchronous witness bound to the exact GORM hook transaction. Only the fixed
// adapter can create it; copied statements carry stale pointers and fail.
func CheckNativeEnabledKnowledgeHook(db *gorm.DB, state NativeEnabledKnowledgeHookState, expected NativeEnabledKnowledgeHookExpectation, cause error) error {
	w := nativeEnabledWitnessOf(db)
	if w == nil {
		return errors.Join(cause, ErrNativeWikiNamespaceD1)
	}
	scan := w.scan
	scan.mu.Lock()
	defer scan.mu.Unlock()
	if err := scan.hookWitnessLocked(db, w); err != nil {
		return errors.Join(cause, err)
	}
	view := NativeEnabledKnowledgeHookExpectation{Frame: scan.frame, View: scan.view, Statement: scan.statement, Dest: scan.dest,
		Context: scan.ctx, ID: scan.id, KB: scan.kb, Tenant: scan.tenant, Header: scan.header, Predicate: scan.predicate}
	if view != expected {
		return errors.Join(cause, ErrNativeWikiNamespaceD1)
	}
	if !scan.hookExpected && !w.hookEntered {
		return errors.Join(cause, ErrNativeWikiNamespaceD1)
	}
	switch state {
	case NativeEnabledKnowledgeHookEnter:
		if w.hookExited || w.hookEntered {
			return errors.Join(cause, ErrNativeWikiNamespaceD1)
		}
		if w.hookDB == nil {
			w.hookDB = db
		} else if w.hookDB != db {
			return errors.Join(cause, ErrNativeWikiNamespaceD1)
		}
		w.hookEntered = true
		return nil
	case NativeEnabledKnowledgeHookExit:
		if w.hookDB != db || !w.hookEntered || w.hookExited {
			return errors.Join(cause, ErrNativeWikiNamespaceD1)
		}
		w.hookExited = true
		return nil
	default:
		return errors.Join(cause, ErrNativeWikiNamespaceD1)
	}
}

type nativeEnabledD1ScanOwner interface {
	NativeEnabledD1TerminalScanBegin(terminal NativeWikiNamespaceD1Terminal, frame, view *gorm.DB, ctx context.Context, dest *Knowledge, tenant *uint64) (NativeEnabledD1ScanRecord, error)
	NativeEnabledD1TerminalScanEnd(terminal NativeWikiNamespaceD1Terminal, view *gorm.DB, statement *gorm.Statement, dest *Knowledge, cause error, panicked bool) error
}

type nativeEnabledKnowledgeAfterQueryOwner interface {
	NativeEnabledKnowledgeAfterQueryBegin(view *gorm.DB, statement *gorm.Statement, dest *Knowledge) error
	NativeEnabledKnowledgeAfterQueryEnd(view *gorm.DB, statement *gorm.Statement, dest *Knowledge, entered, exited, panicked bool) error
}

// ScanNativeEnabledKnowledgeFirst performs the single private material scan
// for the exact already-issued enabled Document terminal and caller-owned
// Knowledge destination. The caller must already have passed the real header
// measurement and MaterialBegin. The private view, recipe and pin are created
// here; no caller SQL, Clause, callback or query is accepted.
func ScanNativeEnabledKnowledgeFirst(terminal NativeWikiNamespaceD1Terminal, dest *Knowledge) (rows int64, err error) {
	t, ok := terminal.(*nativeD1Terminal)
	if !ok || t == nil || dest == nil || reflect.ValueOf(dest).IsNil() || t.kind != NativeWikiNamespaceD1Document ||
		t.enabledOriginal == nil || t.enabledPending || t.db == nil || t.ctx == nil || !t.scanTenantSet || t.installation == nil {
		return 0, ErrNativeWikiNamespaceD1
	}
	frame := t.enabledOriginal
	if frame.Config == nil || frame.Statement == nil || frame.Config.Plugins[legacyReadGuardSetting] != t.installation {
		return 0, ErrNativeWikiNamespaceD1
	}
	// t.db is the private issued view created with Session(NewDB:true,
	// Context:exactc.ctx, Initialized:true). Its clone is zero, so chaining
	// returns the same DB/Statement pointers that are pinned here.
	view := t.db
	if view == nil || view.Config == nil || view.Statement == nil || view.Statement.DB != view ||
		view.Statement.Context != t.ctx || t.ctx.Err() != nil || view.Config.ConnPool != view.Statement.ConnPool ||
		view.ConnPool != view.Config.ConnPool || view == frame ||
		view.Config == frame.Config || view.Statement == frame.Statement || view.Error != nil ||
		view.Config.Plugins[legacyReadGuardSetting] != t.installation ||
		view.Statement.Context == nil || frame.Statement.Context == nil {
		return 0, ErrNativeWikiNamespaceD1
	}
	if _, present := view.Statement.Settings.Load(nativeEnabledScanSettingKey{}); present {
		return 0, ErrNativeWikiNamespaceD1
	}
	if _, present := view.Statement.Settings.Load(nativeEnabledWitnessSettingKey{}); present {
		return 0, ErrNativeWikiNamespaceD1
	}
	owner, ok := view.Statement.ConnPool.(nativeEnabledD1ScanOwner)
	if !ok || !nativeNamespaceExactPool(view.Statement.ConnPool) {
		return 0, ErrNativeWikiNamespaceD1
	}
	var tenantPtr *uint64
	if t.scanHasTenant {
		value := t.scanTenant
		tenantPtr = &value
	}
	rec, err := owner.NativeEnabledD1TerminalScanBegin(terminal, frame, view, t.ctx, dest, tenantPtr)
	if err != nil {
		return 0, err
	}
	if rec.ID == "" {
		return 0, ErrNativeWikiNamespaceD1
	}
	var recipeTenant *uint64
	if rec.HasQueryTenant {
		value := rec.QueryTenant
		recipeTenant = &value
	}
	// Build the measured-source subquery BEFORE placing the private scan
	// setting on the view Statement: WithContext clones Settings, and the dry-run
	// subquery builder must remain an ordinary AfterQuery invocation.
	source := nativeD1DocumentMeasuredSource(view, t.ctx, rec.ID, recipeTenant)
	_, predicate, projection, _, _ := nativeD1DocumentRecipe(recipeTenant)
	args := []any{rec.ID}
	if recipeTenant != nil {
		args = append(args, *recipeTenant)
	}
	gateArgs := []any{source, rec.Header.Count, rec.Header.MaxRowBytes, rec.Header.TotalBytes, rec.Predicate.RowLimit}
	scan := &nativeEnabledScan{
		installation: t.installation, frame: frame, view: view, config: view.Config, statement: view.Statement,
		dest: dest, ctx: t.ctx, id: rec.ID, kb: rec.KB, tenant: rec.Tenant, hasTenant: rec.HasQueryTenant,
		queryTenant: rec.QueryTenant, header: rec.Header, predicate: rec.Predicate, phase: nativeEnabledScanArmed,
	}
	if _, loaded := view.Statement.Settings.LoadOrStore(nativeEnabledScanSettingKey{}, scan); loaded {
		_ = owner.NativeEnabledD1TerminalScanEnd(terminal, view, view.Statement, dest, ErrNativeWikiNamespaceD1, false)
		return 0, ErrNativeWikiNamespaceD1
	}
	completed := false
	defer func() {
		value := recover()
		scan.mu.Lock()
		scan.phase = nativeEnabledScanEnded
		if scan.witness != nil {
			scan.witness.live = false
			scan.witness.invalidated = true
			scan.witness = nil
		}
		setPanicked := value != nil || !completed
		scan.panicked = scan.panicked || setPanicked
		scan.mu.Unlock()
		view.Statement.Settings.CompareAndDelete(nativeEnabledScanSettingKey{}, scan)
		view.Statement.Settings.Delete(nativeEnabledWitnessSettingKey{})
		if endErr := owner.NativeEnabledD1TerminalScanEnd(terminal, view, view.Statement, dest, err, setPanicked); endErr != nil {
			if value != nil {
				_ = view.AddError(endErr)
			} else {
				err = errors.Join(err, endErr)
			}
		}
		if value != nil {
			panic(value)
		}
	}()
	query := view.Model(&Knowledge{}).Unscoped().Select(projection).Where(predicate, args...).Where(NativeWikiNamespaceD1OuterWholeGateSQL, gateArgs...)
	if rec.Header.Count > 0 {
		gate, vargs := nativeD1DocumentVersionGate(rec.Header)
		query = query.Where(gate, vargs...)
	}
	if query != view || query.Statement != view.Statement || query.Config != view.Config || query.Error != nil {
		return 0, ErrNativeWikiNamespaceD1
	}
	result := query.First(dest)
	if result != view || view.Statement.Dest != dest || view.Statement.DB != view || view.Statement.CurDestIndex != 0 {
		return 0, errors.Join(ErrNativeWikiNamespaceD1, resultError(result))
	}
	completed = true
	return result.RowsAffected, result.Error
}

func resultError(db *gorm.DB) error {
	if db == nil {
		return ErrNativeWikiNamespaceD1
	}
	return db.Error
}

// installWikiNativeAfterQuery is called once during trusted plugin Initialize
// before any other callback mutation. It requires the pinned original
// callbacks.AfterQuery slot and replaces only that fixed slot.
func (p *legacyReadGuardPlugin) installWikiNativeAfterQuery(db *gorm.DB) error {
	if p == nil || db == nil || db.Config == nil || db.Callback() == nil || p.nativeAfterQueryInstalled || p.nativeAfterQueryFn != nil {
		return ErrNativeWikiNamespaceN
	}
	if !wikiNativeSameCallbackCode(db.Callback().Query().Get("gorm:after_query"), gormcallbacks.AfterQuery) {
		return ErrNativeWikiNamespaceN
	}
	p.nativeAfterQueryFn = p.nativeAfterQuery
	if err := db.Callback().Query().Replace("gorm:after_query", p.nativeAfterQueryFn); err != nil {
		return err
	}
	p.nativeAfterQueryCallbacks = any(db.Callback())
	p.nativeAfterQueryInstalled = true
	if db.Callback().Query().Get("gorm:after_query") == nil ||
		wikiNativeSameCallbackCode(db.Callback().Query().Get("gorm:after_query"), gormcallbacks.AfterQuery) {
		return ErrNativeWikiNamespaceN
	}
	return nil
}

func (p *legacyReadGuardPlugin) nativeAfterQueryReady(db *gorm.DB) bool {
	if p == nil || !p.nativeAfterQueryInstalled || p.nativeAfterQueryFn == nil || db == nil || db.Config == nil || db.Callback() == nil {
		return false
	}
	if p.nativeAfterQueryCallbacks != any(db.Callback()) {
		return false
	}
	fn := db.Callback().Query().Get("gorm:after_query")
	if !wikiNativeSameCallbackCode(fn, p.nativeAfterQueryFn) || wikiNativeSameCallbackCode(fn, gormcallbacks.AfterQuery) {
		return false
	}
	return db.Config.Plugins[legacyReadGuardSetting] == p
}

// nativeAfterQuery is the single trusted adapter. Ordinary and legitimate
// no-hook queries invoke the genuine pinned AfterQuery exactly once untouched.
func (p *legacyReadGuardPlugin) nativeAfterQuery(db *gorm.DB) {
	if db == nil || db.Statement == nil {
		return
	}
	raw, present := db.Statement.Settings.Load(nativeEnabledScanSettingKey{})
	if !present {
		gormcallbacks.AfterQuery(db)
		return
	}
	scan, ok := raw.(*nativeEnabledScan)
	if !ok || scan == nil || p == nil || !p.nativeAfterQueryReady(db) {
		_ = db.AddError(ErrNativeWikiNamespaceD1)
		gormcallbacks.AfterQuery(db)
		return
	}
	if err := scan.validateForAdapter(db, p); err != nil {
		_ = db.AddError(err)
		gormcallbacks.AfterQuery(db)
		return
	}
	// Legitimate operational errors, zero rows and SkipHooks invoke the genuine
	// pinned AfterQuery exactly once with untouched original semantics and
	// without issuing a witness or poisoning the scan.
	hookExpected := db.Error == nil && db.Statement.Schema != nil && !db.Statement.SkipHooks &&
		db.Statement.Schema.AfterFind && db.RowsAffected > 0 &&
		db.Statement.Schema.ModelType == reflect.TypeOf(Knowledge{})
	if !hookExpected {
		scan.mu.Lock()
		scan.hookExpected = false
		scan.mu.Unlock()
		gormcallbacks.AfterQuery(db)
		return
	}
	if _, prior := db.Statement.Settings.Load(nativeEnabledWitnessSettingKey{}); prior {
		_ = db.AddError(ErrNativeWikiNamespaceD1)
		gormcallbacks.AfterQuery(db)
		return
	}
	owner, ok := db.Statement.ConnPool.(nativeEnabledKnowledgeAfterQueryOwner)
	if !ok {
		_ = db.AddError(ErrNativeWikiNamespaceD1)
		gormcallbacks.AfterQuery(db)
		return
	}
	if err := owner.NativeEnabledKnowledgeAfterQueryBegin(scan.view, scan.statement, scan.dest); err != nil {
		_ = db.AddError(err)
		gormcallbacks.AfterQuery(db)
		return
	}
	w := &nativeEnabledAfterQueryWitness{scan: scan, view: scan.view, statement: scan.statement, live: true}
	scan.mu.Lock()
	if scan.deadLocked() || scan.phase != nativeEnabledScanArmed || scan.witness != nil {
		scan.mu.Unlock()
		_ = db.AddError(ErrNativeWikiNamespaceD1)
		gormcallbacks.AfterQuery(db)
		return
	}
	scan.phase = nativeEnabledScanWitness
	scan.witness = w
	scan.hookExpected = true
	scan.mu.Unlock()
	if _, loaded := db.Statement.Settings.LoadOrStore(nativeEnabledWitnessSettingKey{}, w); loaded {
		scan.mu.Lock()
		w.live = false
		w.invalidated = true
		scan.mu.Unlock()
		_ = db.AddError(ErrNativeWikiNamespaceD1)
		gormcallbacks.AfterQuery(db)
		return
	}
	var panicValue any
	func() {
		defer func() {
			panicValue = recover()
			scan.mu.Lock()
			entered, exited := w.hookEntered, w.hookExited
			// Invalidate before deletion on every return, error and panic.
			w.live = false
			w.invalidated = true
			w.hookDB = nil
			if scan.witness == w {
				scan.witness = nil
			}
			scan.mu.Unlock()
			db.Statement.Settings.CompareAndDelete(nativeEnabledWitnessSettingKey{}, w)
			endErr := owner.NativeEnabledKnowledgeAfterQueryEnd(scan.view, scan.statement, scan.dest, entered, exited, panicValue != nil)
			if endErr != nil {
				_ = db.AddError(endErr)
			}
		}()
		gormcallbacks.AfterQuery(db)
	}()
	if panicValue != nil {
		panic(panicValue)
	}
}

func (s *nativeEnabledScan) validateForAdapter(db *gorm.DB, p *legacyReadGuardPlugin) error {
	if s == nil || db == nil || db.Config == nil || db.Statement == nil || db.Statement.Context == nil {
		return ErrNativeWikiNamespaceD1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deadLocked() || s.phase != nativeEnabledScanArmed || s.witness != nil || s.installation != p || s.panicked {
		return ErrNativeWikiNamespaceD1
	}
	if db != s.view || db.Statement != s.statement || db.Config != s.config || db.Statement.Context != s.ctx || s.ctx == nil || s.ctx.Err() != nil {
		return ErrNativeWikiNamespaceD1
	}
	if db.Statement.DB != db || db.Statement.Dest != s.dest || db.Statement.CurDestIndex != 0 {
		return ErrNativeWikiNamespaceD1
	}
	if !nativeNamespaceExactPool(db.Statement.ConnPool) || db.Statement.ConnPool != db.Config.ConnPool {
		return ErrNativeWikiNamespaceD1
	}
	if !p.nativeAfterQueryReady(db) {
		return ErrNativeWikiNamespaceD1
	}
	return nil
}

func nativeEnabledWitnessPresent(db *gorm.DB) bool {
	if db == nil || db.Statement == nil {
		return false
	}
	_, present := db.Statement.Settings.Load(nativeEnabledWitnessSettingKey{})
	return present
}
