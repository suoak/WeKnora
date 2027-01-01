package reparseversion

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	ErrStorage      = errors.New("version store unavailable")
	ErrIndexMissing = errors.New("exact external index is unavailable")
)

type SQLDialect string

const (
	PostgreSQL    SQLDialect = "postgres"
	SQLiteFixture SQLDialect = "sqlite-fixture"
)

type Permission string

const (
	ReadPermission      Permission = "read"
	WritePermission     Permission = "write"
	AdminPermission     Permission = "admin"
	ReconcilePermission Permission = "reconcile"
)

// SQLAuthorizer must consume the existing caller/KB/lifecycle guards on this
// transaction and hold revocation-compatible locks. It is not a request flag.
// A real integration must supply its canonical authorization adapter; this
// package has no production caller and never substitutes stored bits for RBAC.
type SQLAuthorizer interface {
	Authorize(context.Context, *sql.Tx, Scope, Permission) (string, error)
}

type IndexProbe struct {
	Scope   Scope
	Version string
	Target  IndexTarget
	Digest  string
	IDs     []string
}

// ExactIndex must attest an immutable, version-filtered namespace and verify
// actual queryable membership, not merely a count or a caller-supplied receipt.
// Probe errors are terminal for that exact read; there is no fallback client.
type ExactIndex interface {
	Capabilities(context.Context, IndexTarget) (IndexCapabilities, error)
	Probe(context.Context, IndexProbe) error
}

// SQLStore owns neither DB lifecycle nor schema creation. All tables must be
// provisioned independently; only synthetic fixture DDL ships in testdata.
type SQLStore struct {
	db         *sql.DB
	opts       Options
	dialect    SQLDialect
	authorizer SQLAuthorizer
	index      ExactIndex
	// A successful readiness commit issues one local publication admission.
	// It is never reconstructed from SQL after restart or lost acknowledgement.
	admissions sync.Map
}

type storedDocument struct {
	Scope                       Scope
	Active, Current, Pending    string
	Revision, Generation, Epoch uint64
	Read, Write                 bool
}

type storedAttempt struct {
	Token        Token
	BaseRevision uint64
	State        string
	External     string
}

type ExactSnapshot struct {
	Scope           Scope
	Version, Digest string
	Revision        uint64
	Outputs         []Output
}

type PublicationMetadata struct {
	Scope                 Scope
	ActiveVersion         string
	Revision, AccessEpoch uint64
}

// Metadata exposes no candidate or body. A later ReadActive must bind this
// exact version again; concurrent publication returns ErrStale, never fallback.
func (s *SQLStore) Metadata(ctx context.Context, scope Scope) (PublicationMetadata, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var metadata PublicationMetadata
	tx, principal, err := s.transaction(ctx, scope, ReadPermission)
	if err != nil {
		return metadata, err
	}
	defer tx.Rollback()
	doc, err := s.document(ctx, tx, scope, ReadPermission, principal)
	if err != nil {
		return metadata, err
	}
	if err = tx.Commit(); err != nil {
		return metadata, ErrStorage
	}
	return PublicationMetadata{Scope: scope, ActiveVersion: doc.Active, Revision: doc.Revision, AccessEpoch: doc.Epoch}, nil
}

var sqliteParameter = regexp.MustCompile(`\$([0-9]+)`)
var storeSchema = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
var storeTable = regexp.MustCompile(`\brv_(documents|versions|attempts|output_ids|publications|resolutions|retention)\b`)
var safeIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

func validIdentifier(value string) bool { return safeIdentifier.MatchString(value) }

func validExternalTarget(target IndexTarget) bool {
	if len(target.Namespace) > 512 || len(target.Backend) > 128 || len(target.Model) > 128 {
		return false
	}
	for _, segment := range strings.Split(target.Namespace, "/") {
		if !validIdentifier(segment) {
			return false
		}
	}
	return true
}

