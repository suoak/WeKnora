package types

import (
	"database/sql"
	"errors"

	"gorm.io/gorm"
)

// Fixed internal single-row readers must not dereference GORM Row(), which
// can be nil when a callback fails before database/sql constructs the Row.
// Preserve dependency/cancellation errors and reject unexpected multiplicity.
func wikiMetadataScanRow(db *gorm.DB, query string, arguments []any, values ...any) (readErr error) {
	if db == nil || db.Statement == nil || db.Statement.Context == nil {
		return errors.New("invalid Wiki metadata row execution context")
	}
	if err := db.Statement.Context.Err(); err != nil {
		return err
	}
	rows, err := db.Session(&gorm.Session{NewDB: true}).Raw(query, arguments...).Rows()
	if err != nil {
		return err
	}
	if rows == nil {
		return errors.New("Wiki metadata row dependency unavailable")
	}
	defer func() { readErr = errors.Join(readErr, rows.Close()) }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return sql.ErrNoRows
	}
	if err := rows.Scan(values...); err != nil {
		return err
	}
	if rows.Next() {
		return ErrAssetNotVisible
	}
	return rows.Err()
}
