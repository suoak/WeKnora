package types

import (
	"errors"
	"reflect"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errWikiNativeReadUnsupported = errors.New("wiki_native_read_shape_unsupported")

type wikiNativeReadKind uint8

const (
	wikiNativeGetID wikiNativeReadKind = iota + 1
	wikiNativeGetSlug
	wikiNativeCount
	wikiNativeFind
)

// Closed parameters only, never an observed SQL/AST signature or query factory
// callback. This recipe is NOT authority and cannot create a final read phase.
type wikiNativeReadRecipe struct {
	kind          wikiNativeReadKind
	tenant        uint64
	kb, id, slug  string
	offset, limit int
}

func (r wikiNativeReadRecipe) valid() bool {
	if r.tenant == 0 || r.kb == "" || len(r.kb) > 36 || !utf8.ValidString(r.kb) {
		return false
	}
	switch r.kind {
	case wikiNativeGetID:
		return r.id != "" && len(r.id) <= 36 && utf8.ValidString(r.id) && r.slug == "" && r.offset == 0 && r.limit == 0
	case wikiNativeGetSlug:
		return r.slug != "" && len(r.slug) <= 255 && utf8.ValidString(r.slug) && r.id == "" && r.offset == 0 && r.limit == 0
	case wikiNativeCount:
		return r.id == "" && r.slug == "" && r.offset == 0 && r.limit == 0
	case wikiNativeFind:
		return r.id == "" && r.slug == "" && r.offset >= 0 && r.offset <= 20000 && r.limit > 0 && r.limit <= 200
	}
	return false
}

func wikiNativeColumn(name string) clause.Column {
	return clause.Column{Table: clause.CurrentTable, Name: name}
}

func (r wikiNativeReadRecipe) where() []clause.Expression {
	conditions := []clause.Expression{
		clause.Eq{Column: wikiNativeColumn("tenant_id"), Value: r.tenant},
		clause.Eq{Column: wikiNativeColumn("knowledge_base_id"), Value: r.kb},
	}
	if r.kind == wikiNativeGetID {
		conditions = append(conditions, clause.Eq{Column: wikiNativeColumn("id"), Value: r.id})
	}
	if r.kind == wikiNativeGetSlug {
		conditions = append(conditions, clause.Eq{Column: wikiNativeColumn("slug"), Value: r.slug})
	}
	return conditions
}

func (r wikiNativeReadRecipe) build(db *gorm.DB) (*gorm.DB, error) {
	if !r.valid() || db == nil {
		return nil, errWikiNativeReadUnsupported
	}
	q := db.Model(&WikiPage{})
	for _, condition := range r.where() {
		q = q.Where(condition)
	}
	if r.kind != wikiNativeCount {
		q = q.Order(clause.OrderByColumn{Column: wikiNativeColumn("id")})
		if r.kind == wikiNativeFind {
			q = q.Limit(r.limit).Offset(r.offset)
		} else {
			q = q.Limit(2) // inspect ambiguity; never select an arbitrary duplicate
		}
	}
	return q, nil
}

func wikiNativeEqualCondition(actual clause.Expression, expected clause.Expression) bool {
	a, ok := actual.(clause.Eq)
	b, expectedOK := expected.(clause.Eq)
	if !ok || !expectedOK {
		return false
	}
	ac, ok := a.Column.(clause.Column)
	bc, expectedOK := b.Column.(clause.Column)
	if !ok || !expectedOK || ac != bc {
		return false
	}
	// Only the fixed primitive parameter types admitted by this recipe.
	// No Valuer/Stringer/opaque pointer normalization or SQL subquery vars.
	switch wanted := b.Value.(type) {
	case string:
		value, ok := a.Value.(string)
		return ok && value == wanted
	case uint64:
		value, ok := a.Value.(uint64)
		return ok && value == wanted
	}
	return false
}

// Called AFTER GORM has executed Scopes and parsed the model, but BEFORE any
// policy/output SQL is built. Membership/physical/source proof is a separate
// mandatory gate; a successful shape comparison never grants visibility.
func (r wikiNativeReadRecipe) matches(stmt *gorm.Statement) error {
	if !r.valid() || stmt == nil || stmt.SQL.Len() != 0 || stmt.SkipHooks || stmt.Unscoped ||
		stmt.Table != "wiki_pages" || stmt.TableExpr != nil || stmt.Schema == nil ||
		stmt.Schema.Table != "wiki_pages" || stmt.Schema.ModelType != reflect.TypeOf(WikiPage{}) ||
		len(stmt.Selects) != 0 || len(stmt.Omits) != 0 || len(stmt.Joins) != 0 || len(stmt.Preloads) != 0 || stmt.Distinct {
		return errWikiNativeReadUnsupported
	}
	model, ok := stmt.Model.(*WikiPage)
	if !ok || model == nil || !reflect.ValueOf(model).Elem().IsZero() {
		return errWikiNativeReadUnsupported
	}
	if r.kind == wikiNativeCount {
		if _, ok := stmt.Dest.(*int64); !ok {
			return errWikiNativeReadUnsupported
		}
	} else if _, ok := stmt.Dest.(*[]*WikiPage); !ok {
		return errWikiNativeReadUnsupported
	}
	for name := range stmt.Clauses {
		if name != "WHERE" && name != "SELECT" && name != "ORDER BY" && name != "LIMIT" {
			return errWikiNativeReadUnsupported
		}
	}
	where, ok := stmt.Clauses["WHERE"].Expression.(clause.Where)
	expected := r.where()
	if !ok || len(where.Exprs) != len(expected) {
		return errWikiNativeReadUnsupported
	}
	for i, condition := range expected {
		if !wikiNativeEqualCondition(where.Exprs[i], condition) {
			return errWikiNativeReadUnsupported
		}
	}
	if r.kind == wikiNativeCount {
		// Pinned GORM Count adds Select{Expression: Expr{"count(*)"}},
		// whose MergeClause stores the Expr DIRECTLY in Clause.Expression.
		// Accept only that exact constant expression, not arbitrary SELECTs.
		expression, ok := stmt.Clauses["SELECT"].Expression.(clause.Expr)
		_, ordered := stmt.Clauses["ORDER BY"]
		_, limited := stmt.Clauses["LIMIT"]
		if !ok || expression.SQL != "count(*)" || len(expression.Vars) != 0 || expression.WithoutParentheses || ordered || limited {
			return errWikiNativeReadUnsupported
		}
		return nil
	}
	if _, present := stmt.Clauses["SELECT"]; present {
		return errWikiNativeReadUnsupported
	}
	order, ok := stmt.Clauses["ORDER BY"].Expression.(clause.OrderBy)
	if !ok || order.Expression != nil || len(order.Columns) != 1 ||
		order.Columns[0] != (clause.OrderByColumn{Column: wikiNativeColumn("id")}) {
		return errWikiNativeReadUnsupported
	}
	limit, ok := stmt.Clauses["LIMIT"].Expression.(clause.Limit)
	wanted, offset := 2, 0
	if r.kind == wikiNativeFind {
		wanted, offset = r.limit, r.offset
	}
	if !ok || limit.Limit == nil || *limit.Limit != wanted || limit.Offset != offset {
		return errWikiNativeReadUnsupported
	}
	return nil
}