func (s *SQLStore) query(query string) string {
	// SQLite treats $N as a named parameter ordered by first appearance;
	// ?N has the numeric ordinal semantics used by PostgreSQL's $N.
	if s.dialect == SQLiteFixture {
		query = sqliteParameter.ReplaceAllString(query, `?${1}`)
		return storeTable.ReplaceAllString(query, `main.$0`)
	}
	return storeTable.ReplaceAllString(query, `"`+s.opts.SQL.Namespace+`"."$0"`)
}
func (s *SQLStore) exec(ctx context.Context, tx *sql.Tx, query string, args ...any) (sql.Result, error) {
	return tx.ExecContext(ctx, s.query(query), args...)
}
func (s *SQLStore) row(ctx context.Context, tx *sql.Tx, query string, args ...any) *sql.Row {
	return tx.QueryRowContext(ctx, s.query(query), args...)
}

func NewSQLStore(db *sql.DB, opts Options, dialect SQLDialect, auth SQLAuthorizer, index ExactIndex) (*SQLStore, error) {
	if dialect != PostgreSQL && dialect != SQLiteFixture {
		return nil, ErrScope
	}
	if opts.Enabled && (db == nil || auth == nil || index == nil || !validTarget(opts.SQL) ||
		!validTarget(opts.External) || !validExternalTarget(opts.External) || opts.ReconcilerID == "" || !opts.Capabilities.VersionFilter ||
		!opts.Capabilities.IsolatedNamespace || !opts.Capabilities.VerifiedReadiness) {
		return nil, ErrCapability
	}
	if opts.Enabled && ((dialect == PostgreSQL && (opts.SQL.Backend != "postgres" || !storeSchema.MatchString(opts.SQL.Namespace))) ||
		(dialect == SQLiteFixture && (opts.SQL.Backend != "sqlite-fixture" || opts.SQL.Namespace != "main"))) {
		return nil, ErrCapability
	}
	return &SQLStore{db: db, opts: opts, dialect: dialect, authorizer: auth, index: index}, nil
}

func ordinaryScope(scope Scope) bool {
	return scope.Tenant > 0 && scope.Tenant <= math.MaxInt64 && scope.KB != "" && scope.Knowledge != "" &&
		!scope.PersonalManaged && (scope.Kind == "file" || scope.Kind == "manual")
}

func scopeArgs(scope Scope) []any            { return []any{int64(scope.Tenant), scope.KB, scope.Knowledge} }
func sqlArgs(scope Scope, tail ...any) []any { return append(scopeArgs(scope), tail...) }
func flag(value bool) int {
	if value {
		return 1
	}
	return 0
}
func encode(value any) string { raw, _ := json.Marshal(value); return string(raw) }

func (s *SQLStore) transaction(ctx context.Context, scope Scope, permission Permission) (*sql.Tx, string, error) {
	if !s.opts.Enabled {
		return nil, "", ErrDisabled
	}
	if !ordinaryScope(scope) {
		return nil, "", ErrScope
	}
	isolation := sql.LevelReadCommitted
	if s.dialect == SQLiteFixture {
		isolation = sql.LevelSerializable
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: isolation})
	if err != nil {
		return nil, "", ErrStorage
	}
	if s.dialect == PostgreSQL {
		if _, err = s.exec(ctx, tx, "SET LOCAL statement_timeout = '5s'"); err == nil {
			_, err = s.exec(ctx, tx, "SET LOCAL lock_timeout = '2s'")
		}
		if err != nil {
			_ = tx.Rollback()
			return nil, "", ErrStorage
		}
	}
	principal, err := s.authorizer.Authorize(ctx, tx, scope, permission)
	if err != nil || principal == "" {
		_ = tx.Rollback()
		return nil, "", ErrRevoked
	}
	return tx, principal, nil
}

