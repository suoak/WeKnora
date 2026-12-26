package reparseversion

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
)

func TestPhysicalReceiptBindingAndReadiness(t *testing.T) {
	mutations := []string{"backend", "namespace", "dimension", "model", "revision", "base", "task",
		"generation", "epoch", "token_scope", "proof_token", "proof_target", "proof_digest", "proof_revision", "not_queryable"}
	for _, mutation := range mutations {
		t.Run(mutation, func(t *testing.T) {
			m := model(t, "file")
			token := begin(t, m, "new")
			r := stage(t, m, token)
			if err := confirm(m, token, r, false); err != nil {
				t.Fatal(err)
			}
			r = confirmation(r, true)
			switch mutation {
			case "backend":
				r.Target.Backend = "foreign"
			case "namespace":
				r.Target.Namespace = "external/old"
			case "dimension":
				r.Target.Dimension++
			case "model":
				r.Target.Model = "foreign"
			case "revision":
				r.Revision++
			case "base":
				r.Token.Base = "foreign"
			case "task":
				r.Token.Task = "foreign"
			case "generation":
				r.Token.Generation++
			case "epoch":
				r.Token.AccessEpoch++
			case "token_scope":
				r.Token.Scope.Tenant++
			case "proof_token":
				r.Readiness.Token.Task = "foreign"
			case "proof_target":
				r.Readiness.Target.Namespace = "foreign"
			case "proof_digest":
				r.Readiness.Digest = "foreign"
			case "proof_revision":
				r.Readiness.Revision++
			case "not_queryable":
				r.Readiness.Queryable = false
			}
			if err := m.ConfirmIndex(token, r, true); !errors.Is(err, ErrManifest) {
				t.Fatal(err)
			}
			if err := m.Publish(token, Committed); !errors.Is(err, ErrNotReady) {
				t.Fatal(err)
			}
			expectRead(t, m, "old")
		})
	}
}

