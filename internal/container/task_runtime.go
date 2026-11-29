package container

import (
	"github.com/Tencent/WeKnora/internal/router"
	"github.com/Tencent/WeKnora/internal/runtime/taskruntime"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"go.uber.org/dig"
)

// BuildContainerForRole refuses unsupported full process graphs before startup.
// The default entry remains BuildContainer (all); no environment switch is added.
func BuildContainerForRole(c *dig.Container, role taskruntime.ApplicationRole) (*dig.Container, error) {
	if err := taskruntime.CheckApplicationRole(role); err != nil {
		return nil, err
	}
	return BuildContainer(c), nil
}

func registerTaskRuntimeProviders(c *dig.Container, assembly taskruntime.Assembly) error {
	return assembly.Register(taskruntime.Wiring{
		ProvideRedisClient: func() error {
			return c.Provide(router.NewAsyncqClient, dig.As(new(interfaces.TaskEnqueuer)))
		},
		ProvideConsumerServers: func() error {
			for _, row := range []struct {
				constructor any
				name        string
			}{
				{router.NewCoreAsynqServer, "coreAsynqServer"},
				{router.NewPostProcessAsynqServer, "postProcessAsynqServer"},
				{router.NewEnrichmentAsynqServer, "enrichmentAsynqServer"},
				{router.NewMaintenanceAsynqServer, "maintenanceAsynqServer"},
				{router.NewGeneralSyncAsynqServer, "generalSyncAsynqServer"},
				{router.NewSharedAsynqServer, "sharedAsynqServer"},
				{router.NewWikiAsynqServer, "wikiAsynqServer"},
			} {
				if err := c.Provide(row.constructor, dig.Name(row.name)); err != nil {
					return err
				}
			}
			return nil
		},
		ProvideRedisInspectors: func() error {
			if err := c.Provide(router.NewAsynqInspector); err != nil {
				return err
			}
			return c.Provide(router.NewAsynqTaskInspector)
		},
		InstallRedisLimiter: func() error { return c.Invoke(registerModelConcurrencyLimiter) },
		ProvideInlineExecutor: func() error {
			executor := router.NewSyncTaskExecutor()
			if err := c.Provide(func() interfaces.TaskEnqueuer { return executor }); err != nil {
				return err
			}
			if err := c.Provide(func() *router.SyncTaskExecutor { return executor }); err != nil {
				return err
			}
			return c.Provide(router.NewNoopTaskInspector)
		},
		InstallInlineLimiter: func() error { return c.Invoke(registerLiteModelConcurrencyLimiter) },
	})
}

func activateTaskRuntime(c *dig.Container, assembly taskruntime.Assembly) error {
	return assembly.Start(taskruntime.Wiring{
		StartRedisConsumers:     func() error { return c.Invoke(router.RunAsynqServer) },
		RegisterInlineConsumers: func() error { return c.Invoke(router.RegisterSyncHandlers) },
	})
}
