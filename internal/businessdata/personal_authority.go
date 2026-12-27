package businessdata

import (
	"context"
	"database/sql"
	"errors"
)

// AuthorityRequest is server-owned request attribution, never client ACL data.
type AuthorityRequest struct {
	UserID        string
	SourceID      string
	EntryPoint    EntryPoint
	OriginHeaders []string
}

// AuthorityLoader loads the catalog and grants in one bounded control-plane
// transaction. HTTP requests cannot supply their own authority snapshots.
type AuthorityLoader interface {
	LoadAuthority(context.Context, AuthorityRequest) (Catalog, VerifiedGrant, error)
}

// PGPersonalAuthority is the server-side Personal catalog/grant/policy loader.
type PGPersonalAuthority struct{ Configs *PGSourceConfigs }

// LoadAuthority resolves the current server-owned source catalog, grants and policy.
func (p *PGPersonalAuthority) LoadAuthority(
	ctx context.Context, request AuthorityRequest,
) (Catalog, VerifiedGrant, error) {
	if p == nil || p.Configs == nil || p.Configs.Control == nil || p.Configs.Control.pools == nil {
		return Catalog{}, VerifiedGrant{}, codeError(CodeCoordinatorUnavailable)
	}
	if request.UserID == "" || len(request.UserID) > 128 || containsControl(request.UserID) ||
		request.SourceID == "" || len(request.SourceID) > 128 || containsControl(request.SourceID) ||
		(request.EntryPoint != EntryPointExternal && request.EntryPoint != EntryPointIsolated) {
		return Catalog{}, VerifiedGrant{}, codeError(CodeInvalidArguments)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var catalog Catalog
	var grant VerifiedGrant
	err := p.Configs.Control.pools.withBusinessTx(ctx, p.Configs.now().Add(PGStatementTimeout), "",
		func(txCtx context.Context, tx *sql.Tx, _ pgTxTiming) error {
			// Discovery and pre-compile authority reads require the current
			// platform role before inspecting any source/catalog/grant state.
			owner, err := lockBusinessOwner(txCtx, tx, request.UserID, false)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && !owner.allowed()) {
				return codeError(CodePermissionDenied)
			}
			if err != nil {
				return err
			}
			source, err := readSourceRowTx(txCtx, tx, request.SourceID, true)
			if err != nil || !source.Enabled || source.Tombstone.Valid ||
				source.ConfigVersion < 1 || source.CatalogVersion < 1 {
				return codeError(CodeSourceUnavailable)
			}
			catalog, err = loadCatalogTx(txCtx, tx, request.SourceID,
				source.CatalogVersion, source.ConfigVersion, false)
			if err != nil {
				return err
			}
			grant, err = loadGrantTx(txCtx, tx, request.UserID, request.SourceID,
				source.ConfigVersion, source.CatalogVersion)
			if err != nil {
				return err
			}
			var enabled, isolated, audit bool
			var origins string
			if err := tx.QueryRowContext(txCtx, `SELECT enabled, allow_isolated_access,
audit_required, allowed_origins::text FROM business_data_policy WHERE namespace=$1 FOR SHARE`,
				PGNamespaceDefault).Scan(&enabled, &isolated, &audit, &origins); err != nil || !audit {
				return codeError(CodeCoordinatorUnavailable)
			}
			gate := policyGateCode(&VerifiedInvocation{
				entryPoint:    request.EntryPoint,
				originHeaders: append([]string(nil), request.OriginHeaders...),
			}, enabled, isolated, origins)
			if gate != "" {
				return codeError(gate)
			}
			return nil
		})
	if err != nil {
		return Catalog{}, VerifiedGrant{}, fixedPublicError(err, CodeCoordinatorUnavailable)
	}
	return catalog, grant, nil
}

// WithIdentityProvider makes a request-local facade copy. It never changes the
// shared service; only the trusted adapter supplies a request-bound provider.
func (s *Service) WithIdentityProvider(provider PersonalIdentityProvider) *Service {
	if s == nil {
		return nil
	}
	copyService := *s
	copyService.identity = provider
	return &copyService
}

// VisibleTools is discovery only: no query log, lease, MySQL or usage event.
// Every call resolves live identity/authority and returns no cross-request cache.
func (s *Service) VisibleTools(
	ctx context.Context, bearer string, entry EntryPoint, origins []string,
) ([]ToolName, error) {
	if s == nil || !s.Enabled() || s.authority == nil {
		return []ToolName{}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id, err := s.resolveIdentity(ctx, bearer)
	if err != nil {
		return nil, err
	}
	if code := s.validateLiveIdentity(ctx, id); code != "" {
		return nil, codeError(code)
	}
	if !BusinessOriginAllowed(origins, s.cfg.AllowedOrigins) ||
		(entry == EntryPointIsolated && !s.cfg.AllowIsolated) {
		return []ToolName{}, nil
	}
	catalog, grant, err := s.authority.LoadAuthority(ctx, AuthorityRequest{
		UserID: id.userID, SourceID: s.sourceID, EntryPoint: entry, OriginHeaders: origins,
	})
	if err != nil {
		return nil, err
	}
	if !validAuthoritySnapshot(catalog, grant) {
		return []ToolName{}, nil
	}
	visible := map[ToolName]bool{}
	if len(VisibleTables(catalog, grant)) > 0 {
		visible[ToolListDataTables] = true
	}
	for _, table := range catalog.Tables {
		if !table.Usable() {
			continue
		}
		if len(VisibleFields(catalog, grant, table.TableID)) > 0 {
			visible[ToolGetTableSchema] = true
		}
		tg, ok := grant.Tables[table.TableID]
		if !ok || !tg.Actions.Query || !rowPolicyUsable(tg) {
			continue
		}
		for _, field := range table.Fields {
			if field.Enabled && isValidGrantFieldUse(grant, table.TableID, field.FieldID, UseProject) {
				visible[ToolQueryBusinessData] = true
			}
		}
	}
	out := []ToolName{}
	for _, name := range s.Tools() {
		if visible[name] {
			out = append(out, name)
		}
	}
	return out, nil
}
