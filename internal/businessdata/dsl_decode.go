package businessdata

import (
	"fmt"
	"strconv"
	"strings"
)

// DecodeQuery strictly decodes and validates a query_business_data JSON
// request against limits and the trusted catalog. It returns a typed Query
// with every field reference recorded in References. It does not check ACLs;
// call AuthorizeQuery on the result before Compiling.
//
// Error codes: INVALID_ARGUMENTS for syntax/type/limit errors, SCHEMA_CHANGED
// when schema_version does not match the catalog, PERMISSION_DENIED for
// unknown or disabled catalog objects (neutral, never distinguishing the two),
// RELATION_UNVERIFIED for joins referring to unverified relations, and
// QUERY_BUDGET_EXCEEDED for conservative large-text operation restrictions.
func DecodeQuery(raw []byte, catalog Catalog, limits QueryLimits) (*Query, error) {
	limits = normalizeQueryLimits(limits)
	if len(raw) > limits.MaxRequestBytes {
		return nil, codeError(CodeInvalidArguments)
	}
	root, err := parseStrictJSON(raw)
	if err != nil || root.kind != kindObject {
		return nil, codeError(CodeInvalidArguments)
	}
	if err := root.ensureOnlyKeys(
		"schema_version", "table_id", "select", "where", "joins",
		"group_by", "aggregates", "having", "order_by", "limit", "offset",
	); err != nil {
		return nil, codeError(CodeInvalidArguments)
	}

	q := &Query{Limit: 100}
	versionNode, ok := root.member("schema_version")
	if !ok {
		return nil, codeError(CodeInvalidArguments)
	}
	version, err := parseCanonicalPortableInteger(versionNode)
	if err != nil || version < 1 {
		return nil, codeError(CodeInvalidArguments)
	}
	q.SchemaVersion = version
	if catalog.Version < 1 || version != catalog.Version {
		return nil, codeError(CodeSchemaChanged)
	}

	tableNode, ok := root.member("table_id")
	if !ok || tableNode.kind != kindString {
		return nil, codeError(CodeInvalidArguments)
	}
	tableID := tableNode.str
	if !IsValidIdentifier(tableID) {
		return nil, codeError(CodeInvalidArguments)
	}
	table, found := catalog.Table(tableID)
	if !found || !table.Usable() {
		return nil, codeError(CodePermissionDenied)
	}
	q.TableID = tableID

	d := &queryDecoder{
		catalog:   catalog,
		table:     table,
		limits:    limits,
		limitsN:   limits,
		relations: make(map[string]Relation),
		q:         q,
	}

	// Resolve joins first: they determine which relation scopes may be
	// referenced by client field expressions.
	if joinsNode, ok := root.member("joins"); ok {
		if joinsNode.kind != kindArray || len(joinsNode.arr) > limits.MaxJoins {
			return nil, codeError(CodeInvalidArguments)
		}
		seenRel := make(map[string]struct{}, len(joinsNode.arr))
		seenTarget := make(map[string]struct{}, len(joinsNode.arr))
		for _, item := range joinsNode.arr {
			if item.kind != kindObject {
				return nil, codeError(CodeInvalidArguments)
			}
			if err := item.ensureOnlyKeys("relation_id", "kind"); err != nil {
				return nil, codeError(CodeInvalidArguments)
			}
			relIDNode, ok := item.member("relation_id")
			if !ok || relIDNode.kind != kindString {
				return nil, codeError(CodeInvalidArguments)
			}
			kindNode, ok := item.member("kind")
			if !ok || kindNode.kind != kindString || (kindNode.str != "inner" && kindNode.str != "left") {
				return nil, codeError(CodeInvalidArguments)
			}
			relID := relIDNode.str
			if !IsValidIdentifier(relID) {
				return nil, codeError(CodeInvalidArguments)
			}
			if _, dup := seenRel[relID]; dup {
				return nil, codeError(CodeInvalidArguments)
			}
			seenRel[relID] = struct{}{}
			rel, found := catalog.Relation(relID)
			if !found || rel.FromTableID != tableID || !rel.Verified || !rel.Enabled || len(rel.Keys) == 0 {
				return nil, codeError(CodeRelationUnverified)
			}
			if _, dup := seenTarget[rel.TargetTableID]; dup {
				return nil, codeError(CodeInvalidArguments)
			}
			seenTarget[rel.TargetTableID] = struct{}{}
			d.relations[relID] = rel
			q.Joins = append(q.Joins, JoinSpec{RelationID: relID, Kind: kindNode.str})
		}
	}

	if err := d.decodeSelect(root); err != nil {
		return nil, err
	}
	if whereNode, ok := root.member("where"); ok && whereNode.kind != kindNull {
		leaves := 0
		pred, refs, err := d.decodePredicate(whereNode, 1, &leaves)
		if err != nil {
			return nil, err
		}
		q.Where = &pred
		q.References = append(q.References, refs...)
	}
	d.addJoinReferences()

	if err := d.decodeGroupBy(root); err != nil {
		return nil, err
	}
	if err := d.decodeAggregates(root); err != nil {
		return nil, err
	}
	if havingNode, ok := root.member("having"); ok && havingNode.kind != kindNull {
		if err := d.decodeHaving(havingNode); err != nil {
			return nil, err
		}
	}
	if err := d.decodeOrderBy(root); err != nil {
		return nil, err
	}

	if limitNode, ok := root.member("limit"); ok {
		n, err := parseCanonicalPortableInteger(limitNode)
		if err != nil || n < 1 || n > int64(limits.MaxLimit) {
			return nil, codeError(CodeInvalidArguments)
		}
		q.Limit = int(n)
	}
	if offsetNode, ok := root.member("offset"); ok {
		n, err := parseCanonicalPortableInteger(offsetNode)
		if err != nil || n < 0 || n > int64(limits.MaxOffset) {
			return nil, codeError(CodeInvalidArguments)
		}
		q.Offset = int(n)
	}

	if err := d.validateShape(); err != nil {
		return nil, err
	}
	return q, nil
}

