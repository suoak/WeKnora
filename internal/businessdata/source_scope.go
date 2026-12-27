package businessdata

import (
	"context"
	"database/sql"
	"encoding/hex"
	"strings"
)

// SourceScopeBinding pins server-owned source identity and generations, not
// just a syntactically valid logical source name. It contains no secret value.
type SourceScopeBinding struct {
	SourceID          string `json:"source_id"`
	Host              string `json:"host"`
	Database          string `json:"database"`
	TLSMode           string `json:"tls_mode"`
	CredentialKeyID   string `json:"credential_key_id"`
	ServerUUID        string `json:"server_uuid"`
	Port              int    `json:"port"`
	ConfigVersion     int64  `json:"config_version"`
	CatalogVersion    int64  `json:"catalog_version"`
	CredentialVersion int64  `json:"credential_version"`
}

// SourceTableMapping is an explicitly approved logical-to-physical mapping.
// No production table names belong in the general catalog/compiler.
type SourceTableMapping struct {
	TableID      string            `json:"table_id"`
	PhysicalName string            `json:"physical_name"`
	Fields       map[string]string `json:"fields"`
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
		binding.ServerUUID == "" || len(binding.ServerUUID) > 128 || containsControl(binding.ServerUUID) ||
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
		row.CredentialKeyID != b.CredentialKeyID || row.CredentialVersion != b.CredentialVersion ||
		row.ServerUUID != b.ServerUUID {
		return codeError(CodeSourceUnavailable)
	}
	return nil
}

func (s *TrustedSourceScope) validateCatalog(c Catalog, sourceVersion int64) error {
	if err := s.validateVersions(c.SourceID, c.Version, sourceVersion); err != nil {
		return err
	}
	if len(c.Tables) != len(s.tables) {
		return codeError(CodeSourceUnavailable)
	}
	seenTables := make(map[string]bool, len(c.Tables))
	for _, table := range c.Tables {
		approved, ok := s.tables[table.TableID]
		if !ok || seenTables[table.TableID] || table.EffectivePhysical() != approved.PhysicalName ||
			len(table.Fields) != len(approved.Fields) {
			return codeError(CodeSourceUnavailable)
		}
		seenTables[table.TableID] = true
		seenFields := make(map[string]bool, len(table.Fields))
		for _, field := range table.Fields {
			if seenFields[field.FieldID] || approved.Fields[field.FieldID] != field.EffectivePhysical() {
				return codeError(CodeSourceUnavailable)
			}
			seenFields[field.FieldID] = true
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

// Recheck the complete live mapping under shared locks at admission and output.
// Generic engine fixtures have no deployment boundary; runtime pools always do.
func validateTrustedSourceTx(
	ctx context.Context,
	tx *sql.Tx,
	sourceID string,
	catalogVersion, sourceVersion int64,
	tableID string,
	refs []Reference,
) error {
	boundary := boundaryFromContext(ctx)
	if boundary == nil {
		return nil
	}
	if err := boundary.scope.validateVersions(sourceID, catalogVersion, sourceVersion); err != nil {
		return err
	}
	approved, ok := boundary.scope.tables[tableID]
	if !ok {
		return codeError(CodeSourceUnavailable)
	}
	for _, ref := range refs {
		if ref.RelationID != "" || (ref.TableID != "" && ref.TableID != tableID) {
			return codeError(CodeSourceUnavailable)
		}
		if ref.FieldID != "" {
			if _, ok := approved.Fields[ref.FieldID]; !ok {
				return codeError(CodeSourceUnavailable)
			}
		}
	}
	_, err := readSourceRowTx(ctx, tx, sourceID, true)
	if err != nil {
		return err
	}
	_, err = loadCatalogTx(ctx, tx, sourceID, catalogVersion, sourceVersion, true)
	return err
}
