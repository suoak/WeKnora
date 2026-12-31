package access

import (
	"context"
	"database/sql"

	"github.com/Tencent/WeKnora/internal/event"
	"gorm.io/gorm"
)

// ObserveStreamProofQuery observes only a server publication's ordinary First
// query on a private GORM session. SQL, callbacks, logger and authorization are
// unchanged. Native profiles retain their exact pool and their own observer.
// Unsupported pools are left intact and cannot manufacture read provenance.
func ObserveStreamProofQuery(query *gorm.DB) *gorm.DB {
	if query == nil || query.Statement == nil {
		return query
	}
	ctx := query.Statement.Context
	if ctx == nil || !event.HasPublicationFrame(ctx) || ctx.Value(nativeA0FrameKey{}) != nil {
		return query
	}
	switch query.Statement.ConnPool.(type) {
	case *sql.DB:
	default:
		return query
	}
	observed := query.Session(&gorm.Session{Initialized: true})
	pool := &streamProofQueryPool{ConnPool: observed.Statement.ConnPool}
	observed.Config.ConnPool, observed.Statement.ConnPool = pool, pool
	return observed
}

type streamProofQueryPool struct{ gorm.ConnPool }

func (p *streamProofQueryPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	rows, err := p.ConnPool.QueryContext(ctx, query, args...)
	return rows, ObserveStreamProofReadErrorContext(ctx, err)
}

// GetDBConn preserves GORM's ordinary DB accessor without changing ownership.
func (p *streamProofQueryPool) GetDBConn() (*sql.DB, error) {
	if db, ok := p.ConnPool.(*sql.DB); ok {
		return db, nil
	}
	return nil, gorm.ErrInvalidDB
}