func (s *SQLStore) document(ctx context.Context, tx *sql.Tx, scope Scope, permission Permission, expectedPrincipal string) (storedDocument, error) {
	var row storedDocument
	// SQLite has no FOR UPDATE: taking its write reservation before the first
	// SELECT prevents a deferred-transaction read-to-write upgrade race.
	if s.dialect == SQLiteFixture {
		if _, err := s.exec(ctx, tx, `UPDATE rv_documents SET revision=revision
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3`, scopeArgs(scope)...); err != nil {
			return row, ErrStorage
		}
	}
	query := `SELECT tenant_id,kb_id,knowledge_id,kind,personal_managed,active_version,current_version,pending_task,
 revision,generation,access_epoch,read_allowed,write_allowed FROM rv_documents
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3`
	if s.dialect == PostgreSQL {
		query += " FOR UPDATE"
	}
	var personal, read, write int
	var tenant int64
	err := s.row(ctx, tx, query, scopeArgs(scope)...).Scan(&tenant, &row.Scope.KB, &row.Scope.Knowledge, &row.Scope.Kind, &personal,
		&row.Active, &row.Current, &row.Pending, &row.Revision, &row.Generation, &row.Epoch, &read, &write)
	if errors.Is(err, sql.ErrNoRows) {
		return row, ErrStale
	}
	if err != nil {
		return row, ErrStorage
	}
	row.Scope.Tenant = uint64(tenant)
	if personal != 0 || row.Scope != scope {
		return row, ErrScope
	}
	row.Read, row.Write = read == 1, write == 1
	// Recheck canonical guards after taking the document lock. Authorizer must
	// serialize grant revocation on its own authoritative permission rows too.
	if principal, err := s.authorizer.Authorize(ctx, tx, scope, permission); err != nil || principal == "" || principal != expectedPrincipal {
		return row, ErrRevoked
	}
	if (permission == ReadPermission && !row.Read) || (permission == WritePermission && (!row.Read || !row.Write)) {
		return row, ErrRevoked
	}
	return row, nil
}

func (s *SQLStore) capabilities(ctx context.Context) error {
	caps, err := s.index.Capabilities(ctx, s.opts.External)
	if err != nil || !caps.VersionFilter || !caps.IsolatedNamespace || !caps.VerifiedReadiness {
		return ErrCapability
	}
	return nil
}

func (s *SQLStore) target(version string, external bool) IndexTarget {
	target := s.opts.SQL
	if external {
		target = s.opts.External
	}
	target.Namespace += "/" + version
	return target
}

func (s *SQLStore) attempt(ctx context.Context, tx *sql.Tx, token Token) (storedAttempt, error) {
	var attempt storedAttempt
	var raw string
	err := s.row(ctx, tx, `SELECT token_json,base_revision,state,external_receipt FROM rv_attempts
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND version_id=$4`, sqlArgs(token.Scope, token.Version)...).
		Scan(&raw, &attempt.BaseRevision, &attempt.State, &attempt.External)
	if errors.Is(err, sql.ErrNoRows) {
		return attempt, ErrStale
	}
	if err != nil {
		return attempt, ErrStorage
	}
	if json.Unmarshal([]byte(raw), &attempt.Token) != nil || attempt.Token != token {
		return attempt, ErrStale
	}
	return attempt, nil
}

func currentAttempt(document storedDocument, attempt storedAttempt) error {
	token := attempt.Token
	if token.AccessEpoch != document.Epoch {
		return ErrRevoked
	}
	if document.Pending != "" {
		return ErrUnknown
	}
	if token.Generation != document.Generation || token.Version != document.Current ||
		token.Base != document.Active || attempt.BaseRevision != document.Revision || attempt.State != "candidate" {
		return ErrStale
	}
	return nil
}

// Bootstrap is an explicit system-only DML admission for an independently
// provisioned store. It is not a production migration or an import route.
func (s *SQLStore) Bootstrap(ctx context.Context, scope Scope, version string, rows []Output) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, principal, err := s.transaction(ctx, scope, AdminPermission)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if principal != s.opts.ReconcilerID {
		return ErrReconciler
	}
	digest, err := manifest(rows)
	if err != nil || !validIdentifier(version) {
		return ErrManifest
	}
	result, err := s.exec(ctx, tx, `INSERT INTO rv_documents
 (tenant_id,kb_id,knowledge_id,kind,personal_managed,active_version,current_version,pending_task,
 revision,generation,access_epoch,read_allowed,write_allowed) VALUES ($1,$2,$3,$4,0,$5,'','',1,0,1,1,1) ON CONFLICT DO NOTHING`, sqlArgs(scope, scope.Kind, version)...)
	if err != nil {
		return ErrStorage
	}
	if count, err := result.RowsAffected(); err != nil {
		return ErrStorage
	} else if count != 1 {
		return ErrStale
	}
	result, err = s.exec(ctx, tx, `INSERT INTO rv_versions (tenant_id,kb_id,knowledge_id,version_id,digest,payload,published)
 VALUES ($1,$2,$3,$4,$5,$6,1) ON CONFLICT DO NOTHING`, sqlArgs(scope, version, digest, encode(rows))...)
	if err != nil {
		return ErrStorage
	}
	if count, err := result.RowsAffected(); err != nil {
		return ErrStorage
	} else if count != 1 {
		return ErrStale
	}
	if err = s.insertIDs(ctx, tx, scope, version, rows); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return ErrUnknown
	}
	return nil
}

