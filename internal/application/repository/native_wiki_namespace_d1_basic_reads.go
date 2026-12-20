package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Tencent/WeKnora/internal/types"
	"gorm.io/gorm"
)

// Closed literal manifests for the four basic D1 repository reads. They are
// fixed contract projections, never derived from runtime schema reflection,
// caller input, a policy-free DTO, or a wildcard SELECT *.
var (
	d1BasicUserColumns = [...]string{
		"id", "username", "email", "password_hash", "avatar", "tenant_id",
		"is_active", "can_access_all_tenants", "is_system_admin", "preferences",
		"created_at", "updated_at", "deleted_at",
	}
	d1BasicMemberColumns = [...]string{
		"id", "user_id", "tenant_id", "role", "status", "invited_by",
		"joined_at", "created_at", "updated_at", "deleted_at",
	}
	d1BasicTenantColumns = [...]string{
		"id", "name", "description", "status", "retriever_engines", "business",
		"storage_quota", "storage_used", "context_config", "web_search_config",
		"parser_engine_config", "credentials", "storage_engine_config",
		"default_storage_backend_id", "chat_history_config", "retrieval_config",
		"memory_config", "default_settings", "api_principal_config",
		"created_at", "updated_at", "deleted_at",
	}
)

const (
	d1BasicListFrontier = 4096
	d1BasicListLimit    = d1BasicListFrontier + 1
)

var (
	d1BasicUserSelectSQL   = d1BasicSelectManifest("users", d1BasicUserColumns[:])
	d1BasicUserSizeSQL     = d1BasicSizeManifest("users", d1BasicUserColumns[:])
	d1BasicUserBadSQL      = d1BasicBadTypeManifest("users", d1BasicUserColumns[:])
	d1BasicMemberSelectSQL = d1BasicSelectManifest("tenant_members", d1BasicMemberColumns[:])
	d1BasicMemberSizeSQL   = d1BasicSizeManifest("tenant_members", d1BasicMemberColumns[:])
	d1BasicMemberBadSQL    = d1BasicBadTypeManifest("tenant_members", d1BasicMemberColumns[:])
	d1BasicTenantSelectSQL = d1BasicSelectManifest("tenants", d1BasicTenantColumns[:])
	d1BasicTenantSizeSQL   = d1BasicSizeManifest("tenants", d1BasicTenantColumns[:])
	d1BasicTenantBadSQL    = d1BasicBadTypeManifest("tenants", d1BasicTenantColumns[:])
)

const (
	d1BasicUserPredicateSQL       = "users.id=? AND users.deleted_at IS NULL"
	d1BasicUserFirstTailSQL       = " ORDER BY users.id ASC LIMIT 1"
	d1BasicMemberGetPredicateSQL  = "tenant_members.user_id=? AND tenant_members.tenant_id=? AND tenant_members.deleted_at IS NULL"
	d1BasicMemberGetFirstTailSQL  = " ORDER BY tenant_members.id ASC LIMIT 1"
	d1BasicMemberListPredicateSQL = "tenant_members.user_id=? AND tenant_members.deleted_at IS NULL"
	d1BasicMemberListTailSQL      = " LIMIT 4097"
)

var (
	d1BasicUserHeaderSQL = d1BasicHeaderSQL(
		d1BasicUserSizeSQL, d1BasicUserBadSQL, "users", d1BasicUserPredicateSQL, d1BasicUserFirstTailSQL,
	)
	d1BasicUserZeroFenceSQL = d1BasicZeroFenceSQL("users", d1BasicUserPredicateSQL, d1BasicUserFirstTailSQL)
	d1BasicUserGateSQL      = d1BasicWholeGateSQL(
		d1BasicUserSizeSQL, d1BasicUserBadSQL, "users", d1BasicUserPredicateSQL, d1BasicUserFirstTailSQL,
	)

	d1BasicMemberGetHeaderSQL = d1BasicHeaderSQL(
		d1BasicMemberSizeSQL, d1BasicMemberBadSQL, "tenant_members", d1BasicMemberGetPredicateSQL, d1BasicMemberGetFirstTailSQL,
	)
	d1BasicMemberGetZeroFenceSQL = d1BasicZeroFenceSQL(
		"tenant_members", d1BasicMemberGetPredicateSQL, d1BasicMemberGetFirstTailSQL,
	)
	d1BasicMemberGetGateSQL = d1BasicWholeGateSQL(
		d1BasicMemberSizeSQL, d1BasicMemberBadSQL, "tenant_members", d1BasicMemberGetPredicateSQL, d1BasicMemberGetFirstTailSQL,
	)

	d1BasicMemberListHeaderSQL = d1BasicHeaderSQL(
		d1BasicMemberSizeSQL, d1BasicMemberBadSQL, "tenant_members", d1BasicMemberListPredicateSQL, d1BasicMemberListTailSQL,
	)
	d1BasicMemberListZeroFenceSQL = d1BasicZeroFenceSQL(
		"tenant_members", d1BasicMemberListPredicateSQL, d1BasicMemberListTailSQL,
	)
	d1BasicMemberListGateSQL = d1BasicWholeGateSQL(
		d1BasicMemberSizeSQL, d1BasicMemberBadSQL, "tenant_members", d1BasicMemberListPredicateSQL, d1BasicMemberListTailSQL,
	)
)