type queryDecoder struct {
	catalog   Catalog
	table     Table
	limits    QueryLimits
	limitsN   QueryLimits
	relations map[string]Relation
	q         *Query
	aggs      map[string]aggInfo
	groupSet  map[string]struct{}
}

// resolve maps a client field reference to a catalog field plus a base
// reference. A qualified reference must name a relation selected in joins;
// otherwise it is an invalid argument and never an implicit join.
func (d *queryDecoder) resolve(ref FieldRef) (Field, Reference, error) {
	if ref.RelationID == "" {
		f, ok := d.table.Field(ref.FieldID)
		if !ok || !f.Enabled {
			return Field{}, Reference{}, codeError(CodePermissionDenied)
		}
		return f, Reference{TableID: d.table.TableID, FieldID: ref.FieldID}, nil
	}
	rel, selected := d.relations[ref.RelationID]
	if !selected {
		return Field{}, Reference{}, codeError(CodeInvalidArguments)
	}
	target, ok := d.catalog.Table(rel.TargetTableID)
	if !ok || !target.Usable() {
		return Field{}, Reference{}, codeError(CodePermissionDenied)
	}
	f, ok := target.Field(ref.FieldID)
	if !ok || !f.Enabled {
		return Field{}, Reference{}, codeError(CodePermissionDenied)
	}
	return f, Reference{RelationID: rel.RelationID, TableID: target.TableID, FieldID: ref.FieldID}, nil
}

func (d *queryDecoder) decodeSelect(root *jsonNode) error {
	selectNode, ok := root.member("select")
	if !ok || selectNode.kind != kindArray {
		return codeError(CodeInvalidArguments)
	}
	if len(selectNode.arr) > d.limits.MaxSelect {
		return codeError(CodeInvalidArguments)
	}
	seen := make(map[string]struct{}, len(selectNode.arr))
	for _, item := range selectNode.arr {
		ref, err := parseFieldItem(item)
		if err != nil {
			return err
		}
		canonical := ref.Canonical()
		if _, dup := seen[canonical]; dup {
			return codeError(CodeInvalidArguments)
		}
		seen[canonical] = struct{}{}
		_, baseRef, err := d.resolve(ref)
		if err != nil {
			return err
		}
		baseRef.Use = UseProject
		baseRef.Position = "select"
		d.q.Select = append(d.q.Select, ref)
		d.q.References = append(d.q.References, baseRef)
	}
	return nil
}

