package businessdata

import (
	"fmt"
	"strings"
)

// CompiledQuery is an immutable, server-generated read-only SELECT template
// with typed bind parameters. Identifiers come only from the trusted catalog
// and every client value is a "?" placeholder bound from BindArgs. There is
// no API accepting free-form SQL from a caller.
type CompiledQuery struct {
	tableID         string
	userID          string
	sourceID        string
	template        string
	explainTemplate string
	columns         []CompiledColumn
	binds           []any
	references      []Reference
	catalogVersion  int64
	sourceVersion   int64
	grantVersion    int64
	limit           int
	offset          int
	stableSortKey   []string
	implicitOrder   []OrderItem
}

// CompiledColumn describes one output column in deterministic order.
type CompiledColumn struct {
	FieldID  string
	Relation string
	TableID  string
	Type     FieldType
	Encoding Encoding
	Nullable bool
	Source   string // "field" or aggregate id
	// Decimal is the trusted (precision, scale) metadata for DECIMAL output
	// columns (including a decimal column's MIN/MAX), used to validate scanned
	// values against the catalog type without float64.
	Decimal *DecimalPrecision
}

// Compile turns a decoded query into a parameterized SELECT for the trusted
// catalog and grant. It derives every authorization reference directly from
// the query AST (never trusting a caller-supplied References slice), applies
// the conservative static budgets, and returns a CompiledQuery.
func Compile(q *Query, catalog Catalog, grant VerifiedGrant, limits QueryLimits) (*CompiledQuery, error) {
	if q == nil {
		return nil, codeError(CodeInvalidArguments)
	}
	limits = normalizeQueryLimits(limits)
	refs, relations, table, err := collectReferences(q, catalog, limits)
	if err != nil {
		return nil, err
	}
	if !validAuthoritySnapshot(catalog, grant) || q.SchemaVersion != catalog.Version {
		return nil, codeError(CodePermissionDenied)
	}
	// Every derived reference must be granted (including auto_order and
	// join key references).
	for _, ref := range refs {
		if err := authorizeDerivedReference(q, grant, ref); err != nil {
			return nil, err
		}
	}
	// Unverified business metrics fail explicitly.
	for _, agg := range q.Aggregates {
		if !MetricApproved(agg.Op) {
			return nil, codeError(CodeMetricUnverified)
		}
	}

	c := &compiler{
		catalog:    catalog,
		grant:      grant,
		limits:     limits,
		table:      table,
		relations:  relations,
		aggInfo:    make(map[string]aggInfo),
		columnMeta: make(map[string]CompiledColumn),
	}
	out := &CompiledQuery{
		tableID:        q.TableID,
		userID:         grant.UserID,
		sourceID:       grant.SourceID,
		catalogVersion: catalog.Version,
		sourceVersion:  grant.SourceVersion,
		grantVersion:   grant.GrantVersion,
		limit:          q.Limit,
		offset:         q.Offset,
		references:     append([]Reference(nil), refs...),
	}

	// Output columns: select fields then aggregates in declaration order.
	seenColumn := make(map[string]struct{})
	for _, sel := range q.Select {
		field, base, err := c.resolveField(sel)
		if err != nil {
			return nil, err
		}
		key := "f:" + sel.Canonical()
		if _, dup := seenColumn[key]; dup {
			return nil, codeError(CodeInvalidArguments)
		}
		seenColumn[key] = struct{}{}
		col := CompiledColumn{
			FieldID: sel.FieldID, Relation: sel.RelationID, TableID: base.TableID,
			Type: field.Type, Encoding: EncodingFor(field.Type),
			Nullable: field.Nullable, Source: "field",
			Decimal: field.Decimal,
		}
		out.columns = append(out.columns, col)
		c.columnMeta[sel.Canonical()] = col
	}
	for _, agg := range q.Aggregates {
		info, err := c.resolveAggregate(agg)
		if err != nil {
			return nil, err
		}
		c.aggInfo[agg.ID] = info
		key := "a:" + agg.ID
		if _, dup := seenColumn[key]; dup {
			return nil, codeError(CodeInvalidArguments)
		}
		seenColumn[key] = struct{}{}
		resultType := aggResultType(info)
		col := CompiledColumn{
			FieldID: agg.ID, Type: resultType, Encoding: EncodingFor(resultType),
			Nullable: true, Source: agg.ID,
		}
		if resultType == TypeDecimal {
			// AVG over DECIMAL can produce extra fractional digits; only copy
			// catalog precision for MIN/MAX (exact original values). AVG
			// retains scale-only validation through its result formatting.
			if (agg.Op == AggMin || agg.Op == AggMax) && info.hasField {
				col.Decimal = info.field.Decimal
			}
		}
		switch agg.Op {
		case AggCountRows:
			col.Nullable = false
		case AggCount, AggCountDistinct:
			col.Nullable = false
		case AggMin, AggMax:
			col.Nullable = info.field.Nullable
		}
		out.columns = append(out.columns, col)
	}

	// ORDER BY: rows use the verified stable unique key (user order must be
	// a prefix of the key); aggregates order explicitly by aggregates or
	// grouped fields.
	var orderSQL []string
	switch {
	case len(q.GroupBy) > 0:
		// Grouped output never gets an implicit stable-key order; explicit
		// order_by fields must be grouped columns and aggregates.
		orderSQL, err = c.compileAggregateOrder(q)
		if err != nil {
			return nil, err
		}
	case len(q.Aggregates) > 0:
		orderSQL, err = c.compileAggregateOrder(q)
		if err != nil {
			return nil, err
		}
	default:
		orderSQL, out.stableSortKey, out.implicitOrder, err = c.compileRowOrder(q)
		if err != nil {
			return nil, err
		}
	}

	// SELECT list.
	selectParts := make([]string, 0, len(out.columns))
	for _, sel := range q.Select {
		expr, err := c.fieldExpr(sel)
		if err != nil {
			return nil, err
		}
		selectParts = append(selectParts, expr)
	}
	for _, agg := range q.Aggregates {
		expr, err := c.aggregateExpr(c.aggInfo[agg.ID])
		if err != nil {
			return nil, err
		}
		selectParts = append(selectParts, expr)
	}

	// FROM / JOIN.
	fromSQL := QuoteIdent(table.EffectivePhysical()) + " AS " + baseAlias
	for _, js := range q.Joins {
		rel := relations[js.RelationID]
		target, ok := catalog.Table(rel.TargetTableID)
		if !ok || !isSafePhysicalIdentifier(target.EffectivePhysical()) {
			return nil, codeError(CodePermissionDenied)
		}
		alias := relationAlias(rel.RelationID)
		keyword := "INNER JOIN "
		if js.Kind == "left" {
			keyword = "LEFT JOIN "
		}
		onParts := make([]string, 0, len(rel.Keys))
		for _, k := range rel.Keys {
			fromField, ok := table.Field(k.FromFieldID)
			if !ok || !isSafePhysicalIdentifier(fromField.EffectivePhysical()) {
				return nil, codeError(CodePermissionDenied)
			}
			toField, ok := target.Field(k.ToFieldID)
			if !ok || !isSafePhysicalIdentifier(toField.EffectivePhysical()) {
				return nil, codeError(CodePermissionDenied)
			}
			onParts = append(onParts,
				baseAlias+"."+QuoteIdent(fromField.EffectivePhysical())+" = "+
					alias+"."+QuoteIdent(toField.EffectivePhysical()))
		}
		fromSQL += " " + keyword + QuoteIdent(target.EffectivePhysical()) + " AS " + alias +
			" ON (" + strings.Join(onParts, " AND ") + ")"
	}

	// WHERE (binds appended in deterministic traversal order).
	binds := make([]any, 0, 16)
	whereSQL := ""
	if q.Where != nil {
		where, err := c.compilePredicate(q.Where, &binds)
		if err != nil {
			return nil, err
		}
		whereSQL = " WHERE " + where
	}

	// GROUP BY.
	groupSQL := ""
	if len(q.GroupBy) > 0 {
		parts := make([]string, 0, len(q.GroupBy))
		for _, g := range q.GroupBy {
			expr, err := c.fieldExpr(g)
			if err != nil {
				return nil, err
			}
			parts = append(parts, expr)
		}
		groupSQL = " GROUP BY " + strings.Join(parts, ", ")
	}

	// HAVING.
	havingSQL := ""
	if q.Having != nil {
		info := c.aggInfo[q.Having.AggregateID]
		if !validBindValueKind(q.Having.Value.Kind) {
			return nil, codeError(CodeInvalidArguments)
		}
		if info.agg.Op == AggCountRows || info.agg.Op == AggCount || info.agg.Op == AggCountDistinct {
			if err := validateCountTypedValue(q.Having.Value); err != nil {
				return nil, codeError(CodeInvalidArguments)
			}
		} else if err := validateTypedValue(q.Having.Value, info.field, c.limits); err != nil {
			return nil, codeError(CodeInvalidArguments)
		}
		aggExpr, err := c.aggregateExpr(info)
		if err != nil {
			return nil, err
		}
		op, err := sqlComparisonOp(q.Having.Op)
		if err != nil {
			return nil, err
		}
		binds = append(binds, q.Having.Value.CastValue())
		havingSQL = " HAVING " + aggExpr + " " + op + " ?"
	}

	orderClause := ""
	if len(orderSQL) > 0 {
		orderClause = " ORDER BY " + strings.Join(orderSQL, ", ")
	}

	// LIMIT/OFFSET always bound as placeholders; values are validated ints.
	binds = append(binds, q.Limit, q.Offset)

	template := "SELECT " + strings.Join(selectParts, ", ") +
		" FROM " + fromSQL + whereSQL + groupSQL + havingSQL + orderClause +
		" LIMIT ? OFFSET ?"

	// Static complexity budgets (10-F).
	if err := c.checkBudget(q); err != nil {
		return nil, err
	}

	out.template = template
	out.explainTemplate = "EXPLAIN FORMAT=JSON " + template
	out.binds = binds
	if err := validateCompiledTemplate(out.template, len(out.binds)); err != nil {
		return nil, codeError(CodePermissionDenied)
	}
	return out, nil
}