func (s *SQLStore) insertIDs(ctx context.Context, tx *sql.Tx, scope Scope, version string, rows []Output) error {
	for _, row := range rows {
		if _, err := s.exec(ctx, tx, `INSERT INTO rv_output_ids (tenant_id,kb_id,knowledge_id,output_id,version_id)
 VALUES ($1,$2,$3,$4,$5)`, sqlArgs(scope, row.ID, version)...); err != nil {
			return ErrManifest
		}
	}
	return nil
}

func (s *SQLStore) Begin(ctx context.Context, scope Scope, version, task string) (Token, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, principal, err := s.transaction(ctx, scope, WritePermission)
	if err != nil {
		return Token{}, err
	}
	defer tx.Rollback()
	doc, err := s.document(ctx, tx, scope, WritePermission, principal)
	if err != nil {
		return Token{}, err
	}
	if doc.Pending != "" {
		return Token{}, ErrUnknown
	}
	if !validIdentifier(version) || !validIdentifier(task) || version == doc.Active || doc.Generation >= math.MaxInt64 {
		return Token{}, ErrStale
	}
	if err = s.capabilities(ctx); err != nil {
		return Token{}, err
	}
	token := Token{Scope: scope, Version: version, Base: doc.Active, Task: task, Generation: doc.Generation + 1, AccessEpoch: doc.Epoch}
	result, err := s.exec(ctx, tx, `INSERT INTO rv_versions (tenant_id,kb_id,knowledge_id,version_id,digest,payload)
 VALUES ($1,$2,$3,$4,'','') ON CONFLICT DO NOTHING`, sqlArgs(scope, version)...)
	if err != nil {
		return Token{}, ErrStorage
	}
	if count, err := result.RowsAffected(); err != nil {
		return Token{}, ErrStorage
	} else if count != 1 {
		return Token{}, ErrStale
	}
	result, err = s.exec(ctx, tx, `INSERT INTO rv_attempts
 (tenant_id,kb_id,knowledge_id,version_id,task_id,token_json,base_revision,state,external_receipt)
 VALUES ($1,$2,$3,$4,$5,$6,$7,'candidate','') ON CONFLICT DO NOTHING`, sqlArgs(scope, version, task, encode(token), int64(doc.Revision))...)
	if err != nil {
		return Token{}, ErrStorage
	}
	if count, err := result.RowsAffected(); err != nil {
		return Token{}, ErrStorage
	} else if count != 1 {
		return Token{}, ErrStale
	}
	_, err = s.exec(ctx, tx, `UPDATE rv_documents SET current_version=$4,generation=$5
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3`, sqlArgs(scope, version, int64(token.Generation))...)
	if err != nil {
		return Token{}, ErrStorage
	}
	if err = tx.Commit(); err != nil {
		return Token{}, ErrUnknown
	}
	return token, nil
}

func (s *SQLStore) Stage(ctx context.Context, token Token, rows []Output) (Receipt, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, principal, err := s.transaction(ctx, token.Scope, WritePermission)
	if err != nil {
		return Receipt{}, err
	}
	defer tx.Rollback()
	doc, err := s.document(ctx, tx, token.Scope, WritePermission, principal)
	if err != nil {
		return Receipt{}, err
	}
	attempt, err := s.attempt(ctx, tx, token)
	if err != nil {
		return Receipt{}, err
	}
	if err = currentAttempt(doc, attempt); err != nil {
		return Receipt{}, err
	}
	var previousDigest string
	if err = s.row(ctx, tx, `SELECT digest FROM rv_versions
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND version_id=$4`, sqlArgs(token.Scope, token.Version)...).Scan(&previousDigest); err != nil {
		return Receipt{}, ErrStorage
	}
	if previousDigest != "" {
		return Receipt{}, ErrStale
	}
	digest, err := manifest(rows)
	if err != nil {
		return Receipt{}, err
	}
	if err = s.insertIDs(ctx, tx, token.Scope, token.Version, rows); err != nil {
		return Receipt{}, err
	}
	result, err := s.exec(ctx, tx, `UPDATE rv_versions SET digest=$5,payload=$6
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND version_id=$4 AND payload=''`,
		sqlArgs(token.Scope, token.Version, digest, encode(rows))...)
	if err != nil {
		return Receipt{}, ErrStorage
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return Receipt{}, ErrStale
	}
	if err = tx.Commit(); err != nil {
		return Receipt{}, ErrUnknown
	}
	r := receipt(token, digest, rows, s.target(token.Version, false))
	r.Readiness = Readiness{Token: token, Target: r.Target, Digest: digest, Revision: token.Generation, Queryable: true}
	return r, nil
}