func (d *queryDecoder) addJoinReferences() {
	base := d.table
	for _, js := range d.q.Joins {
		rel := d.relations[js.RelationID]
		target, _ := d.catalog.Table(rel.TargetTableID)
		for _, k := range rel.Keys {
			d.q.References = append(d.q.References,
				Reference{Use: UseJoin, TableID: base.TableID, FieldID: k.FromFieldID, Position: "join_on"},
				Reference{
					Use: UseJoin, RelationID: rel.RelationID, TableID: target.TableID,
					FieldID: k.ToFieldID, Position: "join_on",
				},
			)
		}
		d.q.References = append(d.q.References,
			Reference{Use: UseQuery, TableID: base.TableID, FieldID: "", Position: "join_table"},
			Reference{
				Use: UseQuery, RelationID: rel.RelationID, TableID: target.TableID,
				FieldID: "", Position: "join_table",
			},
		)
	}
}

func (d *queryDecoder) decodeGroupBy(root *jsonNode) error {
	d.groupSet = make(map[string]struct{})
	groupNode, ok := root.member("group_by")
	if !ok {
		return nil
	}
	if groupNode.kind != kindArray || len(groupNode.arr) > d.limits.MaxGroupBy {
		return codeError(CodeInvalidArguments)
	}
	for _, item := range groupNode.arr {
		if item.kind != kindString {
			return codeError(CodeInvalidArguments)
		}
		ref, err := ParseFieldRef(item.str)
		if err != nil {
			return codeError(CodeInvalidArguments)
		}
		canonical := ref.Canonical()
		if _, dup := d.groupSet[canonical]; dup {
			return codeError(CodeInvalidArguments)
		}
		d.groupSet[canonical] = struct{}{}
		f, baseRef, err := d.resolve(ref)
		if err != nil {
			return err
		}
		if f.Type.IsTextType() {
			return codeError(CodeQueryBudgetExceeded)
		}
		baseRef.Use = UseGroup
		baseRef.Position = "group_by"
		d.q.GroupBy = append(d.q.GroupBy, ref)
		d.q.References = append(d.q.References, baseRef)
		// Outputting a group value in select requires project permission; the
		// select loop already recorded UseProject for selected fields.
	}
	return nil
}

func (d *queryDecoder) decodeAggregates(root *jsonNode) error {
	d.aggs = make(map[string]aggInfo)
	aggNode, ok := root.member("aggregates")
	if !ok {
		return nil
	}
	if aggNode.kind != kindArray || len(aggNode.arr) > d.limits.MaxAggregates {
		return codeError(CodeInvalidArguments)
	}
	for _, item := range aggNode.arr {
		info, err := d.decodeAggregate(item)
		if err != nil {
			return err
		}
		if _, dup := d.aggs[info.agg.ID]; dup {
			return codeError(CodeInvalidArguments)
		}
		d.aggs[info.agg.ID] = info
		d.q.Aggregates = append(d.q.Aggregates, info.agg)
		if info.agg.Op == AggCountRows {
			d.q.References = append(d.q.References, Reference{
				Use: UseAggregate, TableID: d.table.TableID, Aggregate: AggCountRows,
				Position: "aggregate:" + info.agg.ID,
			})
			continue
		}
		d.q.References = append(d.q.References, Reference{
			Use: UseAggregate, RelationID: info.relationID, TableID: info.tableID,
			FieldID: info.field.FieldID, Aggregate: info.agg.Op,
			Position: "aggregate:" + info.agg.ID,
		})
		if info.agg.Op == AggMin || info.agg.Op == AggMax {
			// min/max may disclose raw values, so project is required too.
			d.q.References = append(d.q.References, Reference{
				Use: UseProject, RelationID: info.relationID, TableID: info.tableID,
				FieldID: info.field.FieldID, Position: "aggregate_project:" + info.agg.ID,
			})
		}
	}
	return nil
}