const baseAlias = "t0"

func relationAlias(relationID string) string {
	return "r_" + relationID
}

type aggInfo struct {
	agg        Aggregate
	tableID    string
	relationID string
	field      Field
	hasField   bool
}

type compiler struct {
	catalog    Catalog
	grant      VerifiedGrant
	limits     QueryLimits
	table      Table
	relations  map[string]Relation
	aggInfo    map[string]aggInfo
	columnMeta map[string]CompiledColumn
}

func (c *compiler) resolveField(ref FieldRef) (Field, Reference, error) {
	if ref.RelationID == "" {
		f, ok := c.table.Field(ref.FieldID)
		if !ok || !f.Enabled {
			return Field{}, Reference{}, codeError(CodePermissionDenied)
		}
		return f, Reference{TableID: c.table.TableID, FieldID: ref.FieldID}, nil
	}
	rel, ok := c.relations[ref.RelationID]
	if !ok {
		return Field{}, Reference{}, codeError(CodeInvalidArguments)
	}
	target, ok := c.catalog.Table(rel.TargetTableID)
	if !ok || !target.Usable() {
		return Field{}, Reference{}, codeError(CodePermissionDenied)
	}
	f, ok := target.Field(ref.FieldID)
	if !ok || !f.Enabled {
		return Field{}, Reference{}, codeError(CodePermissionDenied)
	}
	return f, Reference{RelationID: ref.RelationID, TableID: target.TableID, FieldID: ref.FieldID}, nil
}

