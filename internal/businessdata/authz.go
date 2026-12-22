package businessdata

import (
	"sort"
	"unicode/utf8"
)

// TableActions are the table-level authorization actions.
type TableActions struct {
	Discover  bool
	Schema    bool
	Query     bool
	CountRows bool
}

// FieldGrant is the per-field authorization matrix (the
// business_data_field_grants row).
type FieldGrant struct {
	Discover    bool
	Schema      bool
	Project     bool
	Filter      bool
	Order       bool
	Group       bool
	Join        bool
	AggregateOp map[string]bool
}

// TableGrant binds table actions, per-field grants and an optional trusted
// row policy reference for one table.
//
// RowPolicySupported is retained only so persisted catalog/grant snapshots
// can be decoded; this package never uses the boolean to relax row-policy
// enforcement. Any non-empty RowPolicyID fails closed until a trusted policy
// AST is bound into compiled SQL by a later layer.
type TableGrant struct {
	Actions            TableActions
	Fields             map[string]FieldGrant
	RowPolicyID        string
	RowPolicySupported bool
}

// VerifiedGrant is the server-trusted authorization snapshot for one request.
// It is built only by the server after re-validating the Personal identity,
// source enablement, grant time window/revocation and catalog versions. A
// client can never supply or influence these values.
type VerifiedGrant struct {
	UserID         string
	SourceID       string
	SourceEnabled  bool
	CatalogVersion int64
	GrantVersion   int64
	SourceVersion  int64
	Tables         map[string]TableGrant
}

// CastValue returns the bind/JSON-safe representation of a typed SQL value:
// bigint/unsigned/decimal stay canonical strings, int stays int64, float is
// marked approximate by the encoder using the column encoding.
func (v TypedValue) CastValue() any {
	switch v.Kind {
	case valueInteger:
		return v.Integer
	case valueFloat:
		return v.Float
	case valueBool:
		return v.Bool
	default:
		return v.Str
	}
}

// MetricApproved reports whether a business metric operation (sum, avg,
// count_distinct) has been semantically verified. In P0 none are approved:
// the contract requires real business definitions before enabling them, so
// this always returns false and such operations fail with METRIC_UNVERIFIED.
func MetricApproved(op string) bool {
	switch op {
	case AggSum, AggAvg, AggCountDistinct:
		return false
	default:
		return true
	}
}

// validAuthoritySnapshot enforces the unified fail-closed authorization
// snapshot invariants: a source-bound catalog with a positive version, and a
// grant attributed to a real user, the same source, and positive catalog,
// source and grant versions. Missing or zero values are never treated as
// wildcards or as "unknown but allowed".
func validAuthoritySnapshot(catalog Catalog, grant VerifiedGrant) bool {
	if !grant.SourceEnabled {
		return false
	}
	if grant.UserID == "" || !utf8.ValidString(grant.UserID) || len(grant.UserID) > 128 {
		return false
	}
	if grant.SourceID == "" || !utf8.ValidString(grant.SourceID) || len(grant.SourceID) > 128 {
		return false
	}
	if catalog.SourceID == "" || !utf8.ValidString(catalog.SourceID) ||
		len(catalog.SourceID) > 128 || catalog.SourceID != grant.SourceID {
		return false
	}
	if catalog.Version < 1 || grant.CatalogVersion != catalog.Version {
		return false
	}
	if grant.GrantVersion < 1 || grant.SourceVersion < 1 {
		return false
	}
	if len(grant.Tables) == 0 {
		return false
	}
	return true
}

// validGrantIdentity checks the grant-attributable fields without a catalog.
// Catalog/source binding is checked in validAuthoritySnapshot wherever a
// catalog is available.
func validGrantIdentity(grant VerifiedGrant) bool {
	if !grant.SourceEnabled {
		return false
	}
	if grant.UserID == "" || !utf8.ValidString(grant.UserID) || len(grant.UserID) > 128 {
		return false
	}
	if grant.SourceID == "" || !utf8.ValidString(grant.SourceID) || len(grant.SourceID) > 128 {
		return false
	}
	if grant.CatalogVersion < 1 || grant.GrantVersion < 1 || grant.SourceVersion < 1 {
		return false
	}
	return len(grant.Tables) > 0
}