func (d *queryDecoder) decodeAggregate(item *jsonNode) (aggInfo, error) {
	if item.kind != kindObject {
		return aggInfo{}, codeError(CodeInvalidArguments)
	}
	idNode, ok := item.member("id")
	if !ok || idNode.kind != kindString || !validAggregateID(idNode.str) {
		return aggInfo{}, codeError(CodeInvalidArguments)
	}
	opNode, ok := item.member("op")
	if !ok || opNode.kind != kindString {
		return aggInfo{}, codeError(CodeInvalidArguments)
	}
	switch opNode.str {
	case AggCountRows:
		if err := item.ensureOnlyKeys("id", "op"); err != nil {
			return aggInfo{}, codeError(CodeInvalidArguments)
		}
		return aggInfo{
			agg:     Aggregate{ID: idNode.str, Op: AggCountRows},
			tableID: d.table.TableID,
		}, nil
	case AggCount, AggCountDistinct, AggSum, AggAvg, AggMin, AggMax:
		if err := item.ensureOnlyKeys("id", "op", "field"); err != nil {
			return aggInfo{}, codeError(CodeInvalidArguments)
		}
		fieldNode, ok := item.member("field")
		if !ok || fieldNode.kind != kindString {
			return aggInfo{}, codeError(CodeInvalidArguments)
		}
		ref, err := ParseFieldRef(fieldNode.str)
		if err != nil {
			return aggInfo{}, codeError(CodeInvalidArguments)
		}
		field, baseRef, err := d.resolve(ref)
		if err != nil {
			return aggInfo{}, err
		}
		if field.Type.IsTextType() {
			// TEXT/LONGTEXT support only explicit project or null checks in P0.
			return aggInfo{}, codeError(CodeQueryBudgetExceeded)
		}
		if (opNode.str == AggSum || opNode.str == AggAvg) && !field.Type.IsNumeric() {
			return aggInfo{}, codeError(CodeInvalidArguments)
		}
		agg := Aggregate{ID: idNode.str, Op: opNode.str, Field: ref}
		return aggInfo{
			agg:        agg,
			tableID:    baseRef.TableID,
			relationID: baseRef.RelationID,
			field:      field,
			hasField:   true,
		}, nil
	default:
		return aggInfo{}, codeError(CodeInvalidArguments)
	}
}

func (d *queryDecoder) decodeHaving(node *jsonNode) error {
	if node.kind != kindObject {
		return codeError(CodeInvalidArguments)
	}
	if err := node.ensureOnlyKeys("aggregate_id", "op", "value"); err != nil {
		return codeError(CodeInvalidArguments)
	}
	idNode, ok := node.member("aggregate_id")
	if !ok || idNode.kind != kindString || !validAggregateID(idNode.str) {
		return codeError(CodeInvalidArguments)
	}
	opNode, ok := node.member("op")
	if !ok || opNode.kind != kindString {
		return codeError(CodeInvalidArguments)
	}
	if !isComparisonOp(opNode.str) {
		return codeError(CodeInvalidArguments)
	}
	info, ok := d.aggs[idNode.str]
	if !ok {
		return codeError(CodeInvalidArguments)
	}
	valueNode, ok := node.member("value")
	if !ok || valueNode.kind == kindNull {
		return codeError(CodeInvalidArguments)
	}
	var val TypedValue
	if info.agg.Op == AggCountRows || info.agg.Op == AggCount || info.agg.Op == AggCountDistinct {
		if valueNode.kind != kindNumber {
			return codeError(CodeInvalidArguments)
		}
		n, err := parseCanonicalPortableInteger(valueNode)
		if err != nil || n < 0 {
			return codeError(CodeInvalidArguments)
		}
		val = TypedValue{Type: TypeBigInt, Kind: valueInteger, Integer: n}
	} else {
		parsed, err := parseTypedValue(valueNode, info.field, d.limits)
		if err != nil {
			return codeError(CodeInvalidArguments)
		}
		val = parsed
	}
	d.q.Having = &Having{AggregateID: info.agg.ID, Op: opNode.str, Value: val}
	d.q.References = append(d.q.References, Reference{
		Use: UseAggregate, RelationID: info.relationID, TableID: info.tableID,
		FieldID: info.field.FieldID, Aggregate: info.agg.Op, Position: "having",
	})
	if info.agg.Op == AggMin || info.agg.Op == AggMax {
		d.q.References = append(d.q.References, Reference{
			Use: UseProject, RelationID: info.relationID, TableID: info.tableID,
			FieldID: info.field.FieldID, Position: "having_project",
		})
	}
	return nil
}