func (c *compiler) resolveAggregate(agg Aggregate) (aggInfo, error) {
	if agg.Op == AggCountRows {
		return aggInfo{agg: agg, tableID: c.table.TableID}, nil
	}
	field, base, err := c.resolveField(agg.Field)
	if err != nil {
		return aggInfo{}, err
	}
	if field.Type.IsTextType() {
		return aggInfo{}, codeError(CodeQueryBudgetExceeded)
	}
	if (agg.Op == AggSum || agg.Op == AggAvg) && !field.Type.IsNumeric() {
		return aggInfo{}, codeError(CodeInvalidArguments)
	}
	return aggInfo{
		agg: agg, tableID: base.TableID, relationID: base.RelationID,
		field: field, hasField: true,
	}, nil
}

func aggResultType(info aggInfo) FieldType {
	switch info.agg.Op {
	case AggCountRows, AggCount, AggCountDistinct:
		return TypeBigInt
	case AggMin, AggMax, AggSum:
		return info.field.Type
	case AggAvg:
		if info.field.Type == TypeDecimal {
			return TypeDecimal
		}
		return TypeDouble
	default:
		return TypeBigInt
	}
}

func (c *compiler) fieldExpr(ref FieldRef) (string, error) {
	field, _, err := c.resolveField(ref)
	if err != nil {
		return "", err
	}
	if !isSafePhysicalIdentifier(field.EffectivePhysical()) {
		return "", codeError(CodePermissionDenied)
	}
	if ref.RelationID == "" {
		return baseAlias + "." + QuoteIdent(field.EffectivePhysical()), nil
	}
	if _, ok := c.relations[ref.RelationID]; !ok {
		return "", codeError(CodeInvalidArguments)
	}
	return relationAlias(ref.RelationID) + "." + QuoteIdent(field.EffectivePhysical()), nil
}

