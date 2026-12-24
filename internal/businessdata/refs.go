package businessdata

import "fmt"

// collectReferences derives the complete set of authorization references
// directly from a query AST and the trusted catalog. It never trusts a
// caller-supplied References slice: both authorization and compilation use
// this derivation so a hand-built Query cannot skip a permission check.
//
// Structural problems (unknown relation, unselected relation qualifier,
// invalid identifiers) return fixed codes; catalog objects that are missing
// or disabled return the neutral PERMISSION_DENIED.
func collectReferences(
	q *Query,
	catalog Catalog,
	limits QueryLimits,
) ([]Reference, map[string]Relation, Table, error) {
	if q == nil {
		return nil, nil, Table{}, codeError(CodeInvalidArguments)
	}
	limits = normalizeQueryLimits(limits)
	if err := validateQueryStructure(q, limits); err != nil {
		return nil, nil, Table{}, err
	}
	table, ok := catalog.Table(q.TableID)
	if !ok || !table.Usable() || !isSafePhysicalIdentifier(table.EffectivePhysical()) {
		return nil, nil, Table{}, codeError(CodePermissionDenied)
	}
	relations := make(map[string]Relation, len(q.Joins))
	var refs []Reference

	// Joins: any relation that is not explicitly verified and enabled is
	// rejected as RELATION_UNVERIFIED. The from table must be the base table
	// and each target table may be joined at most once.
	seenTarget := make(map[string]struct{}, len(q.Joins))
	for _, js := range q.Joins {
		rel, found := catalog.Relation(js.RelationID)
		if !found || !rel.Verified || !rel.Enabled || rel.FromTableID != q.TableID || len(rel.Keys) == 0 {
			return nil, nil, Table{}, codeError(CodeRelationUnverified)
		}
		if _, dup := seenTarget[rel.TargetTableID]; dup {
			return nil, nil, Table{}, codeError(CodeInvalidArguments)
		}
		seenTarget[rel.TargetTableID] = struct{}{}
		target, ok := catalog.Table(rel.TargetTableID)
		if !ok || !target.Usable() || !isSafePhysicalIdentifier(target.EffectivePhysical()) {
			return nil, nil, Table{}, codeError(CodePermissionDenied)
		}
		for _, k := range rel.Keys {
			fromField, ok := table.Field(k.FromFieldID)
			if !ok || !fromField.Enabled || !isSafePhysicalIdentifier(fromField.EffectivePhysical()) {
				return nil, nil, Table{}, codeError(CodePermissionDenied)
			}
			toField, ok := target.Field(k.ToFieldID)
			if !ok || !toField.Enabled || !isSafePhysicalIdentifier(toField.EffectivePhysical()) {
				return nil, nil, Table{}, codeError(CodePermissionDenied)
			}
			refs = append(refs,
				Reference{Use: UseJoin, TableID: table.TableID, FieldID: k.FromFieldID, Position: "join_on"},
				Reference{
					Use: UseJoin, RelationID: rel.RelationID, TableID: target.TableID,
					FieldID: k.ToFieldID, Position: "join_on",
				},
			)
		}
		relations[js.RelationID] = rel
	}

	// Table-level query actions: base table always, plus each joined target.
	refs = append(refs, Reference{Use: UseQuery, TableID: table.TableID, Position: "table"})
	for _, js := range q.Joins {
		rel := relations[js.RelationID]
		refs = append(refs, Reference{
			Use: UseQuery, RelationID: rel.RelationID,
			TableID: rel.TargetTableID, Position: "join_table",
		})
	}

	resolve := func(ref FieldRef, use Use, position string, aggOp string) (Field, error) {
		var field Field
		var base Reference
		if ref.RelationID == "" {
			f, ok := table.Field(ref.FieldID)
			if !ok || !f.Enabled || !isSafePhysicalIdentifier(f.EffectivePhysical()) {
				return Field{}, codeError(CodePermissionDenied)
			}
			field = f
			base = Reference{TableID: table.TableID, FieldID: ref.FieldID}
		} else {
			rel, selected := relations[ref.RelationID]
			if !selected {
				return Field{}, codeError(CodeInvalidArguments)
			}
			target, ok := catalog.Table(rel.TargetTableID)
			if !ok || !target.Usable() {
				return Field{}, codeError(CodePermissionDenied)
			}
			f, ok := target.Field(ref.FieldID)
			if !ok || !f.Enabled || !isSafePhysicalIdentifier(f.EffectivePhysical()) {
				return Field{}, codeError(CodePermissionDenied)
			}
			field = f
			base = Reference{RelationID: rel.RelationID, TableID: target.TableID, FieldID: ref.FieldID}
		}
		base.Use = use
		base.Position = position
		base.Aggregate = aggOp
		refs = append(refs, base)
		return field, nil
	}

	// select: project
	for _, sel := range q.Select {
		if _, err := resolve(sel, UseProject, "select", ""); err != nil {
			return nil, nil, Table{}, err
		}
	}

	// where: every leaf requires filter; text types are limited to
	// is_null/is_not_null (checked during decode and again here).
	if q.Where != nil {
		if err := collectPredicateReferences(q.Where, 1, limits, &refs, resolve); err != nil {
			return nil, nil, Table{}, err
		}
	}

	// group_by: group. Grouped value output still requires project through
	// the select reference above.
	for _, g := range q.GroupBy {
		f, err := resolve(g, UseGroup, "group_by", "")
		if err != nil {
			return nil, nil, Table{}, err
		}
		if f.Type.IsTextType() {
			return nil, nil, Table{}, codeError(CodeQueryBudgetExceeded)
		}
	}

	// aggregates
	for _, agg := range q.Aggregates {
		switch agg.Op {
		case AggCountRows:
			refs = append(refs, Reference{
				Use: UseAggregate, TableID: table.TableID,
				Aggregate: AggCountRows, Position: "aggregate:" + agg.ID,
			})
		case AggCount, AggCountDistinct, AggSum, AggAvg, AggMin, AggMax:
			f, err := resolve(agg.Field, UseAggregate, "aggregate:"+agg.ID, agg.Op)
			if err != nil {
				return nil, nil, Table{}, err
			}
			if f.Type.IsTextType() {
				return nil, nil, Table{}, codeError(CodeQueryBudgetExceeded)
			}
			if (agg.Op == AggSum || agg.Op == AggAvg) && !f.Type.IsNumeric() {
				return nil, nil, Table{}, codeError(CodeInvalidArguments)
			}
			if agg.Op == AggMin || agg.Op == AggMax {
				// min/max may disclose raw values: project is required too.
				if _, err := resolve(agg.Field, UseProject, "aggregate_project:"+agg.ID, ""); err != nil {
					return nil, nil, Table{}, err
				}
			}
		default:
			return nil, nil, Table{}, codeError(CodeInvalidArguments)
		}
	}

	// having: aggregate reference (and project for min/max).
	if q.Having != nil {
		agg, ok := findAggregate(q.Aggregates, q.Having.AggregateID)
		if !ok {
			return nil, nil, Table{}, codeError(CodeInvalidArguments)
		}
		if agg.Op == AggCountRows {
			refs = append(refs, Reference{
				Use: UseAggregate, TableID: table.TableID,
				Aggregate: AggCountRows, Position: "having",
			})
			if err := validateCountTypedValue(q.Having.Value); err != nil {
				return nil, nil, Table{}, codeError(CodeInvalidArguments)
			}
		} else {
			f, err := resolve(agg.Field, UseAggregate, "having", agg.Op)
			if err != nil {
				return nil, nil, Table{}, err
			}
			if agg.Op == AggMin || agg.Op == AggMax {
				if _, err := resolve(agg.Field, UseProject, "having_project", ""); err != nil {
					return nil, nil, Table{}, err
				}
			}
			if agg.Op == AggCount || agg.Op == AggCountDistinct {
				if err := validateCountTypedValue(q.Having.Value); err != nil {
					return nil, nil, Table{}, codeError(CodeInvalidArguments)
				}
			} else if err := validateTypedValue(q.Having.Value, f, limits); err != nil {
				return nil, nil, Table{}, codeError(CodeInvalidArguments)
			}
		}
	}

	// order_by: fields require order; aggregate ids require aggregate refs.
	for _, ord := range q.OrderBy {
		if ord.AggregateID != "" {
			agg, ok := findAggregate(q.Aggregates, ord.AggregateID)
			if !ok {
				return nil, nil, Table{}, codeError(CodeInvalidArguments)
			}
			if agg.Op == AggCountRows {
				refs = append(refs, Reference{
					Use: UseAggregate, TableID: table.TableID,
					Aggregate: AggCountRows, Position: "order_by_aggregate",
				})
			} else if _, err := resolve(agg.Field, UseAggregate, "order_by_aggregate", agg.Op); err != nil {
				return nil, nil, Table{}, err
			}
			continue
		}
		f, err := resolve(ord.Field, UseOrder, "order_by", "")
		if err != nil {
			return nil, nil, Table{}, err
		}
		if f.Type.IsTextType() {
			return nil, nil, Table{}, codeError(CodeQueryBudgetExceeded)
		}
	}

	// Row queries append the stable sort key columns to ORDER BY. Every key
	// column requires order permission, including internally appended ones.
	// Grouped queries have no implicit stable-key order.
	if len(q.Aggregates) == 0 && len(q.GroupBy) == 0 {
		key, ok := table.ResolvedStableSortKey()
		if !ok {
			return nil, nil, Table{}, codeError(CodePermissionDenied)
		}
		for _, f := range key {
			refs = append(refs, Reference{
				Use: UseOrder, TableID: table.TableID,
				FieldID: f.FieldID, Position: "auto_order",
			})
		}
	}
	return refs, relations, table, nil
}

