package businessdata

import (
	"context"
	"encoding/hex"
	"strings"
)

// SourceScopeBinding pins server-owned source identity and generations, not
// just a syntactically valid logical source name. It contains no secret value.
type SourceScopeBinding struct {
	SourceID, Host, Database, TLSMode, CredentialKeyID string
	Port                                               int
	ConfigVersion, CatalogVersion, CredentialVersion   int64
}

// SourceTableMapping is an explicitly approved logical-to-physical mapping.
// No production table names belong in the general catalog/compiler.
type SourceTableMapping struct {
	TableID, PhysicalName string
	Fields                map[string]string
}

// TrustedSourceScope is immutable after construction. Only trusted deployment
// code may construct it from reviewed evidence; it is not an HTTP/JSON input.
type TrustedSourceScope struct {
	binding        SourceScopeBinding
	tables         map[string]SourceTableMapping
	evidenceSHA256 string
}

// NewTrustedSourceScope copies a reviewed source binding and physical mapping.
// The evidence digest is provenance, not proof of authorization by itself.
// An importer/deployment approval must bind that evidence to the source row.
func NewTrustedSourceScope(binding SourceScopeBinding, evidenceSHA256 string,
	tables []SourceTableMapping,
) (*TrustedSourceScope, error) {
	digest, err := hex.DecodeString(evidenceSHA256)
	if err != nil || len(digest) != 32 || evidenceSHA256 == strings.Repeat("0", 64) ||
		binding.SourceID == "" || len(binding.SourceID) > 128 || containsControl(binding.SourceID) ||
		binding.Host == "" || len(binding.Host) > 255 || containsControl(binding.Host) ||
		binding.Database == "" || len(binding.Database) > 128 || containsControl(binding.Database) ||
		binding.Port < 1 || binding.Port > 65535 || binding.ConfigVersion < 1 || binding.CatalogVersion < 1 ||
		binding.CredentialVersion < 1 || binding.CredentialKeyID == "" ||
		len(binding.CredentialKeyID) > 128 || containsControl(binding.CredentialKeyID) ||
		binding.TLSMode == "" || containsControl(binding.TLSMode) || len(tables) == 0 || len(tables) > 64 {
		return nil, codeError(CodeSourceUnavailable)
	}
	scope := &TrustedSourceScope{
		binding: binding, evidenceSHA256: evidenceSHA256,
		tables: make(map[string]SourceTableMapping, len(tables)),
	}
	physicalTables := map[string]bool{}
	for _, table := range tables {
		if !IsValidIdentifier(table.TableID) || !isSafePhysicalIdentifier(table.PhysicalName) ||
			table.PhysicalName == "" || len(table.Fields) == 0 || len(table.Fields) > 1024 ||
			physicalTables[table.PhysicalName] {
			return nil, codeError(CodeSourceUnavailable)
		}
		if _, duplicate := scope.tables[table.TableID]; duplicate {
			return nil, codeError(CodeSourceUnavailable)
		}
		physicalTables[table.PhysicalName] = true
		copyTable := SourceTableMapping{
			TableID: table.TableID, PhysicalName: table.PhysicalName, Fields: map[string]string{},
		}
		physicalFields := map[string]bool{}
		for logical, physical := range table.Fields {
			if !IsValidIdentifier(logical) || physical == "" ||
				!isSafePhysicalIdentifier(physical) || physicalFields[physical] {
				return nil, codeError(CodeSourceUnavailable)
			}
			physicalFields[physical] = true
			copyTable.Fields[logical] = physical
		}
		scope.tables[table.TableID] = copyTable
	}
	return scope, nil
}

func (s *TrustedSourceScope) validateVersions(sourceID string, catalogVersion, sourceVersion int64) error {
	if s == nil || s.evidenceSHA256 == "" || s.binding.SourceID != sourceID ||
		s.binding.ConfigVersion != sourceVersion ||
		s.binding.CatalogVersion != catalogVersion {
		return codeError(CodeSourceUnavailable)
	}
	return nil
}

func (s *TrustedSourceScope) validateSource(row pgSourceRow) error {
	if err := s.validateVersions(row.SourceID, row.CatalogVersion, row.ConfigVersion); err != nil {
		return err
	}
	b := s.binding
	if row.Host != b.Host || row.Port != b.Port || row.Database != b.Database || row.TLSMode != b.TLSMode ||
		row.CredentialKeyID != b.CredentialKeyID || row.CredentialVersion != b.CredentialVersion {
		return codeError(CodeSourceUnavailable)
	}
	return nil
}

func (s *TrustedSourceScope) validateCatalog(c Catalog, sourceVersion int64) error {
	if err := s.validateVersions(c.SourceID, c.Version, sourceVersion); err != nil {
		return err
	}
	for _, table := range c.Tables {
		approved, ok := s.tables[table.TableID]
		if !ok || table.EffectivePhysical() != approved.PhysicalName {
			return codeError(CodeSourceUnavailable)
		}
		for _, field := range table.Fields {
			if approved.Fields[field.FieldID] != field.EffectivePhysical() {
				return codeError(CodeSourceUnavailable)
			}
		}
	}
	return nil
}

type (
	sourceBoundary    struct{ scope *TrustedSourceScope }
	sourceBoundaryKey struct{}
)

func boundaryFromContext(ctx context.Context) *sourceBoundary {
	boundary, _ := ctx.Value(sourceBoundaryKey{}).(*sourceBoundary)
	return boundary
}

// Management history and deny/revoke may read a source row without authorizing
// that source for data access. This private exception never wraps catalog load.
func managementSourceContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, sourceBoundaryKey{}, (*sourceBoundary)(nil))
}
