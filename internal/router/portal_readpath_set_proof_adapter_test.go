package router

import "github.com/Tencent/WeKnora/internal/application/access"

// C-only file, excluded from the common baseline overlay.
func init() { controlledPortalSetProofContext = access.WithPortalSetProof }