func (c *compiler) aggregateExpr(info aggInfo) (string, error) {
	switch info.agg.Op {
	case AggCountRows:
		return "COUNT(*)", nil
	case AggCount:
		expr, err := c.fieldExpr(info.agg.Field)
		if err != nil {
			return "", err
		}
		return "COUNT(" + expr + ")", nil
	case AggCountDistinct:
		expr, err := c.fieldExpr(info.agg.Field)
		if err != nil {
			return "", err
		}
		return "COUNT(DISTINCT " + expr + ")", nil
	case AggSum:
		expr, err := c.fieldExpr(info.agg.Field)
		if err != nil {
			return "", err
		}
		return "SUM(" + expr + ")", nil
	case AggAvg:
		expr, err := c.fieldExpr(info.agg.Field)
		if err != nil {
			return "", err
		}
		return "AVG(" + expr + ")", nil
	case AggMin:
		expr, err := c.fieldExpr(info.agg.Field)
		if err != nil {
			return "", err
		}
		return "MIN(" + expr + ")", nil
	case AggMax:
		expr, err := c.fieldExpr(info.agg.Field)
		if err != nil {
			return "", err
		}
		return "MAX(" + expr + ")", nil
	default:
		return "", codeError(CodeMetricUnverified)
	}
}

func sqlComparisonOp(op string) (string, error) {
	switch op {
	case OpEq:
		return "=", nil
	case OpNe:
		return "<>", nil
	case OpLt:
		return "<", nil
	case OpLte:
		return "<=", nil
	case OpGt:
		return ">", nil
	case OpGte:
		return ">=", nil
	default:
		return "", codeError(CodeInvalidArguments)
	}
}