// validateCountTypedValue checks HAVING values compared against a count
// aggregate: a non-negative safe integer carried as TypeBigInt/integer.
func validateCountTypedValue(v TypedValue) error {
	if v.Type != TypeBigInt || v.Kind != valueInteger || v.Integer < 0 || v.Integer > maxInt53 {
		return fmt.Errorf("invalid count having value")
	}
	return nil
}

func findAggregate(aggs []Aggregate, id string) (Aggregate, bool) {
	for _, a := range aggs {
		if a.ID == id {
			return a, true
		}
	}
	return Aggregate{}, false
}

func collectPredicateReferences(
	p *Predicate,
	depth int,
	limits QueryLimits,
	refs *[]Reference,
	resolve func(FieldRef, Use, string, string) (Field, error),
) error {
	if p == nil {
		return codeError(CodeInvalidArguments)
	}
	if depth > limits.MaxDepth {
		return codeError(CodeInvalidArguments)
	}
	switch p.Kind {
	case PredicateAnd, PredicateOr:
		if len(p.Children) < 1 || len(p.Children) > 16 {
			return codeError(CodeInvalidArguments)
		}
		for i := range p.Children {
			if err := collectPredicateReferences(&p.Children[i], depth+1, limits, refs, resolve); err != nil {
				return err
			}
		}
		return nil
	case PredicateComparison, PredicateIn, PredicatePrefix, PredicateNullCheck:
		f, err := resolve(p.Field, UseFilter, "where", "")
		if err != nil {
			return err
		}
		if f.Type.IsTextType() && p.Kind != PredicateNullCheck {
			return codeError(CodeQueryBudgetExceeded)
		}
		if p.Kind == PredicatePrefix && f.Type != TypeVarchar {
			return codeError(CodeInvalidArguments)
		}
		switch p.Kind {
		case PredicateComparison:
			if !isComparisonOp(p.Op) {
				return codeError(CodeInvalidArguments)
			}
			if err := validateTypedValue(p.Value, f, limits); err != nil {
				return codeError(CodeInvalidArguments)
			}
		case PredicateNullCheck:
			if p.Op != OpIsNull && p.Op != OpIsNotNull {
				return codeError(CodeInvalidArguments)
			}
		case PredicateIn:
			if p.Op != OpIn {
				return codeError(CodeInvalidArguments)
			}
			if err := validateInValues(p.InValues, f, limits); err != nil {
				return codeError(CodeInvalidArguments)
			}
		case PredicatePrefix:
			if p.Op != OpPrefix {
				return codeError(CodeInvalidArguments)
			}
			if f.Type != TypeVarchar {
				return codeError(CodeInvalidArguments)
			}
			if err := validateTypedValue(p.Value, f, limits); err != nil || p.Value.Str == "" {
				return codeError(CodeInvalidArguments)
			}
		}
		return nil
	default:
		return codeError(CodeInvalidArguments)
	}
}

