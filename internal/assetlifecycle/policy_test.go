package assetlifecycle

import (
	"errors"
	"testing"
	"time"
)

func TestEmployeeDeleteThresholds(t *testing.T) {
	p := DefaultPolicy()
	for _, tc := range []struct {
		name     string
		basis    RiskBasis
		approval bool
	}{
		{"ordinary", RiskBasis{Selected: 1, ActiveInKB: 100}, false},
		{"below single", RiskBasis{Selected: 19, ActiveInKB: 100}, false},
		{"single inclusive", RiskBasis{Selected: 20, ActiveInKB: 100}, true},
		{"daily below", RiskBasis{Selected: 1, PreviouslyDeleted: 48, ActiveInKB: 100}, false},
		{"daily inclusive", RiskBasis{Selected: 1, PreviouslyDeleted: 49, ActiveInKB: 100}, true},
		{"ratio minimum", RiskBasis{Selected: 4, ActiveInKB: 4}, false},
		{"ratio below", RiskBasis{Selected: 5, ActiveInKB: 17}, false},
		{"ratio inclusive", RiskBasis{Selected: 6, ActiveInKB: 20}, true},
		{"core", RiskBasis{Selected: 1, ActiveInKB: 100, CoreProtected: true}, true},
		{"container", RiskBasis{Selected: 1, ActiveInKB: 100, WholeContainer: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := p.EmployeeDeleteRisk(tc.basis)
			if err != nil || d.ApprovalRequired != tc.approval || d.ReasonRequired != tc.approval {
				t.Fatalf("decision=%+v error=%v", d, err)
			}
			for _, reason := range []string{"", "   ", "duplicate material"} {
				err := d.AdmitP0(reason)
				if errors.Is(err, ErrApprovalRequired) != tc.approval {
					t.Fatalf("reason %q: %v", reason, err)
				}
			}
		})
	}
}

func TestConfiguredPolicyAndInvalidSnapshots(t *testing.T) {
	p := DefaultPolicy()
	p.SingleDeleteThreshold = 2
	d, err := p.EmployeeDeleteRisk(RiskBasis{Selected: 2, ActiveInKB: 100})
	if err != nil || !d.ApprovalRequired {
		t.Fatal(d, err)
	}
	for _, b := range []RiskBasis{
		{}, {Selected: 2, ActiveInKB: 1}, {Selected: 1, ActiveInKB: 2, PreviouslyDeleted: -1},
	} {
		if _, err := p.EmployeeDeleteRisk(b); err == nil {
			t.Fatal("accepted invalid snapshot", b)
		}
	}
	p.RatioPercent = 0
	if _, err := p.EmployeeDeleteRisk(RiskBasis{Selected: 1, ActiveInKB: 2}); err == nil {
		t.Fatal("accepted invalid policy")
	}
}

func TestLifecycleDoesNotExposeRestoringOrAuthorizePurge(t *testing.T) {
	for _, state := range []State{Active, Trashed, Restoring, Archived, Revoked, PurgePending, Purged, "", "unknown"} {
		if ContentVisible(state, "enabled") != (state == Active) || ContentVisible(state, "disabled") {
			t.Fatal("invalid visibility", state)
		}
		if TransitionAllowed(state, Purged) || TransitionAllowed(state, PurgePending) {
			t.Fatal("P0 allowed permanent destruction", state)
		}
	}
	if TransitionAllowed(Trashed, Active) || TransitionAllowed(Revoked, Active) ||
		TransitionAllowed(Purged, Restoring) {
		t.Fatal("restore must pass a guarded restoring phase")
	}
	if !TransitionAllowed(Trashed, Restoring) || !TransitionAllowed(Restoring, Active) {
		t.Fatal("missing restore transitions")
	}
}

func TestRestoreWindowBoundariesAndTimezones(t *testing.T) {
	p := DefaultPolicy()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		age  time.Duration
		want RestoreWindow
	}{
		{0, EmployeeWindow},
		{30 * 24 * time.Hour, EmployeeWindow},
		{30*24*time.Hour + time.Nanosecond, AdminWindow},
		{90 * 24 * time.Hour, AdminWindow},
		{90*24*time.Hour + time.Nanosecond, Disposition},
	} {
		got, err := p.RestoreWindowAt(start.In(time.FixedZone("CST", 8*3600)), start.Add(tc.age))
		if err != nil || got != tc.want {
			t.Fatalf("age %s: %s %v", tc.age, got, err)
		}
	}
	if _, err := p.RestoreWindowAt(start, start.Add(-time.Second)); err == nil {
		t.Fatal("accepted future deletion")
	}
}