// Fail terminates only a current unclaimed candidate. Inflight/unknown work
// must go through system reconciliation; no version or output is deleted.
func (s *SQLStore) Fail(ctx context.Context, token Token) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, principal, err := s.transaction(ctx, token.Scope, WritePermission)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	doc, err := s.document(ctx, tx, token.Scope, WritePermission, principal)
	if err != nil {
		return err
	}
	attempt, err := s.attempt(ctx, tx, token)
	if err != nil {
		return err
	}
	if err = currentAttempt(doc, attempt); err != nil {
		return err
	}
	_, err = s.exec(ctx, tx, `UPDATE rv_attempts SET state='failed'
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND version_id=$4`, sqlArgs(token.Scope, token.Version)...)
	if err != nil {
		return ErrStorage
	}
	if err = tx.Commit(); err != nil {
		return ErrUnknown
	}
	return nil
}

func (s *SQLStore) loadVersion(ctx context.Context, tx *sql.Tx, scope Scope, version string) (string, []Output, error) {
	var actualVersion, digest, payload string
	err := s.row(ctx, tx, `SELECT version_id,digest,payload FROM rv_versions
	 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND version_id=$4`, sqlArgs(scope, version)...).Scan(&actualVersion, &digest, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrManifest
	}
	if err != nil {
		return "", nil, ErrStorage
	}
	if actualVersion != version {
		return "", nil, ErrManifest
	}
	var rows []Output
	if json.Unmarshal([]byte(payload), &rows) != nil {
		return "", nil, ErrManifest
	}
	actual, err := manifest(rows)
	if err != nil || actual != digest {
		return "", nil, ErrManifest
	}
	return digest, rows, nil
}

func (s *SQLStore) verifyExternal(ctx context.Context, token Token, r Receipt, digest string, rows []Output) error {
	target := s.target(token.Version, true)
	proof := Readiness{Token: token, Target: target, Digest: digest, Revision: token.Generation, Queryable: true}
	if r.Token != token || r.Scope != token.Scope || r.Version != token.Version || r.Digest != digest ||
		r.Target != target || r.Revision != token.Generation || r.Readiness != proof || !sameIDs(r.IDs, rows) {
		return ErrManifest
	}
	if err := s.capabilities(ctx); err != nil {
		return err
	}
	if err := s.index.Probe(ctx, IndexProbe{Scope: token.Scope, Version: token.Version, Target: target, Digest: digest, IDs: r.IDs}); err != nil {
		return ErrIndexMissing
	}
	return nil
}

func (s *SQLStore) ConfirmExternal(ctx context.Context, token Token, r Receipt) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, principal, err := s.transaction(ctx, token.Scope, WritePermission)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	doc, err := s.document(ctx, tx, token.Scope, WritePermission, principal)
	if err != nil {
		return err
	}
	attempt, err := s.attempt(ctx, tx, token)
	if err != nil {
		return err
	}
	if err = currentAttempt(doc, attempt); err != nil {
		return err
	}
	digest, rows, err := s.loadVersion(ctx, tx, token.Scope, token.Version)
	if err != nil {
		return err
	}
	if err = s.verifyExternal(ctx, token, r, digest, rows); err != nil {
		return err
	}
	_, err = s.exec(ctx, tx, `UPDATE rv_attempts SET external_receipt=$5
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND version_id=$4`, sqlArgs(token.Scope, token.Version, encode(r))...)
	if err != nil {
		return ErrStorage
	}
	// Persist the recovery barrier BEFORE a publication can be attempted. Even
	// a rolled-back claim remains blocked by this earlier readiness commit.
	_, err = s.exec(ctx, tx, `UPDATE rv_documents SET pending_task=$4
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3`, sqlArgs(token.Scope, token.Task)...)
	if err != nil {
		return ErrStorage
	}
	if err = tx.Commit(); err != nil {
		return ErrUnknown
	}
	s.admissions.Store(token, true)
	return nil
}