// validateQueryStructure re-checks the structural limits and uniqueness
// rules on a Query regardless of how it was built.
func validateQueryStructure(q *Query, limits QueryLimits) error {
	if q.SchemaVersion < 1 || !IsValidIdentifier(q.TableID) {
		return codeError(CodeInvalidArguments)
	}
	if len(q.Select) > limits.MaxSelect || len(q.Joins) > limits.MaxJoins ||
		len(q.GroupBy) > limits.MaxGroupBy || len(q.Aggregates) > limits.MaxAggregates ||
		len(q.OrderBy) > limits.MaxOrderBy {
		return codeError(CodeInvalidArguments)
	}
	if q.Limit < 1 || q.Limit > limits.MaxLimit || q.Offset < 0 || q.Offset > limits.MaxOffset {
		return codeError(CodeInvalidArguments)
	}
	if len(q.Select) == 0 && len(q.Aggregates) == 0 {
		return codeError(CodeInvalidArguments)
	}
	seenSelect := make(map[string]struct{}, len(q.Select))
	for _, sel := range q.Select {
		if !validFieldRef(sel) {
			return codeError(CodeInvalidArguments)
		}
		if _, dup := seenSelect[sel.Canonical()]; dup {
			return codeError(CodeInvalidArguments)
		}
		seenSelect[sel.Canonical()] = struct{}{}
	}
	seenRel := make(map[string]struct{}, len(q.Joins))
	for _, js := range q.Joins {
		if !IsValidIdentifier(js.RelationID) || (js.Kind != "inner" && js.Kind != "left") {
			return codeError(CodeInvalidArguments)
		}
		if _, dup := seenRel[js.RelationID]; dup {
			return codeError(CodeInvalidArguments)
		}
		seenRel[js.RelationID] = struct{}{}
	}
	groupSet := make(map[string]struct{}, len(q.GroupBy))
	for _, g := range q.GroupBy {
		if !validFieldRef(g) {
			return codeError(CodeInvalidArguments)
		}
		if _, dup := groupSet[g.Canonical()]; dup {
			return codeError(CodeInvalidArguments)
		}
		groupSet[g.Canonical()] = struct{}{}
	}
	aggIDs := make(map[string]struct{}, len(q.Aggregates))
	for _, agg := range q.Aggregates {
		if !validAggregateID(agg.ID) {
			return codeError(CodeInvalidArguments)
		}
		if _, dup := aggIDs[agg.ID]; dup {
			return codeError(CodeInvalidArguments)
		}
		aggIDs[agg.ID] = struct{}{}
		switch agg.Op {
		case AggCountRows:
			if agg.Field != (FieldRef{}) {
				return codeError(CodeInvalidArguments)
			}
		case AggCount, AggCountDistinct, AggSum, AggAvg, AggMin, AggMax:
			if !validFieldRef(agg.Field) {
				return codeError(CodeInvalidArguments)
			}
		default:
			return codeError(CodeInvalidArguments)
		}
	}
	grouped := len(q.GroupBy) > 0 || len(q.Aggregates) > 0
	if grouped {
		for _, sel := range q.Select {
			if _, ok := groupSet[sel.Canonical()]; !ok {
				return codeError(CodeInvalidArguments)
			}
		}
	}
	seenOrder := make(map[string]struct{}, len(q.OrderBy))
	for _, ord := range q.OrderBy {
		if ord.Direction != "asc" && ord.Direction != "desc" {
			return codeError(CodeInvalidArguments)
		}
		if ord.AggregateID != "" {
			if ord.Field != (FieldRef{}) {
				return codeError(CodeInvalidArguments)
			}
			if _, ok := aggIDs[ord.AggregateID]; !ok {
				return codeError(CodeInvalidArguments)
			}
			key := "a:" + ord.AggregateID
			if _, dup := seenOrder[key]; dup {
				return codeError(CodeInvalidArguments)
			}
			seenOrder[key] = struct{}{}
			continue
		}
		if !validFieldRef(ord.Field) {
			return codeError(CodeInvalidArguments)
		}
		if grouped {
			if _, ok := groupSet[ord.Field.Canonical()]; !ok {
				return codeError(CodeInvalidArguments)
			}
		}
		key := "f:" + ord.Field.Canonical()
		if _, dup := seenOrder[key]; dup {
			return codeError(CodeInvalidArguments)
		}
		seenOrder[key] = struct{}{}
	}
	if q.Having != nil {
		if !validAggregateID(q.Having.AggregateID) {
			return codeError(CodeInvalidArguments)
		}
		if _, ok := aggIDs[q.Having.AggregateID]; !ok {
			return codeError(CodeInvalidArguments)
		}
		if !isComparisonOp(q.Having.Op) {
			return codeError(CodeInvalidArguments)
		}
	}
	if len(q.Aggregates) > 0 && len(q.GroupBy) > 0 && len(q.OrderBy) == 0 {
		// Grouped output must be deterministically ordered; requiring an
		// explicit order_by avoids unordered group scans.
		return codeError(CodeInvalidArguments)
	}
	// Predicate leaf/depth bounds.
	if q.Where != nil {
		leaves := 0
		if err := countPredicateLeaves(q.Where, 1, limits, &leaves); err != nil {
			return err
		}
	}
	return nil
}

func countPredicateLeaves(p *Predicate, depth int, limits QueryLimits, leaves *int) error {
	if depth > limits.MaxDepth {
		return codeError(CodeInvalidArguments)
	}
	switch p.Kind {
	case PredicateAnd, PredicateOr:
		if len(p.Children) < 1 || len(p.Children) > 16 {
			return codeError(CodeInvalidArguments)
		}
		for i := range p.Children {
			if err := countPredicateLeaves(&p.Children[i], depth+1, limits, leaves); err != nil {
				return err
			}
		}
		return nil
	case PredicateComparison, PredicateIn, PredicatePrefix, PredicateNullCheck:
		*leaves++
		if *leaves > limits.MaxLeaves {
			return codeError(CodeInvalidArguments)
		}
		return nil
	default:
		return codeError(CodeInvalidArguments)
	}
}

func validFieldRef(ref FieldRef) bool {
	if ref.FieldID == "" {
		return false
	}
	if ref.RelationID == "" {
		return IsValidIdentifier(ref.FieldID)
	}
	return IsValidIdentifier(ref.RelationID) && IsValidIdentifier(ref.FieldID)
}