// AuthorizeQuery validates every field and table reference of a decoded
// query against the verified grant and catalog. References are derived from
// the query AST (not read from Query.References), so a caller cannot skip a
// permission check by constructing a Query by hand. Compile performs the same
// derivation and check again.
func AuthorizeQuery(q *Query, catalog Catalog, grant VerifiedGrant) error {
	return AuthorizeQueryWithLimits(q, catalog, grant, DefaultQueryLimits())
}

// AuthorizeQueryWithLimits is AuthorizeQuery with explicit structural limits.
func AuthorizeQueryWithLimits(q *Query, catalog Catalog, grant VerifiedGrant, limits QueryLimits) error {
	if q == nil {
		return codeError(CodeInvalidArguments)
	}
	limits = normalizeQueryLimits(limits)
	if !validAuthoritySnapshot(catalog, grant) ||
		q.SchemaVersion != catalog.Version {
		return codeError(CodePermissionDenied)
	}
	refs, _, _, err := collectReferences(q, catalog, limits)
	if err != nil {
		return err
	}
	for _, ref := range refs {
		if err := authorizeDerivedReference(q, grant, ref); err != nil {
			return err
		}
	}
	return nil
}

// AuthorizeFieldUse checks a single (table, field, use) pair directly, for
// callers building catalog listing responses. It validates the grant's
// identity/source/version fields (without a catalog object) and fails closed
// on any configured row policy.
func AuthorizeFieldUse(grant VerifiedGrant, tableID, fieldID string, use Use) bool {
	if !validGrantIdentity(grant) {
		return false
	}
	return isValidGrantFieldUse(grant, tableID, fieldID, use)
}

func isValidGrantFieldUse(grant VerifiedGrant, tableID, fieldID string, use Use) bool {
	if !grant.SourceEnabled {
		return false
	}
	tg, ok := grant.Tables[tableID]
	if !ok {
		return false
	}
	if !rowPolicyUsable(tg) {
		return false
	}
	fg, ok := tg.Fields[fieldID]
	if !ok {
		return false
	}
	switch use {
	case UseDiscover:
		return tg.Actions.Discover && fg.Discover
	case UseSchema:
		return tg.Actions.Schema && fg.Schema
	case UseProject:
		return tg.Actions.Query && fg.Project
	case UseFilter:
		return tg.Actions.Query && fg.Filter
	case UseOrder:
		return tg.Actions.Query && fg.Order
	case UseGroup:
		return tg.Actions.Query && fg.Group
	case UseJoin:
		return tg.Actions.Query && fg.Join
	default:
		return false
	}
}

// rowPolicyUsable is intentionally fail-closed: any non-empty RowPolicyID
// rejects use of the table, regardless of RowPolicySupported. A configured
// policy without a trusted AST/predicate bound into the compiled SQL would
// otherwise silently return unfiltered rows.
func rowPolicyUsable(tg TableGrant) bool {
	return tg.RowPolicyID == ""
}

// VisibleTable is the strict catalog-listing DTO returned to callers for
// list_data_tables. It carries only logical table metadata and the field
// entries the grant may discover; physical names, indexes, row estimates and
// stable-key internals never leave the catalog here.
type VisibleTable struct {
	TableID     string   `json:"table_id"`
	DisplayName string   `json:"display_name"`
	Actions     []string `json:"actions"`
	// Fields holds only fields discoverable by the grant; no other catalog
	// fields or physical metadata are ever placed here.
	Fields []VisibleField `json:"fields,omitempty"`
}

// VisibleField is the strict schema DTO for a visible field. PhysicalName is
// retained as an empty, non-serialized compatibility field so tests and
// callers can assert it stays blank; it is never populated.
type VisibleField struct {
	FieldID      string    `json:"field_id"`
	Type         FieldType `json:"type"`
	Encoding     Encoding  `json:"encoding"`
	Nullable     bool      `json:"nullable"`
	AllowedOps   []string  `json:"allowed_ops,omitempty"`
	PhysicalName string    `json:"-"`
}

// VisibleRelation is the strict relation DTO for get_data_table_schema.
type VisibleRelation struct {
	RelationID    string `json:"relation_id"`
	TargetTableID string `json:"target_table_id"`
}