func d1BasicSelectManifest(table string, columns []string) string {
	parts := make([]string, len(columns))
	for i, column := range columns {
		parts[i] = table + "." + column + " AS " + column
	}
	return strings.Join(parts, ",")
}

func d1BasicSizeManifest(table string, columns []string) string {
	parts := make([]string, len(columns))
	for i, column := range columns {
		parts[i] = "COALESCE(octet_length(" + table + "." + column + "),0)"
	}
	return strings.Join(parts, "+")
}

func d1BasicBadTypeManifest(table string, columns []string) string {
	parts := make([]string, len(columns))
	for i, column := range columns {
		parts[i] = "CASE typeof(" + table + "." + column +
			") WHEN 'null' THEN 0 WHEN 'integer' THEN 0 WHEN 'real' THEN 0 WHEN 'text' THEN 0 WHEN 'blob' THEN 0 ELSE 1 END"
	}
	return strings.Join(parts, "+")
}

func d1BasicHeaderSQL(sizeSQL, badSQL, table, predicateSQL, relationTail string) string {
	return "SELECT COUNT(*),COALESCE(MAX(h.n),0),COALESCE(SUM(h.n),0),COALESCE(SUM(h.bad),0) FROM (SELECT " +
		sizeSQL + " AS n," + badSQL + " AS bad FROM " + table + " WHERE " + predicateSQL + relationTail + ") h"
}

func d1BasicZeroFenceSQL(table, predicateSQL, relationTail string) string {
	return "SELECT COUNT(*) FROM (SELECT 1 FROM " + table + " WHERE " + predicateSQL + relationTail + ") z"
}

func d1BasicWholeGateSQL(sizeSQL, badSQL, table, predicateSQL, relationTail string) string {
	return "EXISTS (SELECT 1 FROM (SELECT COUNT(*) AS c,COALESCE(MAX(h.n),0) AS mx," +
		"COALESCE(SUM(h.n),0) AS total,COALESCE(SUM(h.bad),0) AS bad FROM (SELECT " +
		sizeSQL + " AS n," + badSQL + " AS bad FROM " + table + " WHERE " + predicateSQL + relationTail +
		") h) g WHERE g.c=? AND g.mx=? AND g.total=? AND g.bad=0 AND g.mx<=?)"
}

func d1BasicMeasureHeader(
	db *gorm.DB,
	ctx context.Context,
	kind types.NativeWikiNamespaceD1Kind,
	query string,
	args []any,
) (header types.NativeWikiNamespaceD1Header, readErr error) {
	header.Kind = kind
	if db == nil || db.Config == nil || db.Statement == nil || ctx == nil {
		return header, types.ErrNativeWikiNamespaceD1
	}
	if db.Error != nil {
		return header, db.Error
	}
	if err := ctx.Err(); err != nil {
		return header, err
	}
	work := db.Session(&gorm.Session{NewDB: true, Context: ctx})
	rows, err := work.Raw(query, args...).Rows()
	if err != nil {
		return header, err
	}
	if rows == nil {
		return header, fmt.Errorf("%w: header rows unavailable", types.ErrNativeWikiNamespaceD1)
	}
	defer func() {
		closeErr := rows.Close()
		rowErr := rows.Err()
		if closeErr != nil || rowErr != nil {
			readErr = errors.Join(readErr, closeErr, rowErr)
		}
	}()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return header, err
		}
		return header, fmt.Errorf("%w: header aggregate row missing", types.ErrNativeWikiNamespaceD1)
	}
	var count, maxRow, total, bad int64
	if err := rows.Scan(&count, &maxRow, &total, &bad); err != nil {
		return header, err
	}
	if count < 0 || maxRow < 0 || total < 0 || bad < 0 {
		return header, fmt.Errorf("%w: negative header aggregate", types.ErrNativeWikiNamespaceD1)
	}
	header.Count = uint64(count)
	header.MaxRowBytes = uint64(maxRow)
	header.TotalBytes = uint64(total)
	header.BadTypes = uint64(bad)
	if rows.Next() {
		return header, fmt.Errorf("%w: ambiguous header aggregate rows", types.ErrNativeWikiNamespaceD1)
	}
	if err := rows.Err(); err != nil {
		return header, err
	}
	return header, nil
}