func (d *queryDecoder) decodeOrderBy(root *jsonNode) error {
	orderNode, ok := root.member("order_by")
	if !ok {
		return nil
	}
	if orderNode.kind != kindArray || len(orderNode.arr) > d.limits.MaxOrderBy {
		return codeError(CodeInvalidArguments)
	}
	seen := make(map[string]struct{}, len(orderNode.arr))
	for _, item := range orderNode.arr {
		if item.kind != kindObject {
			return codeError(CodeInvalidArguments)
		}
		dirNode, ok := item.member("direction")
		if !ok || dirNode.kind != kindString || (dirNode.str != "asc" && dirNode.str != "desc") {
			return codeError(CodeInvalidArguments)
		}
		fieldNode, hasField := item.member("field")
		aggNode, hasAgg := item.member("aggregate_id")
		if hasField == hasAgg {
			return codeError(CodeInvalidArguments)
		}
		if hasField {
			if err := item.ensureOnlyKeys("field", "direction"); err != nil {
				return codeError(CodeInvalidArguments)
			}
			if fieldNode.kind != kindString {
				return codeError(CodeInvalidArguments)
			}
			ref, err := ParseFieldRef(fieldNode.str)
			if err != nil {
				return codeError(CodeInvalidArguments)
			}
			field, baseRef, err := d.resolve(ref)
			if err != nil {
				return err
			}
			if field.Type.IsTextType() {
				return codeError(CodeQueryBudgetExceeded)
			}
			key := "field:" + ref.Canonical()
			if _, dup := seen[key]; dup {
				return codeError(CodeInvalidArguments)
			}
			seen[key] = struct{}{}
			baseRef.Use = UseOrder
			baseRef.Position = "order_by"
			d.q.OrderBy = append(d.q.OrderBy, OrderItem{Field: ref, Direction: dirNode.str})
			d.q.References = append(d.q.References, baseRef)
			continue
		}
		if err := item.ensureOnlyKeys("aggregate_id", "direction"); err != nil {
			return codeError(CodeInvalidArguments)
		}
		if aggNode.kind != kindString || !validAggregateID(aggNode.str) {
			return codeError(CodeInvalidArguments)
		}
		info, ok := d.aggs[aggNode.str]
		if !ok {
			return codeError(CodeInvalidArguments)
		}
		key := "agg:" + aggNode.str
		if _, dup := seen[key]; dup {
			return codeError(CodeInvalidArguments)
		}
		seen[key] = struct{}{}
		d.q.OrderBy = append(d.q.OrderBy, OrderItem{AggregateID: aggNode.str, Direction: dirNode.str})
		d.q.References = append(d.q.References, Reference{
			Use: UseAggregate, RelationID: info.relationID, TableID: info.tableID,
			FieldID: info.field.FieldID, Aggregate: info.agg.Op, Position: "order_by_aggregate",
		})
	}
	return nil
}

func (d *queryDecoder) validateShape() error {
	q := d.q
	if len(q.Select) == 0 && len(q.Aggregates) == 0 {
		return codeError(CodeInvalidArguments)
	}
	grouped := len(q.GroupBy) > 0 || len(q.Aggregates) > 0
	if grouped {
		for _, sel := range q.Select {
			if _, ok := d.groupSet[sel.Canonical()]; !ok {
				return codeError(CodeInvalidArguments)
			}
		}
		for _, ord := range q.OrderBy {
			if ord.AggregateID != "" {
				continue
			}
			if _, ok := d.groupSet[ord.Field.Canonical()]; !ok {
				return codeError(CodeInvalidArguments)
			}
		}
	}
	if q.Having != nil && len(d.aggs) == 0 {
		return codeError(CodeInvalidArguments)
	}
	if len(q.Aggregates) > 0 && len(q.GroupBy) > 0 && len(q.OrderBy) == 0 {
		return codeError(CodeInvalidArguments)
	}
	return nil
}

