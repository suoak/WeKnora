package router

import (
	"context"

	"github.com/Tencent/WeKnora/internal/feishusynccontrol"
)

func (a *asynqTaskInspector) LiveSyncTasks(ctx context.Context) (map[string]bool, error) {
	probe := feishusynccontrol.SyncQueueProbe{Client: a.redis, Inspector: a.inspector}
	return probe.LiveSyncTasks(ctx)
}