func d1BasicMeasureZeroFence(
	db *gorm.DB,
	ctx context.Context,
	kind types.NativeWikiNamespaceD1Kind,
	query string,
	args []any,
) (header types.NativeWikiNamespaceD1Header, readErr error) {
	header.Kind = kind
	if db == nil || db.Config == nil || db.Statement == nil || ctx == nil {
		return header, types.ErrNativeWikiNamespaceD1
	}
	if db.Error != nil {
		return header, db.Error
	}
	if err := ctx.Err(); err != nil {
		return header, err
	}
	work := db.Session(&gorm.Session{NewDB: true, Context: ctx})
	rows, err := work.Raw(query, args...).Rows()
	if err != nil {
		return header, err
	}
	if rows == nil {
		return header, fmt.Errorf("%w: zero-fence rows unavailable", types.ErrNativeWikiNamespaceD1)
	}
	defer func() {
		closeErr := rows.Close()
		rowErr := rows.Err()
		if closeErr != nil || rowErr != nil {
			readErr = errors.Join(readErr, closeErr, rowErr)
		}
	}()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return header, err
		}
		return header, fmt.Errorf("%w: zero-fence row missing", types.ErrNativeWikiNamespaceD1)
	}
	var scalar int64
	if err := rows.Scan(&scalar); err != nil {
		return header, err
	}
	if scalar < 0 {
		return header, fmt.Errorf("%w: negative zero-fence scalar", types.ErrNativeWikiNamespaceD1)
	}
	header.Count = uint64(scalar)
	if rows.Next() {
		return header, fmt.Errorf("%w: ambiguous zero-fence rows", types.ErrNativeWikiNamespaceD1)
	}
	if err := rows.Err(); err != nil {
		return header, err
	}
	return header, nil
}

func d1BasicHeader(
	db *gorm.DB,
	ctx context.Context,
	terminal types.NativeWikiNamespaceD1Terminal,
	kind types.NativeWikiNamespaceD1Kind,
	query string,
	args []any,
) (types.NativeWikiNamespaceD1Predicate, types.NativeWikiNamespaceD1Header, error) {
	var zeroHeader types.NativeWikiNamespaceD1Header
	if terminal == nil {
		return types.NativeWikiNamespaceD1Predicate{}, zeroHeader, types.ErrNativeWikiNamespaceD1
	}
	if err := terminal.HeaderBegin(); err != nil {
		return types.NativeWikiNamespaceD1Predicate{}, zeroHeader, err
	}
	raw, cause := d1BasicMeasureHeader(db, ctx, kind, query, args)
	pred, doneErr := terminal.HeaderDone(raw, cause)
	if doneErr != nil {
		return types.NativeWikiNamespaceD1Predicate{}, raw, errors.Join(cause, doneErr)
	}
	if cause != nil {
		return types.NativeWikiNamespaceD1Predicate{}, raw, cause
	}
	return pred, raw, nil
}

