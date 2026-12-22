package businessdata

import "sort"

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
	if !grant.SourceEnabled || catalog.Version < 1 ||
		grant.CatalogVersion != catalog.Version || q.SchemaVersion != catalog.Version ||
		!sameSource(catalog, grant) {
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
// callers building catalog listing responses.
func AuthorizeFieldUse(grant VerifiedGrant, tableID, fieldID string, use Use) bool {
	return isValidGrantFieldUse(grant, tableID, fieldID, use)
}

// sameSource enforces source/tenant resource domain isolation: when both
// snapshots name a source they must be identical; a grant with an empty
// source ID is never usable against a source-bound catalog.
func sameSource(catalog Catalog, grant VerifiedGrant) bool {
	if catalog.SourceID == "" {
		return true
	}
	return grant.SourceID == catalog.SourceID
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

func rowPolicyUsable(tg TableGrant) bool {
	if tg.RowPolicyID == "" {
		return true
	}
	// A configured row policy is only usable when the trusted server-side
	// implementation is present; unsupported policies fail closed.
	return tg.RowPolicySupported
}

// VisibleTables returns the catalog tables the grant may discover, sorted by
// table_id, without physical identifiers. Only tables explicitly granted
// discover and at least one discoverable field are included.
func VisibleTables(catalog Catalog, grant VerifiedGrant) []Table {
	if !grant.SourceEnabled || grant.CatalogVersion != catalog.Version || !sameSource(catalog, grant) {
		return nil
	}
	out := make([]Table, 0, len(catalog.Tables))
	for _, t := range catalog.Tables {
		if !t.Usable() {
			continue
		}
		tg, ok := grant.Tables[t.TableID]
		if !ok || !tg.Actions.Discover || !rowPolicyUsable(tg) {
			continue
		}
		for _, f := range t.Fields {
			if f.Enabled && isValidGrantFieldUse(grant, t.TableID, f.FieldID, UseDiscover) {
				out = append(out, t)
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TableID < out[j].TableID })
	return out
}

// VisibleFields returns the schema-visible fields of a table, sorted by
// field_id. Ungranted or disabled fields are omitted; hidden counts are never
// exposed.
func VisibleFields(catalog Catalog, grant VerifiedGrant, tableID string) []Field {
	if !grant.SourceEnabled || grant.CatalogVersion != catalog.Version || !sameSource(catalog, grant) {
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
	out := make([]Field, 0, len(t.Fields))
	for _, f := range t.Fields {
		if !f.Enabled {
			continue
		}
		if isValidGrantFieldUse(grant, tableID, f.FieldID, UseSchema) {
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FieldID < out[j].FieldID })
	return out
}

// VisibleRelations returns approved, enabled relations from tableID whose
// join key fields are granted for join use on both sides. Hidden edges are
// never exposed.
func VisibleRelations(catalog Catalog, grant VerifiedGrant, tableID string) []Relation {
	if !grant.SourceEnabled || grant.CatalogVersion != catalog.Version || !sameSource(catalog, grant) {
		return nil
	}
	from, ok := catalog.Table(tableID)
	if !ok || !from.Usable() {
		return nil
	}
	out := make([]Relation, 0)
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
			out = append(out, rel)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RelationID < out[j].RelationID })
	return out
}