// VisibleTables returns strict visible table DTOs the grant may discover,
// sorted by table_id, without physical identifiers, indexes or unauthorized
// fields/entries. Only tables explicitly granted discover and at least one
// discoverable field are included.
func VisibleTables(catalog Catalog, grant VerifiedGrant) []VisibleTable {
	if !validAuthoritySnapshot(catalog, grant) {
		return nil
	}
	out := make([]VisibleTable, 0, len(catalog.Tables))
	for _, t := range catalog.Tables {
		if !t.Usable() {
			continue
		}
		tg, ok := grant.Tables[t.TableID]
		if !ok || !tg.Actions.Discover || !rowPolicyUsable(tg) {
			continue
		}
		fields := make([]VisibleField, 0)
		for _, f := range t.Fields {
			if !f.Enabled || !isValidGrantFieldUse(grant, t.TableID, f.FieldID, UseDiscover) {
				continue
			}
			fields = append(fields, VisibleField{
				FieldID:  f.FieldID,
				Type:     f.Type,
				Encoding: EncodingFor(f.Type),
				Nullable: f.Nullable,
			})
		}
		if len(fields) == 0 {
			continue
		}
		sort.Slice(fields, func(i, j int) bool { return fields[i].FieldID < fields[j].FieldID })
		out = append(out, VisibleTable{
			TableID:     t.TableID,
			DisplayName: t.TableID,
			Actions:     visibleTableActions(tg.Actions),
			Fields:      fields,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TableID < out[j].TableID })
	return out
}

func visibleTableActions(a TableActions) []string {
	actions := make([]string, 0, 4)
	if a.Discover {
		actions = append(actions, "discover")
	}
	if a.Schema {
		actions = append(actions, "schema")
	}
	if a.Query {
		actions = append(actions, "query")
	}
	if a.CountRows {
		actions = append(actions, "count_rows")
	}
	return actions
}

// VisibleFields returns strict schema-visible field DTOs of a table, sorted
// by field_id. Ungranted or disabled fields are omitted; physical names and
// hidden counts are never exposed.
func VisibleFields(catalog Catalog, grant VerifiedGrant, tableID string) []VisibleField {
	if !validAuthoritySnapshot(catalog, grant) {
		return nil
	}
	t, ok := catalog.Table(tableID)
	if !ok || !t.Usable() {
		return nil
	}
	tg, ok := grant.Tables[tableID]
	if !ok || !tg.Actions.Schema || !rowPolicyUsable(tg) {
		return nil
	}
	out := make([]VisibleField, 0, len(t.Fields))
	for _, f := range t.Fields {
		if !f.Enabled {
			continue
		}
		if !isValidGrantFieldUse(grant, tableID, f.FieldID, UseSchema) {
			continue
		}
		out = append(out, VisibleField{
			FieldID:    f.FieldID,
			Type:       f.Type,
			Encoding:   EncodingFor(f.Type),
			Nullable:   f.Nullable,
			AllowedOps: allowedOpsFor(f),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FieldID < out[j].FieldID })
	return out
}

func allowedOpsFor(f Field) []string {
	ops := make([]string, 0, 4)
	if !f.Type.IsTextType() {
		ops = append(ops, "eq", "ne", "lt", "lte", "gt", "gte", "in", "is_null", "is_not_null")
		if f.Type == TypeVarchar {
			ops = append(ops, "prefix")
		}
	} else {
		ops = append(ops, "is_null", "is_not_null")
	}
	ops = append(ops, "project")
	return ops
}

// VisibleRelations returns strict visible relation DTOs from tableID whose
// join key fields are granted for join use on both sides. Hidden edges are
// never exposed and no key/physical metadata leaks.
func VisibleRelations(catalog Catalog, grant VerifiedGrant, tableID string) []VisibleRelation {
	if !validAuthoritySnapshot(catalog, grant) {
		return nil
	}
	from, ok := catalog.Table(tableID)
	if !ok || !from.Usable() {
		return nil
	}
	out := make([]VisibleRelation, 0)
	for _, rel := range catalog.Relations {
		if !rel.Verified || !rel.Enabled || rel.FromTableID != tableID || len(rel.Keys) == 0 {
			continue
		}
		target, ok := catalog.Table(rel.TargetTableID)
		if !ok || !target.Usable() {
			continue
		}
		ok = true
		for _, k := range rel.Keys {
			if !isValidGrantFieldUse(grant, rel.FromTableID, k.FromFieldID, UseJoin) {
				ok = false
				break
			}
			if !isValidGrantFieldUse(grant, rel.TargetTableID, k.ToFieldID, UseJoin) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, VisibleRelation{
				RelationID:    rel.RelationID,
				TargetTableID: rel.TargetTableID,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelationID < out[j].RelationID })
	return out
}