func d1BasicZeroFence(
	db *gorm.DB,
	ctx context.Context,
	terminal types.NativeWikiNamespaceD1Terminal,
	kind types.NativeWikiNamespaceD1Kind,
	query string,
	args []any,
) (types.NativeWikiNamespaceD1Predicate, types.NativeWikiNamespaceD1Header, error) {
	var zeroHeader types.NativeWikiNamespaceD1Header
	if terminal == nil {
		return types.NativeWikiNamespaceD1Predicate{}, zeroHeader, types.ErrNativeWikiNamespaceD1
	}
	if err := terminal.HeaderBegin(); err != nil {
		return types.NativeWikiNamespaceD1Predicate{}, zeroHeader, err
	}
	raw, cause := d1BasicMeasureZeroFence(db, ctx, kind, query, args)
	if raw.Count != 0 {
		cause = errors.Join(cause, fmt.Errorf("%w: zero-fence observed %d rows", types.ErrNativeWikiNamespaceD1, raw.Count))
	}
	pred, doneErr := terminal.HeaderDone(raw, cause)
	if doneErr != nil {
		return types.NativeWikiNamespaceD1Predicate{}, raw, errors.Join(cause, doneErr)
	}
	if cause != nil {
		return types.NativeWikiNamespaceD1Predicate{}, raw, cause
	}
	if raw.Count != 0 {
		cause := fmt.Errorf(
			"%w: zero-fence observed %d rows", types.ErrNativeWikiNamespaceD1, raw.Count,
		)
		return types.NativeWikiNamespaceD1Predicate{}, raw, errors.Join(cause, terminal.MaterialDone(cause))
	}
	return pred, raw, nil
}

func d1BasicTenantPredicate(count int) string {
	parts := make([]string, count)
	for i := range parts {
		parts[i] = "?"
	}
	return "tenants.id IN (" + strings.Join(parts, ",") + ") AND tenants.deleted_at IS NULL"
}

func d1BasicTenantArgs(ids []uint64) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}

func d1BasicTenantHeaderSQL(predicateSQL string) string {
	return d1BasicHeaderSQL(
		d1BasicTenantSizeSQL, d1BasicTenantBadSQL, "tenants", predicateSQL, d1BasicMemberListTailSQL,
	)
}

func d1BasicTenantZeroFenceSQL(predicateSQL string) string {
	return d1BasicZeroFenceSQL("tenants", predicateSQL, d1BasicMemberListTailSQL)
}

func d1BasicTenantGateSQL(predicateSQL string) string {
	return d1BasicWholeGateSQL(
		d1BasicTenantSizeSQL, d1BasicTenantBadSQL, "tenants", predicateSQL, d1BasicMemberListTailSQL,
	)
}

// readD1UserByID is the D1 transport implementation of GetUserByID. It
// preserves the original First/LIMIT1/order/not-found behavior and returns the
// untouched model pointer so outer serializers observe the ordinary shape.
func readD1UserByID(db *gorm.DB, ctx context.Context, id string) (*types.User, error) {
	terminal, err := types.CheckNativeWikiNamespaceD1RepositoryRead(db, ctx, types.NativeWikiNamespaceD1User)
	if err != nil {
		return nil, err
	}
	pred, raw, err := d1BasicHeader(
		db, ctx, terminal, types.NativeWikiNamespaceD1User, d1BasicUserHeaderSQL, []any{id},
	)
	if err != nil {
		return nil, err
	}
	if raw.Count == 0 {
		pred, _, err = d1BasicZeroFence(
			db, ctx, terminal, types.NativeWikiNamespaceD1User, d1BasicUserZeroFenceSQL, []any{id},
		)
		if err != nil {
			return nil, err
		}
	}
	if err := terminal.MaterialBegin(pred); err != nil {
		return nil, err
	}
	work := db.Session(&gorm.Session{NewDB: true, Context: ctx})
	var user types.User
	fetchErr := work.Model(&types.User{}).Unscoped().
		Select(d1BasicUserSelectSQL).
		Where(d1BasicUserPredicateSQL, id).
		Where(d1BasicUserGateSQL, id, raw.Count, raw.MaxRowBytes, raw.TotalBytes, pred.RowLimit).
		First(&user).Error

	if fetchErr == nil {
		if raw.Count == 0 {
			cause := fmt.Errorf("%w: accepted Count 0 but First material returned a row", types.ErrNativeWikiNamespaceD1)
			doneErr := terminal.MaterialDone(cause)
			return nil, errors.Join(cause, doneErr)
		}
		if doneErr := terminal.MaterialDone(nil); doneErr != nil {
			return nil, doneErr
		}
		return &user, nil
	}
	if raw.Count == 0 && fetchErr == gorm.ErrRecordNotFound {
		if doneErr := terminal.MaterialDone(fetchErr); doneErr != nil {
			return nil, errors.Join(fetchErr, doneErr)
		}
		return nil, ErrUserNotFound
	}
	cause := fetchErr
	if raw.Count > 0 && errors.Is(fetchErr, gorm.ErrRecordNotFound) {
		cause = errors.Join(
			fmt.Errorf("%w: accepted Count %d but First material returned no row", types.ErrNativeWikiNamespaceD1, raw.Count),
			fetchErr,
		)
	}
	doneErr := terminal.MaterialDone(cause)
	return nil, errors.Join(cause, doneErr)
}