func TestIndexOrderCapabilitiesAndNoFallback(t *testing.T) {
	for _, invalid := range []string{"version_filter", "namespace_isolation", "readiness", "sql", "external", "system"} {
		t.Run(invalid, func(t *testing.T) {
			opts := enabledOptions()
			switch invalid {
			case "version_filter":
				opts.Capabilities.VersionFilter = false
			case "namespace_isolation":
				opts.Capabilities.IsolatedNamespace = false
			case "readiness":
				opts.Capabilities.VerifiedReadiness = false
			case "sql":
				opts.SQL = IndexTarget{}
			case "external":
				opts.External = IndexTarget{}
			case "system":
				opts.ReconcilerID = ""
			}
			if _, err := New(Scope{Tenant: 1, KB: "kb", Knowledge: "doc", Kind: "file"}, "old", fixture("old"), opts); !errors.Is(err, ErrCapability) {
				t.Fatal(err)
			}
		})
	}
	m := model(t, "file")
	token := begin(t, m, "new")
	r := stage(t, m, token)
	if err := m.ConfirmIndex(token, r, false); !errors.Is(err, ErrManifest) {
		t.Fatalf("stage is not readiness: %v", err)
	}
	if err := confirm(m, token, r, true); !errors.Is(err, ErrNotReady) {
		t.Fatalf("external before SQL: %v", err)
	}
	if err := confirm(m, token, r, false); err != nil {
		t.Fatal(err)
	}
	if err := confirm(m, token, r, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Publish(token, Committed); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReadExternal("old", physical("old", true)); !errors.Is(err, ErrStale) {
		t.Fatalf("old fallback: %v", err)
	}
	for _, target := range []IndexTarget{physical("old", true), physical("new", false), {}} {
		if _, err := m.ReadExternal("new", target); !errors.Is(err, ErrManifest) {
			t.Fatalf("target fallback: %v", err)
		}
	}
	rows, err := m.ReadExternal("new", physical("new", true))
	if err != nil || !reflect.DeepEqual(rows, fixture("new")) {
		t.Fatal("exact index read failed")
	}
	rows[0].Content = "changed"
	expectRead(t, m, "new")
	m.SetAccess(false, false)
	if rows, err := m.ReadExternal("new", physical("new", true)); !errors.Is(err, ErrRevoked) || rows != nil {
		t.Fatal(err)
	}
}

func TestUnknownRevokedLateDecisionConvergesWithoutRestoringAccess(t *testing.T) {
	for _, result := range []Outcome{Committed, Rejected} {
		t.Run(fmt.Sprint(result), func(t *testing.T) {
			m := model(t, "manual")
			token := begin(t, m, "new")
			ready(t, m, token)
			if err := m.Publish(token, Unknown); !errors.Is(err, ErrUnknown) {
				t.Fatal(err)
			}
			m.SetAccess(false, false)
			for _, authority := range []ReconcileAuthority{{},
				{Principal: "user", Receipt: "receipt", System: true},
				{Principal: "system-reconciler", System: true},
				{Principal: "system-reconciler", Receipt: "receipt"}} {
				if err := m.Reconcile(token, result, authority); !errors.Is(err, ErrReconciler) {
					t.Fatal(err)
				}
			}
			if len(m.Decisions()) != 0 {
				t.Fatal("untrusted decision recorded")
			}
			if err := m.Reconcile(token, result, systemAuthority(token)); err != nil {
				t.Fatal(err)
			}
			if _, rows, err := m.Read(); !errors.Is(err, ErrRevoked) || rows != nil {
				t.Fatal("reconcile restored read permission")
			}
			if _, err := m.Begin("next", "task/next"); !errors.Is(err, ErrRevoked) {
				t.Fatal("reconcile restored write permission")
			}
			_, _, unresolved := m.Retained()
			if unresolved {
				t.Fatal("known outcome remains unknown")
			}
			audit := m.Decisions()
			if len(audit) != 1 || audit[0].Token != token || audit[0].Outcome != result ||
				!audit[0].AuthorityChanged || audit[0].ObservedAccessEpoch <= token.AccessEpoch ||
				audit[0].ObservedRead || audit[0].ObservedWrite {
				t.Fatalf("decision audit=%+v", audit)
			}
			audit[0].Outcome = Unknown
			if m.Decisions()[0].Outcome != result {
				t.Fatal("audit slice aliases model")
			}
			if err := m.Reconcile(token, result, systemAuthority(token)); err != nil {
				t.Fatal("non-idempotent known decision")
			}
			if err := m.Reconcile(token, Unknown, systemAuthority(token)); !errors.Is(err, ErrStale) {
				t.Fatal(err)
			}
			m.SetAccess(true, false)
			want := "old"
			if result == Committed {
				want = "new"
			}
			expectRead(t, m, want)
			if err := m.Publish(token, Committed); !errors.Is(err, ErrRevoked) {
				t.Fatal("old task revived")
			}
		})
	}
}

func TestReachableReviewBranches(t *testing.T) {
	scope := Scope{Tenant: 1, KB: "kb", Knowledge: "doc", Kind: "file"}
	for _, input := range []struct {
		active  string
		outputs []Output
	}{{"", fixture("old")}, {"old", nil}} {
		if _, err := New(scope, input.active, input.outputs, enabledOptions()); !errors.Is(err, ErrManifest) {
			t.Fatal(err)
		}
	}
	disabled, err := New(scope, "old", fixture("old"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := disabled.Stage(Token{}, fixture("new")); !errors.Is(err, ErrDisabled) {
		t.Fatal(err)
	}
	if err := disabled.ConfirmIndex(Token{}, Receipt{}, false); !errors.Is(err, ErrDisabled) {
		t.Fatal(err)
	}
	if _, err := disabled.ReadExternal("old", IndexTarget{}); !errors.Is(err, ErrCapability) {
		t.Fatal(err)
	}
	m := model(t, "file")
	token := begin(t, m, "new")
	ready(t, m, token)
	if err := m.Publish(token, Outcome(255)); !errors.Is(err, ErrManifest) {
		t.Fatal(err)
	}
	expectRead(t, m, "old")
	m.SetAccess(false, true)
	if _, err := m.Begin("next", "next-task"); !errors.Is(err, ErrRevoked) {
		t.Fatal(err)
	}
	if err := m.ConfirmIndex(token, Receipt{}, true); !errors.Is(err, ErrRevoked) {
		t.Fatal(err)
	}
	if _, err := m.Stage(token, fixture("new")); !errors.Is(err, ErrRevoked) {
		t.Fatal(err)
	}
	if err := m.Fail(token); !errors.Is(err, ErrRevoked) {
		t.Fatal(err)
	}
	if err := m.Publish(token, Committed); !errors.Is(err, ErrRevoked) {
		t.Fatal("write-only publication allowed")
	}
}

func TestDecisionReceiptCannotResolveAnotherAttempt(t *testing.T) {
	m := model(t, "file")
	first := begin(t, m, "first")
	ready(t, m, first)
	if err := m.Publish(first, Unknown); !errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
	if err := m.Reconcile(first, Rejected, systemAuthority(first)); err != nil {
		t.Fatal(err)
	}
	next := begin(t, m, "next")
	ready(t, m, next)
	if err := m.Publish(next, Unknown); !errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
	if err := m.Reconcile(next, Committed, systemAuthority(first)); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if err := m.Reconcile(next, Outcome(255), systemAuthority(next)); !errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
	if err := m.Reconcile(next, Committed, systemAuthority(next)); err != nil {
		t.Fatal(err)
	}
	expectRead(t, m, "next")
	if err := m.Reconcile(next, Rejected, systemAuthority(next)); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if len(m.Decisions()) != 2 {
		t.Fatal("decision receipt replay changed audit")
	}
}

func TestActiveLifecycleOperationsInterleaveWithRevocation(t *testing.T) {
	m := model(t, "file")
	token := begin(t, m, "new")
	r := stage(t, m, token)
	if err := confirm(m, token, r, false); err != nil {
		t.Fatal(err)
	}
	if err := confirm(m, token, r, true); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 7)
	operations := []func() error{
		func() error { _, err := m.Begin("next", "task/next"); return err },
		func() error { _, err := m.Stage(token, fixture("new")); return err },
		func() error { return confirm(m, token, r, true) },
		func() error { m.SetAccess(false, false); return nil },
		func() error { return m.Publish(token, Unknown) },
		func() error { return m.Reconcile(token, Committed, systemAuthority(token)) },
		func() error { return m.Fail(token) },
	}
	var wg sync.WaitGroup
	for _, operation := range operations {
		wg.Add(1)
		go func(operation func() error) { defer wg.Done(); <-start; results <- operation() }(operation)
	}
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil && !errors.Is(err, ErrStale) && !errors.Is(err, ErrRevoked) && !errors.Is(err, ErrUnknown) {
			t.Fatalf("unexpected interleaving outcome: %v", err)
		}
	}
	if _, rows, err := m.Read(); !errors.Is(err, ErrRevoked) || rows != nil {
		t.Fatal("interleaving restored access")
	}
	_, _, unresolved := m.Retained()
	if unresolved {
		if err := m.Reconcile(token, Committed, systemAuthority(token)); err != nil {
			t.Fatal(err)
		}
	}
	m.SetAccess(true, false)
	want := "old"
	if len(m.Decisions()) == 1 {
		want = "new"
	}
	expectRead(t, m, want)
}

func TestCanonicalManifestEscapingAndOrder(t *testing.T) {
	rows := []Output{{ID: "id", Kind: "text", Content: "<>&中文\n\"\\\u2028\u2029"}}
	digest, err := manifest(rows)
	if err != nil {
		t.Fatal(err)
	}
	// Fixed UTF-8 JSON field order; HTML is literal, U+2028/U+2029 are escaped,
	// no whitespace or trailing LF. This golden byte string is cross-language.
	golden := `[{"ID":"id","Parent":"","Kind":"text","Content":"<>&中文\n\"\\\u2028\u2029"}]`
	hash := sha256.Sum256([]byte(golden))
	if digest != hex.EncodeToString(hash[:]) {
		t.Fatalf("canonical digest=%s", digest)
	}
	all := fixture("new")
	forward, err := manifest(all)
	if err != nil {
		t.Fatal(err)
	}
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	backward, err := manifest(all)
	if err != nil || backward != forward {
		t.Fatal("manifest depends on input order")
	}
	rows[0].Content = string([]byte{0xff})
	if _, err := manifest(rows); !errors.Is(err, ErrManifest) {
		t.Fatal("invalid UTF-8 accepted")
	}
}

func TestConcurrentFullLifecycleWithRevocationAndReconciliation(t *testing.T) {
	m := model(t, "file")
	token := begin(t, m, "new")
	r := stage(t, m, token)
	if err := confirm(m, token, r, false); err != nil {
		t.Fatal(err)
	}
	if err := confirm(m, token, r, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Publish(token, Unknown); !errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
	m.SetAccess(false, false)
	start := make(chan struct{})
	errorsCh := make(chan error, 64)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			operations := []func() error{
				func() error { _, err := m.Begin(fmt.Sprintf("next%d", i), fmt.Sprintf("task%d", i)); return err },
				func() error { _, err := m.Stage(token, fixture("new")); return err },
				func() error { return confirm(m, token, r, true) },
				func() error { return m.Publish(token, Committed) },
				func() error { return m.Fail(token) },
			}
			for _, operation := range operations {
				if err := operation(); !errors.Is(err, ErrRevoked) {
					errorsCh <- fmt.Errorf("revoked operation: %v", err)
				}
			}
		}(i)
	}
	wg.Add(2)
	go func() { defer wg.Done(); <-start; m.SetAccess(false, false) }()
	go func() {
		defer wg.Done()
		<-start
		if err := m.Reconcile(token, Committed, systemAuthority(token)); err != nil {
			errorsCh <- err
		}
	}()
	close(start)
	wg.Wait()
	close(errorsCh)
	for err := range errorsCh {
		t.Error(err)
	}
	if _, rows, err := m.Read(); !errors.Is(err, ErrRevoked) || rows != nil {
		t.Fatal("late decision leaked body")
	}
	if len(m.Decisions()) != 1 {
		t.Fatal("decision did not converge")
	}
	m.SetAccess(true, false)
	expectRead(t, m, "new")
}
