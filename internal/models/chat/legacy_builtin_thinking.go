package chat

import (
	"strings"

	"github.com/Tencent/WeKnora/internal/models"
	"github.com/Tencent/WeKnora/internal/models/api"
	modelruntime "github.com/Tencent/WeKnora/internal/models/runtime"
)

// Bind compatibility to the actual selected endpoint and its resolved settings.
// An explicit model format/level override always keeps the existing semantics.
func allowLegacyBuiltinThinkingDefault(config *ChatConfig, resolved *modelruntime.Resolved) bool {
	if config == nil || resolved == nil || resolved.Vendor == nil ||
		resolved.Vendor.ID != "generic" || resolved.RemoteModel != "glm-5.3" ||
		resolved.Cataloged || resolved.API != api.APIOpenAICompletions {
		return false
	}
	if strings.TrimSpace(config.ExtraConfig[models.ExtraThinkingControl]) != "" {
		return false
	}
	if spec := config.Spec; spec != nil &&
		(spec.API != "" || spec.Reasoning != nil || len(spec.ThinkingLevels) > 0 || len(spec.Compat) > 0) {
		return false
	}
	settings := resolved.OpenAICompletions
	if settings.ThinkingFormat != api.ThinkingFormatChatTemplateKwargs || settings.ThinkingAlwaysSend {
		return false
	}
	for _, key := range []string{"chat_template_kwargs", "thinking", "enable_thinking", "reasoning_effort"} {
		if _, present := settings.ExtraBody[key]; present {
			return false
		}
	}
	return true
}
