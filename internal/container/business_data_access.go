package container

import (
	"github.com/Tencent/WeKnora/internal/businessdata"
	"github.com/Tencent/WeKnora/internal/handler"
)

func provideBusinessDataAccessHandler(runtime *BusinessDataRuntime) *handler.BusinessDataAccessHandler {
	if runtime == nil || !runtime.Enabled() || runtime.Assembly.Pools == nil {
		return handler.NewBusinessDataAccessHandler(nil)
	}
	return handler.NewBusinessDataAccessHandler(businessdata.NewPGAdminAccess(runtime.Assembly.Pools))
}
