package access

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
)

func newNativeD1Parent(ctx context.Context, s *WebKnowledgeReadScope, r nativeDefaultNamespaceRequest) (*nativeD1NamespaceParent, error) {
	count, bytes, err := types.CheckNativeWikiNamespaceD1PlainObservations(ctx)
	if err != nil {
		return nil, err
	}
	add := func(values ...string) bool {
		for _, v := range values {
			if len(v) > 256 {
				return false
			}
			bytes += uint64(len(v))
			if bytes > 1<<20 {
				return false
			}
		}
		return true
	}
	if !add(r.KB, s.workspaces.principal.ID) || len(r.Sources) > 4096 || len(s.kbs) > 4096 || len(s.selections) > 4096 || len(s.workspaces.tenantIDs) > 4096 {
		return nil, &types.WikiMetadataReadBudgetError{}
	}
	count += uint64(len(r.Sources) + len(s.kbs) + len(s.selections) + len(s.workspaces.tenantIDs))
	for _, id := range r.Sources {
		if !add(id) {
			return nil, &types.WikiMetadataReadBudgetError{}
		}
	}
	for id := range s.kbs {
		if !add(id) {
			return nil, &types.WikiMetadataReadBudgetError{}
		}
	}
	for id, selection := range s.selections {
		if len(selection.IDs) > 4096 || !add(id) {
			return nil, &types.WikiMetadataReadBudgetError{}
		}
		count += uint64(len(selection.IDs))
		for _, doc := range selection.IDs {
			if !add(doc) {
				return nil, &types.WikiMetadataReadBudgetError{}
			}
		}
	}
	s.observedMu.Lock()
	if len(s.observed) > 4096 {
		s.observedMu.Unlock()
		return nil, &types.WikiMetadataReadBudgetError{}
	}
	count += uint64(len(s.observed))
	for id, b := range s.observed {
		if !add(id, b.kb) {
			s.observedMu.Unlock()
			return nil, &types.WikiMetadataReadBudgetError{}
		}
	}
	if count > 16384 {
		s.observedMu.Unlock()
		return nil, &types.WikiMetadataReadBudgetError{}
	}
	candidates := make(map[string]string, len(s.observed)+len(r.Sources))
	for id, b := range s.observed {
		candidates[id] = b.kb
	}
	s.observedMu.Unlock()
	for _, id := range r.Sources {
		if kb, exists := candidates[id]; exists && kb != r.KB {
			return nil, ErrForbidden
		}
		candidates[id] = r.KB
	}
	if len(candidates) > 4096 {
		return nil, &types.WikiMetadataReadBudgetError{}
	}
	limited, cancel := context.WithTimeout(ctx, 2*time.Second)
	return &nativeD1NamespaceParent{base: limited, cancel: cancel, candidates: candidates, encoded: bytes}, nil
}