func (c *compiler) compilePredicate(p *Predicate, binds *[]any) (string, error) {
	switch p.Kind {
	case PredicateAnd, PredicateOr:
		if len(p.Children) < 1 || len(p.Children) > 16 {
			return "", codeError(CodeInvalidArguments)
		}
		sep := " AND "
		if p.Kind == PredicateOr {
			sep = " OR "
		}
		parts := make([]string, 0, len(p.Children))
		for i := range p.Children {
			part, err := c.compilePredicate(&p.Children[i], binds)
			if err != nil {
				return "", err
			}
			parts = append(parts, part)
		}
		if len(parts) == 1 {
			return parts[0], nil
		}
		return "(" + strings.Join(parts, sep) + ")", nil
	case PredicateNullCheck:
		expr, err := c.fieldExpr(p.Field)
		if err != nil {
			return "", err
		}
		switch p.Op {
		case OpIsNull:
			return expr + " IS NULL", nil
		case OpIsNotNull:
			return expr + " IS NOT NULL", nil
		default:
			return "", codeError(CodeInvalidArguments)
		}
	case PredicatePrefix:
		expr, err := c.fieldExpr(p.Field)
		if err != nil {
			return "", err
		}
		if p.Value.Kind != valueString {
			return "", codeError(CodeInvalidArguments)
		}
		if f, _, ferr := c.resolveField(p.Field); ferr != nil {
			return "", ferr
		} else if err := validateTypedValue(p.Value, f, c.limits); err != nil || p.Value.Str == "" {
			return "", codeError(CodeInvalidArguments)
		}
		pattern := escapeLikePrefix(p.Value.Str)
		*binds = append(*binds, pattern)
		return expr + " LIKE ? ESCAPE '\\\\'", nil
	case PredicateIn:
		expr, err := c.fieldExpr(p.Field)
		if err != nil {
			return "", err
		}
		f, _, ferr := c.resolveField(p.Field)
		if ferr != nil {
			return "", ferr
		}
		if err := validateInValues(p.InValues, f, c.limits); err != nil {
			return "", codeError(CodeInvalidArguments)
		}
		placeholders := make([]string, len(p.InValues))
		for i, v := range p.InValues {
			placeholders[i] = "?"
			*binds = append(*binds, v.CastValue())
		}
		return expr + " IN (" + strings.Join(placeholders, ", ") + ")", nil
	case PredicateComparison:
		expr, err := c.fieldExpr(p.Field)
		if err != nil {
			return "", err
		}
		f, _, ferr := c.resolveField(p.Field)
		if ferr != nil {
			return "", ferr
		}
		if err := validateTypedValue(p.Value, f, c.limits); err != nil {
			return "", codeError(CodeInvalidArguments)
		}
		op, err := sqlComparisonOp(p.Op)
		if err != nil {
			return "", err
		}
		*binds = append(*binds, p.Value.CastValue())
		return expr + " " + op + " ?", nil
	default:
		return "", codeError(CodeInvalidArguments)
	}
}

// validBindValueKind rejects zero/invalid TypedValue kinds supplied on
// hand-built predicates before any value is appended to the bind list.
func validBindValueKind(k valueKind) bool {
	switch k {
	case valueString, valueInteger, valueFloat:
		return true
	default:
		return false
	}
}

