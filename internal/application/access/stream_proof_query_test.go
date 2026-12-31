package access

import (
	"context"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/event"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestStreamProofQueryPreservesSuccessfulSQLAndRootConfiguration(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	require.NoError(t, db.Exec("CREATE TABLE proof_records (id TEXT PRIMARY KEY, value TEXT)").Error)
	require.NoError(t, db.Exec("INSERT INTO proof_records VALUES ('kept', 'same value')").Error)
	parent := context.Background()
	phase, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	frame, done := event.PublicationContext(phase, parent)
	defer done()
	query := db.WithContext(frame).Table("proof_records").Where("id = ?", "kept")
	observed := ObserveStreamProofQuery(query)
	require.NotSame(t, query, observed)
	require.Same(t, pool, db.Config.ConnPool)
	require.Same(t, pool, query.Statement.ConnPool)
	require.Equal(t, query.Logger, observed.Logger)
	require.Same(t, frame, observed.Statement.Context)
	actualDB, err := observed.DB()
	require.NoError(t, err)
	require.Same(t, pool, actualDB)
	var row struct{ ID, Value string }
	require.NoError(t, observed.First(&row).Error)
	require.Equal(t, "kept", row.ID)
	require.Equal(t, "same value", row.Value)
	ordinary := db.WithContext(parent)
	require.Same(t, ordinary, ObserveStreamProofQuery(ordinary))
	native := db.WithContext(context.WithValue(frame, nativeA0FrameKey{}, &nativeA0Identity{}))
	require.Same(t, native, ObserveStreamProofQuery(native), "native pool identity remains untouched")
}
