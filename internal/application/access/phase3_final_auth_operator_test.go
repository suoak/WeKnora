//go:build portal_final_auth_operator

package access

import (
	"context"
	"testing"
)

func TestPhase3FinalAuthOperatorOverlayPresence(t *testing.T) {
	ctx, sink := WithPhase3FinalAuthDiagnostics(context.Background())
	var target *PortalKBTarget
	if target.Revalidate(ctx) != ErrForbidden {
		t.Fatal("nil target decision changed")
	}
	if (&EnterprisePublicReader{}).Revalidate(ctx, nil) != ErrForbidden {
		t.Fatal("nil public grant decision changed")
	}
	values := sink.Snapshot()
	for _, key := range []string{"TARGET_ENTER.NONE", "TARGET_UNAVAILABLE.FORBIDDEN", "PUBLIC_ENTER.NONE", "PUBLIC_GRANT_NIL.FORBIDDEN"} {
		if values[key] != 1 {
			t.Fatal("all three exact diagnostic overlays required")
		}
	}
	if len(values) != 4 {
		t.Fatal("unexpected diagnostic labels")
	}
}

func TestPhase3FinalAuthOperatorRequestLocalOwnedSnapshot(t *testing.T) {
	first, a := WithPhase3FinalAuthDiagnostics(context.Background())
	_, b := WithPhase3FinalAuthDiagnostics(context.Background())
	var target *PortalKBTarget
	if target.Revalidate(first) != ErrForbidden || target.Revalidate(nil) != ErrForbidden {
		t.Fatal("observer changed original nil-target result")
	}
	values := a.Snapshot()
	values["TARGET_ENTER.NONE"] = 999
	if a.Snapshot()["TARGET_ENTER.NONE"] != 1 || len(b.Snapshot()) != 0 {
		t.Fatal("sink output or request state shared")
	}
}