func (op *nativeDefaultNamespaceOperation) openD1Prefix() error {
	d := op.d1
	if d == nil || d.lifetimes != 0 {
		return types.ErrNativeWikiNamespaceD1
	}
	d.phase = types.NativeWikiNamespaceD1PhasePrefix
	d.lifetimes++
	return op.openNamespaceLifetime(d.fork, d.inventory, true)
}
func (op *nativeDefaultNamespaceOperation) closeD1Prefix(cause error) error {
	if op.d1 == nil || op.d1.phase != types.NativeWikiNamespaceD1PhasePrefix {
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	return op.owner.close(cause == nil, cause)
}
func (op *nativeDefaultNamespaceOperation) openD1Fresh() error {
	d := op.d1
	if d == nil || d.phase != types.NativeWikiNamespaceD1PhaseFrame || d.lifetimes != 2 || op.owner == nil {
		return types.ErrNativeWikiNamespaceD1
	}
	select {
	case <-op.owner.state.done:
	default:
		return ErrNativeWikiNamespaceReleaseUnconfirmed
	}
	op.owner.state.mu.Lock()
	released := op.owner.state.phase == nativeA0Closed && !op.owner.state.quarantined && op.owner.state.releaseErr == nil
	op.owner.state.mu.Unlock()
	if !released {
		return ErrNativeWikiNamespaceReleaseUnconfirmed
	}
	d.phase = types.NativeWikiNamespaceD1PhaseFresh
	d.lifetimes++
	return op.openNamespaceLifetime(d.fork, d.inventory, true)
}
func (op *nativeDefaultNamespaceOperation) closeD1Fresh(cause error) error {
	if op.d1 == nil || op.d1.phase != types.NativeWikiNamespaceD1PhaseFresh {
		return errors.Join(cause, types.ErrNativeWikiNamespaceD1)
	}
	return op.owner.close(cause == nil, cause)
}
func (op *nativeDefaultNamespaceOperation) checkD1ReleasedLegacy(ctx context.Context) error {
	// INCOMPLETE: fixed root-only legacy terminal grammar is still required.
	// Do not use the original root or manufacture successful observation checks.
	return errors.Join(types.ErrNativeWikiNamespaceD1, ctx.Err())
}

type nativeD1TxRequest struct {
	begin  bool
	result chan error
}

// Executed only by the resource owner goroutine. Every short transaction has
// its own raw lifetime, independent of the query/operation deadline.
func (s *nativeA0State) ownD1ShortTx(begin bool) error {
	s.mu.Lock()
	if !s.rootRead || s.conn == nil || s.current != nil || s.driverInFlight != 0 || s.tx != nil && begin {
		s.poison = errors.Join(s.poison, types.ErrNativeWikiNamespaceD1)
		s.mu.Unlock()
		return types.ErrNativeWikiNamespaceD1
	}
	if begin {
		if s.phase != nativeA0Active || s.poison != nil || s.ctx.Err() != nil || !s.rootBusy {
			err := errors.Join(types.ErrNativeWikiNamespaceD1, s.poison, s.ctx.Err())
			s.mu.Unlock()
			return err
		}
		if s.d1.txAttempts >= 131072 {
			s.mu.Unlock()
			return &types.WikiMetadataReadBudgetError{}
		}
		s.d1.txAttempts++
		s.pendingBegin = true
		conn := s.conn
		s.mu.Unlock()
		life, end := context.WithCancel(context.Background())
		tx, err := conn.BeginTx(life, &sql.TxOptions{ReadOnly: true})
		s.mu.Lock()
		s.pendingBegin = false
		s.tx = tx
		s.endShortTx = end
		s.poison = errors.Join(s.poison, err)
		s.mu.Unlock()
		return err
	}
	tx, end := s.tx, s.endShortTx
	commit := s.poison == nil && s.ctx.Err() == nil
	s.mu.Unlock()
	var err error
	if tx == nil {
		err = types.ErrNativeWikiNamespaceD1
	} else if commit {
		err = tx.Commit()
	} else {
		err = tx.Rollback()
	}
	if end != nil {
		end()
	}
	s.mu.Lock()
	s.tx = nil
	s.endShortTx = nil
	s.rootBusy = false
	s.poison = errors.Join(s.poison, err)
	s.mu.Unlock()
	return err
}

func (s *nativeA0State) beginD1Call(ctx context.Context) error {
	s.mu.Lock()
	if !s.rootRead {
		s.mu.Unlock()
		return nil
	}
	if s.rootBusy || s.current != nil || s.tx != nil || s.phase != nativeA0Active || s.poison != nil || ctx.Err() != nil {
		err := errors.Join(types.ErrNativeWikiNamespaceD1, s.poison, ctx.Err())
		s.poison = errors.Join(s.poison, err)
		s.mu.Unlock()
		return err
	}
	s.rootBusy = true
	s.mu.Unlock()
	r := &nativeD1TxRequest{begin: true, result: make(chan error, 1)}
	select {
	case s.d1Requests <- r:
		return <-r.result
	case <-s.done:
		return ErrNativeWikiNamespaceExpired
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s *nativeA0State) endD1Call() error {
	r := &nativeD1TxRequest{result: make(chan error, 1)}
	select {
	case s.d1Requests <- r:
		return <-r.result
	case <-s.done:
		return ErrNativeWikiNamespaceExpired
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

// Two closed metadata recipes run once on each actually acquired resource.
// No query string, destination, callback or connection escapes this owner.
func (s *nativeA0State) checkD1Profile() error {
	query := func(second bool) (result error) {
		s.mu.Lock()
		if s.d1.queries >= 131072 {
			s.mu.Unlock()
			return &types.WikiMetadataReadBudgetError{}
		}
		s.d1.queries++
		if second {
			s.d1.profileKinds[types.NativeWikiNamespaceD1ProfileOctetLength]++
		} else {
			s.d1.profileKinds[types.NativeWikiNamespaceD1ProfileEncoding]++
		}
		if err := s.d1.reserve(2048, 2); err != nil {
			s.mu.Unlock()
			return err
		}
		tx, conn := s.tx, s.conn
		s.d1.actualDriverQueries++
		s.mu.Unlock()
		var rows *sql.Rows
		var err error
		if second {
			const statement = "SELECT name,builtin,type,enc,narg,flags FROM pragma_function_list WHERE name='octet_length'"
			if tx != nil {
				rows, err = tx.QueryContext(s.ctx, statement)
			} else {
				rows, err = conn.QueryContext(s.ctx, statement)
			}
		} else {
			if tx != nil {
				rows, err = tx.QueryContext(s.ctx, "PRAGMA encoding")
			} else {
				rows, err = conn.QueryContext(s.ctx, "PRAGMA encoding")
			}
		}
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.d1.registeredRows++
		s.mu.Unlock()
		defer func() { result = errors.Join(result, rows.Close(), rows.Err()) }()
		if !rows.Next() {
			return errors.Join(types.ErrNativeWikiNamespaceD1, rows.Err())
		}
		if second {
			var name, typ, enc string
			var builtin, narg, flags int64
			if err = rows.Scan(&name, &builtin, &typ, &enc, &narg, &flags); err != nil {
				return err
			}
			if name != "octet_length" || builtin != 1 || typ != "s" || enc != "utf8" || narg != 1 || flags != 0x200800 {
				return types.ErrNativeWikiNamespaceD1
			}
		} else {
			var encoding string
			if err = rows.Scan(&encoding); err != nil {
				return err
			}
			if encoding != "UTF-8" {
				return types.ErrNativeWikiNamespaceD1
			}
		}
		if rows.Next() {
			return types.ErrNativeWikiNamespaceD1
		}
		return rows.Err()
	}
	if err := query(false); err != nil {
		return err
	}
	return query(true)
}

// Fixed collaborators are private to one operation and current owner. The
// original resolver and scope identities remain unchanged for binding checks.
type nativeD1NamespaceReaders struct {
	users     WebUserLookup
	members   WebMembershipLookup
	tenants   WebTenantLookup
	kbs       WebKnowledgeLookup
	documents WebDocumentLookup
}

func (d *nativeD1NamespaceParent) check(ctx context.Context) error {
	if d == nil || d.op == nil || d.owner == nil || d.owner.state == nil || d.op.finished.Load() {
		return types.ErrNativeWikiNamespaceD1
	}
	if ctx == nil {
		return ErrNativeWikiNamespaceNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s := d.owner.state
	s.mu.Lock()
	valid := s.phase == nativeA0Active && s.poison == nil && !s.quarantined && s.ctx.Err() == nil && s.d1 == d && ctx.Value(nativeA0FrameKey{}) == s.identity && ctx.Value(nativeA0CallKey{}) == nil
	cause := errors.Join(s.poison, s.ctx.Err())
	s.mu.Unlock()
	if !valid {
		return errors.Join(types.ErrNativeWikiNamespaceD1, cause)
	}
	return d.op.checkBinding(ctx)
}

func (a *WebWorkspaceAccess) revalidateD1(ctx context.Context, d *nativeD1NamespaceParent) error {
	if a == nil || a.resolver == nil {
		return ErrForbidden
	}
	if err := d.check(ctx); err != nil {
		return err
	}
	if err := a.MatchesContext(ctx); err != nil {
		return err
	}
	r := d.readers
	fresh, err := a.resolver.resolveWithReaders(ctx, a.scope, r.users, r.members, r.tenants)
	if err != nil {
		return err
	}
	if !sameWebWorkspaceAccess(a, fresh) {
		return ErrForbidden
	}
	return d.check(ctx)
}

func (s *WebKnowledgeReadScope) revalidateNamespace(ctx context.Context) error {
	if s == nil || s.workspaces == nil {
		return ErrForbidden
	}
	if s.d1 != nil {
		return s.workspaces.revalidateD1(ctx, s.d1)
	}
	return s.workspaces.Revalidate(ctx)
}

func (s *WebKnowledgeReadScope) readKBForNamespace(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	if s.d1 == nil {
		return s.lookup.GetKnowledgeBaseByIDOnly(ctx, id)
	}
	if err := s.d1.check(ctx); err != nil {
		return nil, err
	}
	if s.d1.readers.kbs == nil {
		return nil, types.ErrNativeWikiNamespaceD1
	}
	return s.d1.readers.kbs.GetKnowledgeBaseByIDOnly(ctx, id)
}
func (s *WebKnowledgeReadScope) readDocumentForNamespace(ctx context.Context, id string) (*types.Knowledge, error) {
	if s.d1 == nil {
		return s.documents.GetKnowledgeByIDOnly(ctx, id)
	}
	if err := s.d1.check(ctx); err != nil {
		return nil, err
	}
	if s.d1.readers.documents == nil {
		return nil, types.ErrNativeWikiNamespaceD1
	}
	return s.d1.readers.documents.GetKnowledgeByIDOnly(ctx, id)
}