// readD1Member is the D1 transport implementation of TenantMember Get. Missing
// rows keep the original (nil, nil) mapping; material or lifecycle failures
// suppress the result and preserve every cause.
func readD1Member(db *gorm.DB, ctx context.Context, user string, tenant uint64) (*types.TenantMember, error) {
	terminal, err := types.CheckNativeWikiNamespaceD1RepositoryRead(db, ctx, types.NativeWikiNamespaceD1MemberGet)
	if err != nil {
		return nil, err
	}
	args := []any{user, tenant}
	pred, raw, err := d1BasicHeader(
		db, ctx, terminal, types.NativeWikiNamespaceD1MemberGet, d1BasicMemberGetHeaderSQL, args,
	)
	if err != nil {
		return nil, err
	}
	if raw.Count == 0 {
		pred, _, err = d1BasicZeroFence(
			db, ctx, terminal, types.NativeWikiNamespaceD1MemberGet, d1BasicMemberGetZeroFenceSQL, args,
		)
		if err != nil {
			return nil, err
		}
	}
	if err := terminal.MaterialBegin(pred); err != nil {
		return nil, err
	}
	work := db.Session(&gorm.Session{NewDB: true, Context: ctx})
	var member types.TenantMember
	fetchErr := work.Model(&types.TenantMember{}).Unscoped().
		Select(d1BasicMemberSelectSQL).
		Where(d1BasicMemberGetPredicateSQL, user, tenant).
		Where(d1BasicMemberGetGateSQL, user, tenant, raw.Count, raw.MaxRowBytes, raw.TotalBytes, pred.RowLimit).
		First(&member).Error

	if fetchErr == nil {
		if raw.Count == 0 {
			cause := fmt.Errorf("%w: accepted Count 0 but First material returned a row", types.ErrNativeWikiNamespaceD1)
			doneErr := terminal.MaterialDone(cause)
			return nil, errors.Join(cause, doneErr)
		}
		if doneErr := terminal.MaterialDone(nil); doneErr != nil {
			return nil, doneErr
		}
		return &member, nil
	}
	if raw.Count == 0 && fetchErr == gorm.ErrRecordNotFound {
		if doneErr := terminal.MaterialDone(fetchErr); doneErr != nil {
			return nil, errors.Join(fetchErr, doneErr)
		}
		return nil, nil
	}
	cause := fetchErr
	if raw.Count > 0 && errors.Is(fetchErr, gorm.ErrRecordNotFound) {
		cause = errors.Join(
			fmt.Errorf("%w: accepted Count %d but First material returned no row", types.ErrNativeWikiNamespaceD1, raw.Count),
			fetchErr,
		)
	}
	doneErr := terminal.MaterialDone(cause)
	return nil, errors.Join(cause, doneErr)
}