// Publish first durably claims the operation, then commits pointer + receipt in
// one canonical SQL transaction. A duplicate inflight operation is never replayed.
// Claim-commit errors never proceed to the publication transaction.
func (s *SQLStore) Publish(ctx context.Context, token Token) (resultErr error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.claim(ctx, token); err != nil {
		return err
	}
	tx, principal, err := s.transaction(ctx, token.Scope, WritePermission)
	if err != nil {
		return err
	}
	defer s.rollbackPublication(tx, token, &resultErr)
	doc, err := s.document(ctx, tx, token.Scope, WritePermission, principal)
	if err != nil {
		return err
	}
	attempt, err := s.attempt(ctx, tx, token)
	if err != nil {
		return err
	}
	if doc.Epoch != token.AccessEpoch {
		return ErrRevoked
	}
	if doc.Pending != token.Task || attempt.State != "inflight" || doc.Active != token.Base ||
		doc.Revision != attempt.BaseRevision || doc.Generation != token.Generation || doc.Current != token.Version {
		return ErrStale
	}
	digest, rows, err := s.loadVersion(ctx, tx, token.Scope, token.Version)
	if err != nil {
		return err
	}
	var external Receipt
	if json.Unmarshal([]byte(attempt.External), &external) != nil {
		return ErrNotReady
	}
	if err = s.verifyExternal(ctx, token, external, digest, rows); err != nil {
		return err
	}
	result, err := s.exec(ctx, tx, `UPDATE rv_documents SET active_version=$4,revision=revision+1
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND active_version=$5 AND revision=$6
 AND generation=$7 AND access_epoch=$8 AND pending_task=$9 AND read_allowed=1 AND write_allowed=1`,
		sqlArgs(token.Scope, token.Version, token.Base, int64(attempt.BaseRevision), int64(token.Generation), int64(token.AccessEpoch), token.Task)...)
	if err != nil {
		return ErrStorage
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return ErrStale
	}
	_, err = s.exec(ctx, tx, `INSERT INTO rv_publications (tenant_id,kb_id,knowledge_id,task_id,token_json)
 VALUES ($1,$2,$3,$4,$5)`, sqlArgs(token.Scope, token.Task, encode(token))...)
	if err != nil {
		return ErrStorage
	}
	_, err = s.exec(ctx, tx, `UPDATE rv_attempts SET state='published'
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND version_id=$4`, sqlArgs(token.Scope, token.Version)...)
	if err != nil {
		return ErrStorage
	}
	if _, err = s.exec(ctx, tx, `UPDATE rv_versions SET published=1
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND version_id=$4`, sqlArgs(token.Scope, token.Version)...); err != nil {
		return ErrStorage
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("%w: publication commit", ErrUnknown)
	}
	// An acknowledgement failure cannot reverse the durable SQL decision.
	if err = s.acknowledge(ctx, token); err != nil {
		return fmt.Errorf("%w: publication acknowledgement", ErrUnknown)
	}
	return nil
}

func (s *SQLStore) claim(ctx context.Context, token Token) (resultErr error) {
	tx, principal, err := s.transaction(ctx, token.Scope, WritePermission)
	if err != nil {
		return err
	}
	defer s.rollbackPublication(tx, token, &resultErr)
	doc, err := s.document(ctx, tx, token.Scope, WritePermission, principal)
	if err != nil {
		return err
	}
	attempt, err := s.attempt(ctx, tx, token)
	if err != nil {
		return err
	}
	if doc.Pending != "" && (doc.Pending != token.Task || attempt.State != "candidate") {
		return ErrUnknown
	}
	checked := doc
	checked.Pending = ""
	if err = currentAttempt(checked, attempt); err != nil {
		return err
	}
	if attempt.External == "" {
		return ErrNotReady
	}
	if doc.Pending != token.Task {
		return ErrUnknown
	}
	// Consume before the first uncertain operation. A retry or a new process
	// cannot mint another admission by re-reading/re-confirming readiness.
	if _, ok := s.admissions.LoadAndDelete(token); !ok {
		return ErrUnknown
	}
	_, err = s.exec(ctx, tx, `UPDATE rv_attempts SET state='inflight'
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND version_id=$4`, sqlArgs(token.Scope, token.Version)...)
	if err != nil {
		return ErrStorage
	}
	_, err = s.exec(ctx, tx, `UPDATE rv_documents SET pending_task=$4
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3`, sqlArgs(token.Scope, token.Task)...)
	if err != nil {
		return ErrStorage
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("%w: claim commit", ErrUnknown)
	}
	return nil
}