func (d *queryDecoder) decodePredicate(node *jsonNode, depth int, leaves *int) (Predicate, []Reference, error) {
	if depth > d.limits.MaxDepth {
		return Predicate{}, nil, codeError(CodeInvalidArguments)
	}
	if node.kind != kindObject {
		return Predicate{}, nil, codeError(CodeInvalidArguments)
	}
	if andNode, ok := node.member("and"); ok {
		if err := node.ensureOnlyKeys("and"); err != nil {
			return Predicate{}, nil, codeError(CodeInvalidArguments)
		}
		return d.decodePredicateGroup(PredicateAnd, andNode, depth, leaves)
	}
	if orNode, ok := node.member("or"); ok {
		if err := node.ensureOnlyKeys("or"); err != nil {
			return Predicate{}, nil, codeError(CodeInvalidArguments)
		}
		return d.decodePredicateGroup(PredicateOr, orNode, depth, leaves)
	}
	if err := node.ensureOnlyKeys("field", "op", "value"); err != nil {
		return Predicate{}, nil, codeError(CodeInvalidArguments)
	}
	fieldNode, ok := node.member("field")
	if !ok || fieldNode.kind != kindString {
		return Predicate{}, nil, codeError(CodeInvalidArguments)
	}
	opNode, ok := node.member("op")
	if !ok || opNode.kind != kindString {
		return Predicate{}, nil, codeError(CodeInvalidArguments)
	}
	ref, err := ParseFieldRef(fieldNode.str)
	if err != nil {
		return Predicate{}, nil, codeError(CodeInvalidArguments)
	}
	field, baseRef, err := d.resolve(ref)
	if err != nil {
		return Predicate{}, nil, err
	}
	baseRef.Use = UseFilter
	baseRef.Position = "where"
	valueNode, hasValue := node.member("value")

	switch opNode.str {
	case OpIsNull, OpIsNotNull:
		if hasValue {
			return Predicate{}, nil, codeError(CodeInvalidArguments)
		}
		if err := d.consumeLeaf(leaves); err != nil {
			return Predicate{}, nil, err
		}
		return Predicate{Kind: PredicateNullCheck, Field: ref, Op: opNode.str},
			[]Reference{baseRef}, nil
	case OpPrefix:
		if field.Type.IsTextType() {
			return Predicate{}, nil, codeError(CodeQueryBudgetExceeded)
		}
		if field.Type != TypeVarchar || !hasValue || valueNode.kind != kindString {
			return Predicate{}, nil, codeError(CodeInvalidArguments)
		}
		val, err := parseTypedValue(valueNode, field, d.limits)
		if err != nil || val.Str == "" {
			return Predicate{}, nil, codeError(CodeInvalidArguments)
		}
		if err := d.consumeLeaf(leaves); err != nil {
			return Predicate{}, nil, err
		}
		return Predicate{Kind: PredicatePrefix, Field: ref, Op: OpPrefix, Value: val},
			[]Reference{baseRef}, nil
	case OpIn:
		if field.Type.IsTextType() {
			return Predicate{}, nil, codeError(CodeQueryBudgetExceeded)
		}
		if !hasValue || valueNode.kind != kindArray {
			return Predicate{}, nil, codeError(CodeInvalidArguments)
		}
		n := len(valueNode.arr)
		if n < 1 || n > d.limits.MaxInValues {
			return Predicate{}, nil, codeError(CodeInvalidArguments)
		}
		seen := make(map[string]struct{}, n)
		values := make([]TypedValue, 0, n)
		for _, item := range valueNode.arr {
			val, err := parseTypedValue(item, field, d.limits)
			if err != nil {
				return Predicate{}, nil, codeError(CodeInvalidArguments)
			}
			key := typedValueKey(val)
			if _, dup := seen[key]; dup {
				return Predicate{}, nil, codeError(CodeInvalidArguments)
			}
			seen[key] = struct{}{}
			values = append(values, val)
		}
		if err := d.consumeLeaf(leaves); err != nil {
			return Predicate{}, nil, err
		}
		return Predicate{Kind: PredicateIn, Field: ref, Op: OpIn, InValues: values},
			[]Reference{baseRef}, nil
	case OpEq, OpNe, OpLt, OpLte, OpGt, OpGte:
		if field.Type.IsTextType() {
			return Predicate{}, nil, codeError(CodeQueryBudgetExceeded)
		}
		if !hasValue {
			return Predicate{}, nil, codeError(CodeInvalidArguments)
		}
		val, err := parseTypedValue(valueNode, field, d.limits)
		if err != nil {
			return Predicate{}, nil, codeError(CodeInvalidArguments)
		}
		if err := d.consumeLeaf(leaves); err != nil {
			return Predicate{}, nil, err
		}
		return Predicate{Kind: PredicateComparison, Field: ref, Op: opNode.str, Value: val},
			[]Reference{baseRef}, nil
	default:
		// Includes raw SQL, LIKE, functions and unknown operators.
		return Predicate{}, nil, codeError(CodeInvalidArguments)
	}
}