// readD1MembersByUser is the D1 transport implementation of the complete
// membership list. It never filters status, never truncates, and retains the
// original joined_at ASC,id ASC material order.
func readD1MembersByUser(db *gorm.DB, ctx context.Context, user string) ([]*types.TenantMember, error) {
	terminal, err := types.CheckNativeWikiNamespaceD1RepositoryRead(db, ctx, types.NativeWikiNamespaceD1MemberList)
	if err != nil {
		return nil, err
	}
	args := []any{user}
	pred, raw, err := d1BasicHeader(
		db, ctx, terminal, types.NativeWikiNamespaceD1MemberList, d1BasicMemberListHeaderSQL, args,
	)
	if err != nil {
		return nil, err
	}
	if raw.Count == 0 {
		pred, _, err = d1BasicZeroFence(
			db, ctx, terminal, types.NativeWikiNamespaceD1MemberList, d1BasicMemberListZeroFenceSQL, args,
		)
		if err != nil {
			return nil, err
		}
	}
	if err := terminal.MaterialBegin(pred); err != nil {
		return nil, err
	}
	work := db.Session(&gorm.Session{NewDB: true, Context: ctx})
	var members []*types.TenantMember
	fetchErr := work.Model(&types.TenantMember{}).Unscoped().
		Select(d1BasicMemberSelectSQL).
		Where(d1BasicMemberListPredicateSQL, user).
		Where(d1BasicMemberListGateSQL, user, raw.Count, raw.MaxRowBytes, raw.TotalBytes, pred.RowLimit).
		Order("joined_at ASC, id ASC").
		Limit(d1BasicListLimit).
		Find(&members).Error

	if fetchErr != nil {
		doneErr := terminal.MaterialDone(fetchErr)
		return nil, errors.Join(fetchErr, doneErr)
	}
	if uint64(len(members)) != raw.Count {
		cause := fmt.Errorf(
			"%w: accepted Count %d but material returned %d rows",
			types.ErrNativeWikiNamespaceD1, raw.Count, len(members),
		)
		if raw.Count == 0 {
			// A Count0 Find is valid empty success only when the material
			// relation actually returns zero rows. Keep the drift explicit so
			// a nonempty result can never be reported as empty success.
			cause = fmt.Errorf(
				"%w: accepted Count 0 but material returned %d rows",
				types.ErrNativeWikiNamespaceD1, len(members),
			)
		}
		doneErr := terminal.MaterialDone(cause)
		return nil, errors.Join(cause, doneErr)
	}
	if doneErr := terminal.MaterialDone(nil); doneErr != nil {
		return nil, doneErr
	}
	return members, nil
}

// readD1TenantsByIDs is the D1 transport implementation of GetTenantsByIDs.
// Empty input retains the original zero-data-SQL non-nil empty map; non-empty
// input retains duplicate/missing ID map semantics.
func readD1TenantsByIDs(db *gorm.DB, ctx context.Context, ids []uint64) (map[uint64]*types.Tenant, error) {
	terminal, err := types.CheckNativeWikiNamespaceD1RepositoryRead(db, ctx, types.NativeWikiNamespaceD1Tenants)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return map[uint64]*types.Tenant{}, nil
	}
	predicate := d1BasicTenantPredicate(len(ids))
	args := d1BasicTenantArgs(ids)
	headerSQL := d1BasicTenantHeaderSQL(predicate)
	zeroFenceSQL := d1BasicTenantZeroFenceSQL(predicate)
	gateSQL := d1BasicTenantGateSQL(predicate)

	pred, raw, err := d1BasicHeader(db, ctx, terminal, types.NativeWikiNamespaceD1Tenants, headerSQL, args)
	if err != nil {
		return nil, err
	}
	if raw.Count == 0 {
		pred, _, err = d1BasicZeroFence(db, ctx, terminal, types.NativeWikiNamespaceD1Tenants, zeroFenceSQL, args)
		if err != nil {
			return nil, err
		}
	}
	if err := terminal.MaterialBegin(pred); err != nil {
		return nil, err
	}
	work := db.Session(&gorm.Session{NewDB: true, Context: ctx})
	var tenants []*types.Tenant
	gateArgs := make([]any, 0, len(args)+4)
	gateArgs = append(gateArgs, args...)
	gateArgs = append(gateArgs, raw.Count, raw.MaxRowBytes, raw.TotalBytes, pred.RowLimit)
	fetchErr := work.Model(&types.Tenant{}).Unscoped().
		Select(d1BasicTenantSelectSQL).
		Where(predicate, args...).
		Where(gateSQL, gateArgs...).
		Limit(d1BasicListLimit).
		Find(&tenants).Error

	if fetchErr != nil {
		doneErr := terminal.MaterialDone(fetchErr)
		return nil, errors.Join(fetchErr, doneErr)
	}
	if uint64(len(tenants)) != raw.Count {
		cause := fmt.Errorf(
			"%w: accepted Count %d but material returned %d rows",
			types.ErrNativeWikiNamespaceD1, raw.Count, len(tenants),
		)
		if raw.Count == 0 {
			cause = fmt.Errorf(
				"%w: accepted Count 0 but material returned %d rows",
				types.ErrNativeWikiNamespaceD1, len(tenants),
			)
		}
		doneErr := terminal.MaterialDone(cause)
		return nil, errors.Join(cause, doneErr)
	}
	if doneErr := terminal.MaterialDone(nil); doneErr != nil {
		return nil, doneErr
	}
	out := make(map[uint64]*types.Tenant, len(tenants))
	for _, tenant := range tenants {
		if tenant != nil {
			out[tenant.ID] = tenant
		}
	}
	return out, nil
}