// escapeLikePrefix turns a literal prefix into a LIKE pattern anchored at the
// start, escaping \, % and _ so the prefix cannot act as a wildcard.
func escapeLikePrefix(prefix string) string {
	var b strings.Builder
	for _, r := range prefix {
		switch r {
		case '\\', '%', '_':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('%')
	return b.String()
}

func (c *compiler) compileRowOrder(q *Query) ([]string, []string, []OrderItem, error) {
	key, ok := c.table.ResolvedStableSortKey()
	if !ok {
		return nil, nil, nil, codeError(CodePermissionDenied)
	}
	// User order_by must be a prefix of the verified stable sort key.
	for i, ord := range q.OrderBy {
		if ord.AggregateID != "" || ord.Field.RelationID != "" {
			return nil, nil, nil, codeError(CodeInvalidArguments)
		}
		if i >= len(key) || key[i].FieldID != ord.Field.FieldID {
			return nil, nil, nil, codeError(CodePermissionDenied)
		}
	}
	keyIDs := make([]string, 0, len(key))
	parts := make([]string, 0, len(key))
	var implicit []OrderItem
	for i, f := range key {
		keyIDs = append(keyIDs, f.FieldID)
		direction := "asc"
		if i < len(q.OrderBy) {
			direction = q.OrderBy[i].Direction
		} else {
			implicit = append(implicit, OrderItem{
				Field: FieldRef{FieldID: f.FieldID}, Direction: direction,
			})
		}
		parts = append(parts, baseAlias+"."+QuoteIdent(f.EffectivePhysical())+" "+strings.ToUpper(direction))
	}
	return parts, keyIDs, implicit, nil
}

func (c *compiler) compileAggregateOrder(q *Query) ([]string, error) {
	if len(q.GroupBy) > 0 && len(q.OrderBy) == 0 {
		return nil, codeError(CodeInvalidArguments)
	}
	parts := make([]string, 0, len(q.OrderBy))
	for _, ord := range q.OrderBy {
		if ord.AggregateID != "" {
			info, ok := c.aggInfo[ord.AggregateID]
			if !ok {
				return nil, codeError(CodeInvalidArguments)
			}
			expr, err := c.aggregateExpr(info)
			if err != nil {
				return nil, err
			}
			parts = append(parts, expr+" "+strings.ToUpper(ord.Direction))
			continue
		}
		if !containsRef(q.GroupBy, ord.Field) {
			return nil, codeError(CodeInvalidArguments)
		}
		expr, err := c.fieldExpr(ord.Field)
		if err != nil {
			return nil, err
		}
		parts = append(parts, expr+" "+strings.ToUpper(ord.Direction))
	}
	return parts, nil
}

func containsRef(refs []FieldRef, target FieldRef) bool {
	canonical := target.Canonical()
	for _, r := range refs {
		if r.Canonical() == canonical {
			return true
		}
	}
	return false
}

// checkBudget applies the conservative P0 static complexity budgets from
// 10-F. It never executes SQL; EXPLAIN evaluation consumes ExplainTemplate
// and these bind parameters in a later trusted step under the same quota.
func (c *compiler) checkBudget(q *Query) error {
	// Non-indexed filters on large (>50000 estimated) or unknown-size tables
	// are rejected. Small tables with known estimates still require the
	// EXPLAIN preflight performed by the trusted executor before dispatch.
	// Each OR branch must be independently served by a leftmost index prefix,
	// and columns within one branch must form an ordered index prefix; the
	// union of columns across branches is never treated as one index.
	estimateKnown := c.table.EstimatedRows > 0
	if q.Where != nil && (!estimateKnown || c.table.EstimatedRows > 50000) {
		if err := c.checkFilterIndexes(q.Where); err != nil {
			return err
		}
	}
	// Aggregate/group operations: only allowed when the trusted metadata
	// estimate is known and <= 20000; unknown estimates are rejected.
	if len(q.Aggregates) > 0 {
		if !estimateKnown || c.table.EstimatedRows > 20000 {
			return codeError(CodeQueryBudgetExceeded)
		}
	}
	// GROUP BY requires a verified index-prefix plan in P0; until the
	// catalog records that verification, grouped queries are refused rather
	// than assuming an unverified filesort/temporary table is acceptable.
	if len(q.GroupBy) > 0 && !c.table.GroupIndexVerified {
		return codeError(CodeQueryBudgetExceeded)
	}
	return nil
}

// checkFilterIndexes enforces that every filter branch is backed by a
// leftmost index prefix. OR branches are checked independently because each
// branch may use a different index; helper predicates (IS NULL / prefix) are
// not assumed indexable. Joined-relation filters are checked against the
// and-branch root only through the base-table fields they reference; any
// qualified filter with no base-table index support exceeds the budget.
func (c *compiler) checkFilterIndexes(p *Predicate) error {
	if p == nil {
		return codeError(CodeInvalidArguments)
	}
	switch p.Kind {
	case PredicateOr:
		// Every OR branch must be separately supported; one unsupported
		// branch makes the whole disjunction over budget.
		for i := range p.Children {
			if err := c.checkFilterIndexes(&p.Children[i]); err != nil {
				return err
			}
		}
		return nil
	case PredicateAnd:
		// AND terms must be supported together: collect the ordered equality
		// columns at this level and require either one leftmost index prefix
		// covering all of them or each leaf individually backed by a leftmost
		// prefix (never treat a union of columns as one index).
		ordered := make([]string, 0, len(p.Children))
		leafErrs := make([]error, len(p.Children))
		relationQualified := false
		for i := range p.Children {
			child := &p.Children[i]
			switch child.Kind {
			case PredicateComparison, PredicateIn, PredicatePrefix:
				if child.Field.RelationID != "" {
					leafErrs[i] = codeError(CodeQueryBudgetExceeded)
					relationQualified = true
					continue
				}
				ordered = append(ordered, child.Field.FieldID)
				if !c.table.HasIndexPrefix([]string{child.Field.FieldID}) {
					leafErrs[i] = codeError(CodeQueryBudgetExceeded)
				}
			case PredicateNullCheck:
				leafErrs[i] = c.checkFilterIndexes(child)
			default:
				leafErrs[i] = c.checkFilterIndexes(child)
			}
		}
		if relationQualified {
			return codeError(CodeQueryBudgetExceeded)
		}
		// A multi-column prefix (a,b) supports the whole AND even if b alone
		// would not lead an index.
		if len(ordered) > 0 && c.table.HasIndexPrefix(ordered) {
			// Check non-leaf children and relation-qualified leaves still.
			for i, child := range p.Children {
				if child.Kind == PredicateAnd || child.Kind == PredicateOr {
					if err := leafErrs[i]; err != nil {
						return err
					}
				}
				if leafErrs[i] != nil && child.Kind != PredicateComparison &&
					child.Kind != PredicateIn && child.Kind != PredicatePrefix {
					return leafErrs[i]
				}
			}
			return nil
		}
		for _, err := range leafErrs {
			if err != nil {
				return err
			}
		}
		return nil
	case PredicateComparison, PredicateIn, PredicatePrefix:
		if p.Field.RelationID != "" {
			return codeError(CodeQueryBudgetExceeded)
		}
		if !c.table.HasIndexPrefix([]string{p.Field.FieldID}) {
			return codeError(CodeQueryBudgetExceeded)
		}
		return nil
	case PredicateNullCheck:
		// IS NULL / IS NOT NULL is only index-supported as the leftmost key.
		if p.Field.RelationID != "" {
			return codeError(CodeQueryBudgetExceeded)
		}
		if !c.table.HasIndexPrefix([]string{p.Field.FieldID}) {
			return codeError(CodeQueryBudgetExceeded)
		}
		return nil
	default:
		return codeError(CodeInvalidArguments)
	}
}

// authorizeDerivedReference checks one reference derived from the AST.
func authorizeDerivedReference(_ *Query, grant VerifiedGrant, ref Reference) error {
	tg, ok := grant.Tables[ref.TableID]
	if !ok {
		return codeError(CodePermissionDenied)
	}
	if !rowPolicyUsable(tg) {
		return codeError(CodePermissionDenied)
	}
	if !tg.Actions.Query {
		return codeError(CodePermissionDenied)
	}
	switch ref.Use {
	case UseQuery:
		return nil
	case UseAggregate:
		if ref.Aggregate == AggCountRows {
			if !tg.Actions.CountRows {
				return codeError(CodePermissionDenied)
			}
			return nil
		}
		if !MetricApproved(ref.Aggregate) {
			return codeError(CodeMetricUnverified)
		}
		fg, ok := tg.Fields[ref.FieldID]
		if !ok || ref.Aggregate == "" || !fg.AggregateOp[ref.Aggregate] {
			return codeError(CodePermissionDenied)
		}
		return nil
	}
	fg, ok := tg.Fields[ref.FieldID]
	if !ok {
		return codeError(CodePermissionDenied)
	}
	var allowed bool
	switch ref.Use {
	case UseProject:
		allowed = fg.Project
	case UseFilter:
		allowed = fg.Filter
	case UseOrder:
		allowed = fg.Order
	case UseGroup:
		allowed = fg.Group
	case UseJoin:
		allowed = fg.Join
	default:
		allowed = false
	}
	if !allowed {
		return codeError(CodePermissionDenied)
	}
	return nil
}

// SQLTemplate returns the parameterized SELECT template. Bind values are
// never embedded in it.
func (c *CompiledQuery) SQLTemplate() string {
	if c == nil {
		return ""
	}
	return c.template
}

// ExplainTemplate returns the read-only EXPLAIN template (never ANALYZE).
// The trusted executor may run it against the source connection under the
// same global quota/lease and deadline; this package never executes it.
func (c *CompiledQuery) ExplainTemplate() string {
	if c == nil {
		return ""
	}
	return c.explainTemplate
}

// BindArgs returns a copy of the ordered bind values matching each "?" in
// SQLTemplate. Values are canonical strings/ints/floats, never SQL text.
func (c *CompiledQuery) BindArgs() []any {
	if c == nil {
		return nil
	}
	return append([]any(nil), c.binds...)
}

// Columns returns the output column metadata in result order.
func (c *CompiledQuery) Columns() []CompiledColumn {
	if c == nil {
		return nil
	}
	return append([]CompiledColumn(nil), c.columns...)
}

// References returns every authorization reference used at compile time,
// including internally appended stable-sort/join/filter references.
func (c *CompiledQuery) References() []Reference {
	if c == nil {
		return nil
	}
	return append([]Reference(nil), c.references...)
}

// Versions returns the catalog, source and grant versions bound into the
// compiled query for later finalization re-validation.
func (c *CompiledQuery) Versions() (catalog, source, grant int64) {
	if c == nil {
		return 0, 0, 0
	}
	return c.catalogVersion, c.sourceVersion, c.grantVersion
}

// UserID returns the trusted owner user identity bound into the compilation.
func (c *CompiledQuery) UserID() string {
	if c == nil {
		return ""
	}
	return c.userID
}

// Snapshot returns the authority snapshot association retained for later
// finalization: owner user, source domain and positive catalog/source/grant
// versions.
func (c *CompiledQuery) Snapshot() AuthoritySnapshot {
	if c == nil {
		return AuthoritySnapshot{}
	}
	return AuthoritySnapshot{
		UserID:         c.userID,
		SourceID:       c.sourceID,
		CatalogVersion: c.catalogVersion,
		SourceVersion:  c.sourceVersion,
		GrantVersion:   c.grantVersion,
	}
}

// AuthoritySnapshot is the immutable authority association of a compiled
// query, retained for finalizer verification. It contains no SQL or client
// values.
type AuthoritySnapshot struct {
	UserID         string
	SourceID       string
	CatalogVersion int64
	SourceVersion  int64
	GrantVersion   int64
}

// SourceID returns the trusted source domain bound into the compilation.
func (c *CompiledQuery) SourceID() string {
	if c == nil {
		return ""
	}
	return c.sourceID
}

// TableID returns the base logical table ID.
func (c *CompiledQuery) TableID() string {
	if c == nil {
		return ""
	}
	return c.tableID
}

// StableSortKey returns the verified base-table stable sort key columns used
// for deterministic ordering.
func (c *CompiledQuery) StableSortKey() []string {
	if c == nil {
		return nil
	}
	return append([]string(nil), c.stableSortKey...)
}

// ImplicitOrder returns the internally appended supplemental order items.
func (c *CompiledQuery) ImplicitOrder() []OrderItem {
	if c == nil {
		return nil
	}
	return append([]OrderItem(nil), c.implicitOrder...)
}

// RowLimit returns the compiled limit and offset.
func (c *CompiledQuery) RowLimit() (limit, offset int) {
	if c == nil {
		return 0, 0
	}
	return c.limit, c.offset
}

// BindPlaceholderCount returns the number of "?" placeholders and bound
// values; they must always match for a compiled query.
func (c *CompiledQuery) BindPlaceholderCount() (placeholders, binds int) {
	if c == nil {
		return 0, 0
	}
	return strings.Count(c.template, "?"), len(c.binds)
}

// validateCompiledTemplate is a final structural guard ensuring the emitted
// template is a single SELECT without comments, semicolons, ANALYZE or
// forbidden keywords, and that every placeholder has a bound value.
func validateCompiledTemplate(template string, bindCount int) error {
	if !strings.HasPrefix(template, "SELECT ") {
		return fmt.Errorf("invalid template prefix")
	}
	if strings.ContainsAny(template, ";") || strings.Contains(template, "--") ||
		strings.Contains(template, "/*") || strings.Contains(template, "#") {
		return fmt.Errorf("template contains forbidden syntax")
	}
	upper := strings.ToUpper(template)
	for _, word := range []string{
		"ANALYZE", "UNION", "SLEEP", "BENCHMARK", "INTO OUTFILE", "INTO DUMPFILE",
		"FOR UPDATE", "LOCK IN SHARE MODE",
	} {
		if strings.Contains(upper, word) {
			return fmt.Errorf("template contains forbidden keyword")
		}
	}
	if strings.Count(template, "?") != bindCount {
		return fmt.Errorf("placeholder/bind mismatch")
	}
	return nil
}