func (d *queryDecoder) consumeLeaf(leaves *int) error {
	*leaves++
	if *leaves > d.limits.MaxLeaves {
		return codeError(CodeInvalidArguments)
	}
	return nil
}

func (d *queryDecoder) decodePredicateGroup(
	kind PredicateKind,
	childrenNode *jsonNode,
	depth int,
	leaves *int,
) (Predicate, []Reference, error) {
	if childrenNode == nil || childrenNode.kind != kindArray {
		return Predicate{}, nil, codeError(CodeInvalidArguments)
	}
	if len(childrenNode.arr) < 1 || len(childrenNode.arr) > 16 {
		return Predicate{}, nil, codeError(CodeInvalidArguments)
	}
	pred := Predicate{Kind: kind}
	var refs []Reference
	for _, child := range childrenNode.arr {
		sub, subRefs, err := d.decodePredicate(child, depth+1, leaves)
		if err != nil {
			return Predicate{}, nil, err
		}
		pred.Children = append(pred.Children, sub)
		refs = append(refs, subRefs...)
	}
	return pred, refs, nil
}

func parseFieldItem(item *jsonNode) (FieldRef, error) {
	if item == nil || item.kind != kindObject {
		return FieldRef{}, codeError(CodeInvalidArguments)
	}
	if err := item.ensureOnlyKeys("field"); err != nil {
		return FieldRef{}, codeError(CodeInvalidArguments)
	}
	fieldNode, ok := item.member("field")
	if !ok || fieldNode.kind != kindString {
		return FieldRef{}, codeError(CodeInvalidArguments)
	}
	ref, err := ParseFieldRef(fieldNode.str)
	if err != nil {
		return FieldRef{}, codeError(CodeInvalidArguments)
	}
	return ref, nil
}

func parseCanonicalPortableInteger(node *jsonNode) (int64, error) {
	if node == nil || node.kind != kindNumber {
		return 0, fmt.Errorf("expected integer")
	}
	if strings.ContainsAny(node.num, ".eE") {
		return 0, fmt.Errorf("expected integer")
	}
	n, err := strconv.ParseInt(node.num, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("integer out of range")
	}
	if n < minInt53 || n > maxInt53 {
		return 0, fmt.Errorf("integer exceeds safe range")
	}
	if strconv.FormatInt(n, 10) != node.num {
		return 0, fmt.Errorf("non-canonical integer")
	}
	return n, nil
}

func typedValueKey(v TypedValue) string {
	switch v.Kind {
	case valueString:
		return "s:" + v.Str
	case valueInteger:
		return "i:" + strconv.FormatInt(v.Integer, 10)
	case valueFloat:
		return "f:" + strconv.FormatFloat(v.Float, 'g', -1, 64)
	case valueBool:
		if v.Bool {
			return "b:1"
		}
		return "b:0"
	default:
		return ""
	}
}

func validAggregateID(id string) bool {
	if len(id) != 2 || id[0] != 'a' {
		return false
	}
	return id[1] >= '1' && id[1] <= '8'
}

func isComparisonOp(op string) bool {
	switch op {
	case OpEq, OpNe, OpLt, OpLte, OpGt, OpGte:
		return true
	default:
		return false
	}
}

// Relation looks up a relation by ID.
func (c Catalog) Relation(relationID string) (Relation, bool) {
	for _, r := range c.Relations {
		if r.RelationID == relationID {
			return r, true
		}
	}
	return Relation{}, false
}