func (s *SQLStore) rollbackPublication(tx *sql.Tx, token Token, result *error) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		s.admissions.Delete(token)
		*result = fmt.Errorf("%w: rollback acknowledgement", ErrUnknown)
	}
}

func (s *SQLStore) acknowledge(ctx context.Context, token Token) error {
	tx, principal, err := s.transaction(ctx, token.Scope, WritePermission)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	doc, err := s.document(ctx, tx, token.Scope, WritePermission, principal)
	if err != nil {
		return err
	}
	if doc.Epoch != token.AccessEpoch || doc.Pending != token.Task {
		return ErrStale
	}
	var raw string
	if err = s.row(ctx, tx, `SELECT token_json FROM rv_publications WHERE
 tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND task_id=$4`, sqlArgs(token.Scope, token.Task)...).Scan(&raw); err != nil {
		return ErrUnknown
	}
	if raw != encode(token) {
		return ErrManifest
	}
	_, err = s.exec(ctx, tx, `UPDATE rv_documents SET pending_task=''
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND pending_task=$4`, sqlArgs(token.Scope, token.Task)...)
	if err != nil {
		return ErrStorage
	}
	return tx.Commit()
}

// Reconcile locks the same primary row as the publisher. A committed receipt
// is an immutable fact; absence under the lock is fenced by rejecting the
// intent, preventing a delayed publisher from applying it later. No pointer
// rollback, permission restoration, external replay or cleanup occurs here.
func (s *SQLStore) Reconcile(ctx context.Context, token Token, authority ReconcileAuthority) (DecisionRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var decision DecisionRecord
	tx, principal, err := s.transaction(ctx, token.Scope, ReconcilePermission)
	if err != nil {
		return decision, err
	}
	defer tx.Rollback()
	if !authority.System || principal != s.opts.ReconcilerID || authority.Principal != principal || authority.Receipt == "" || token.Task == "" || authority.Receipt != token.Task {
		return decision, ErrReconciler
	}
	doc, err := s.document(ctx, tx, token.Scope, ReconcilePermission, principal)
	if err != nil {
		return decision, err
	}
	var previous string
	err = s.row(ctx, tx, `SELECT record_json FROM rv_resolutions
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND task_id=$4`, sqlArgs(token.Scope, token.Task)...).Scan(&previous)
	if err == nil {
		if json.Unmarshal([]byte(previous), &decision) != nil || decision.Token != token || decision.Authority != authority {
			return decision, ErrStale
		}
		return decision, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return decision, ErrStorage
	}
	attempt, err := s.attempt(ctx, tx, token)
	if err != nil {
		return decision, err
	}
	var published string
	err = s.row(ctx, tx, `SELECT token_json FROM rv_publications
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND task_id=$4`, sqlArgs(token.Scope, token.Task)...).Scan(&published)
	outcome := Rejected
	if err == nil {
		if published != encode(token) || attempt.State != "published" {
			return decision, ErrManifest
		}
		outcome = Committed
	} else if errors.Is(err, sql.ErrNoRows) {
		if attempt.State == "published" {
			return decision, ErrUnknown
		}
		if _, err = s.exec(ctx, tx, `UPDATE rv_attempts SET state='rejected'
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND version_id=$4`, sqlArgs(token.Scope, token.Version)...); err != nil {
			return decision, ErrStorage
		}
	} else {
		return decision, ErrStorage
	}
	decision = DecisionRecord{Token: token, Outcome: outcome, Authority: authority,
		ObservedAccessEpoch: doc.Epoch, AuthorityChanged: doc.Epoch != token.AccessEpoch, ObservedRead: doc.Read, ObservedWrite: doc.Write}
	_, err = s.exec(ctx, tx, `INSERT INTO rv_resolutions (tenant_id,kb_id,knowledge_id,task_id,record_json)
 VALUES ($1,$2,$3,$4,$5)`, sqlArgs(token.Scope, token.Task, encode(decision))...)
	if err != nil {
		return DecisionRecord{}, ErrStorage
	}
	_, err = s.exec(ctx, tx, `UPDATE rv_documents SET pending_task=''
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3 AND pending_task=$4`, sqlArgs(token.Scope, token.Task)...)
	if err != nil {
		return DecisionRecord{}, ErrStorage
	}
	if err = tx.Commit(); err != nil {
		return DecisionRecord{}, ErrUnknown
	}
	s.admissions.Delete(token)
	return decision, nil
}

