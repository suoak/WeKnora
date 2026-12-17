package access_test

import (
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/service"
	"github.com/stretchr/testify/require"
)

// Delegates to real SQLite; empty idle pool makes Connect observable, separate
// from the Query callback counters. No production driver-injection capability.
func TestNativeWikiN1SameConfigProfileRefusalBeforeAcquisition(t *testing.T) {
	for _, mode := range []string{"control", "prepare", "dry_run", "query_fields", "skip_hooks", "enabled_policy", "nil_policy", "inventory"} {
		t.Run(mode, func(t *testing.T) {
			b := &n1DriverBarrier{}
			f, pool := n1BarrierFixture(t, b)
			pool.SetMaxIdleConns(0)
			require.Zero(t, pool.Stats().Idle)
			config := f.db.Config
			switch mode {
			case "prepare":
				f.db.Config.PrepareStmt = true
			case "dry_run":
				f.db.Config.DryRun = true
			case "query_fields":
				f.db.Config.QueryFields = true
			case "skip_hooks":
				f.db.Statement.SkipHooks = true
			case "enabled_policy":
				_, err := service.ConfigureKnowledgeDocumentReads(f.documents, service.NewDocumentReadPolicy(true, nil))
				require.NoError(t, err)
			case "nil_policy":
				_, err := service.ConfigureKnowledgeDocumentReads(f.documents, nil)
				require.NoError(t, err)
			case "inventory":
				f.db.Plugins["knowhub.private_kb_guard"] = f.db.Plugins["knowhub.asset_lifecycle_read"]
			}
			b.counts.connects.Store(0)
			b.counts.begins.Store(0)
			require.Same(t, config, f.db.Config)
			h, err := access.NewNativeWikiN1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
			if mode == "control" {
				require.NoError(t, err)
				t.Cleanup(func() { _ = h.Abort(nil) })
				require.Positive(t, b.counts.connects.Load(), "positive counter detects real acquisition")
				require.EqualValues(t, 1, b.counts.begins.Load())
				require.NoError(t, h.Check())
				require.NoError(t, h.Complete())
				require.EqualValues(t, 1, b.counts.commits.Load())
			} else {
				require.Error(t, err)
				require.Nil(t, h)
				require.Zero(t, b.counts.connects.Load())
				require.Zero(t, b.counts.begins.Load())
				require.Zero(t, b.counts.commits.Load())
				require.Zero(t, b.counts.rollbacks.Load())
			}
			require.Zero(t, pool.Stats().InUse)
		})
	}
}