func (s *SQLStore) SetAccess(ctx context.Context, scope Scope, read, write bool) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, principal, err := s.transaction(ctx, scope, AdminPermission)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if principal != s.opts.ReconcilerID {
		return ErrReconciler
	}
	doc, err := s.document(ctx, tx, scope, AdminPermission, principal)
	if err != nil {
		return err
	}
	if doc.Epoch >= math.MaxInt64 {
		return ErrStale
	}
	_, err = s.exec(ctx, tx, `UPDATE rv_documents SET access_epoch=access_epoch+1,read_allowed=$4,write_allowed=$5
 WHERE tenant_id=$1 AND kb_id=$2 AND knowledge_id=$3`, sqlArgs(scope, flag(read), flag(write))...)
	if err != nil {
		return ErrStorage
	}
	if err = tx.Commit(); err != nil {
		return ErrUnknown
	}
	return nil
}

func (s *SQLStore) ReadActive(ctx context.Context, scope Scope, expected string) (ExactSnapshot, error) {
	return s.read(ctx, scope, expected, false, IndexTarget{}, false)
}

func (s *SQLStore) ReadIndexed(ctx context.Context, scope Scope, expected string, target IndexTarget) (ExactSnapshot, error) {
	return s.read(ctx, scope, expected, true, target, false)
}

func (s *SQLStore) read(ctx context.Context, scope Scope, expected string, indexed bool, target IndexTarget, retained bool) (ExactSnapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var snapshot ExactSnapshot
	tx, principal, err := s.transaction(ctx, scope, ReadPermission)
	if err != nil {
		return snapshot, err
	}
	defer tx.Rollback()
	doc, err := s.document(ctx, tx, scope, ReadPermission, principal)
	if err != nil {
		return snapshot, err
	}
	// Exact expected version and permission are checked BEFORE any body query.
	if !validIdentifier(expected) || (!retained && doc.Active != expected) {
		return snapshot, ErrStale
	}
	var expiry int64
	if retained {
		err = s.row(ctx, tx, `SELECT r.expires_at FROM rv_retention r JOIN rv_versions v
 ON r.tenant_id=v.tenant_id AND r.kb_id=v.kb_id AND r.knowledge_id=v.knowledge_id AND r.version_id=v.version_id
 WHERE r.tenant_id=$1 AND r.kb_id=$2 AND r.knowledge_id=$3 AND r.version_id=$4 AND v.published=1`, sqlArgs(scope, expected)...).Scan(&expiry)
		if errors.Is(err, sql.ErrNoRows) {
			return snapshot, ErrRetention
		}
		if err != nil {
			return snapshot, ErrStorage
		}
		if expiry <= time.Now().UnixMilli() {
			return snapshot, ErrRetention
		}
	}
	if indexed && target != s.target(expected, true) {
		return snapshot, ErrManifest
	}
	digest, rows, err := s.loadVersion(ctx, tx, scope, expected)
	if err != nil {
		return snapshot, err
	}
	if indexed {
		if err = s.capabilities(ctx); err != nil {
			return snapshot, err
		}
		ids := make([]string, len(rows))
		for i := range rows {
			ids[i] = rows[i].ID
		}
		if err = s.index.Probe(ctx, IndexProbe{Scope: scope, Version: expected, Target: target, Digest: digest, IDs: ids}); err != nil {
			return snapshot, ErrIndexMissing
		}
	}
	if retained && expiry <= time.Now().UnixMilli() {
		return snapshot, ErrRetention
	}
	if err = tx.Commit(); err != nil {
		return snapshot, ErrStorage
	}
	return ExactSnapshot{Scope: scope, Version: expected, Digest: digest, Revision: doc.Revision, Outputs: rows}, nil
}
