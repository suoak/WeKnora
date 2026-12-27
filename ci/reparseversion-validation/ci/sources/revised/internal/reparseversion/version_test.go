package reparseversion

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
)

func enabledOptions() Options {
	return Options{Enabled: true, SQL: IndexTarget{Backend: "postgres", Namespace: "sql", Model: "embed", Dimension: 8},
		External:     IndexTarget{Backend: "vector", Namespace: "external", Model: "embed", Dimension: 8},
		Capabilities: IndexCapabilities{VersionFilter: true, IsolatedNamespace: true, VerifiedReadiness: true},
		ReconcilerID: "system-reconciler"}
}

func physical(version string, external bool) IndexTarget {
	opts := enabledOptions()
	target := opts.SQL
	if external {
		target = opts.External
	}
	target.Namespace += "/" + version
	return target
}

// Test fixtures simulate a trusted adapter receipt, never a remote probe.
func confirmation(r Receipt, external bool) Receipt {
	r.Target = physical(r.Version, external)
	r.Readiness = Readiness{Token: r.Token, Target: r.Target, Digest: r.Digest,
		Revision: r.Revision, Queryable: true}
	return r
}

func confirm(m *Model, token Token, r Receipt, external bool) error {
	return m.ConfirmIndex(token, confirmation(r, external), external)
}

func systemAuthority(token Token) ReconcileAuthority {
	return ReconcileAuthority{Principal: "system-reconciler", Receipt: "decision/" + token.Task, System: true}
}

func fixture(version string) []Output {
	rows := make([]Output, 0, 300)
	for i := 0; i < 100; i++ {
		id := fmt.Sprintf("%s/text/%03d", version, i)
		rows = append(rows, Output{ID: id, Kind: "text", Content: fmt.Sprintf("synthetic block %d", i)})
		for q := 0; q < 2; q++ {
			rows = append(rows, Output{ID: fmt.Sprintf("%s/question/%03d/%d", version, i, q),
				Parent: id, Kind: "question", Content: fmt.Sprintf("synthetic question %d/%d", i, q)})
		}
	}
	return rows
}

func model(t *testing.T, kind string) *Model {
	t.Helper()
	m, err := New(Scope{Tenant: 7, KB: "kb", Knowledge: "doc", Kind: kind}, "old", fixture("old"), enabledOptions())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func begin(t *testing.T, m *Model, version string) Token {
	t.Helper()
	token, err := m.Begin(version, "task/"+version)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func stage(t *testing.T, m *Model, token Token) Receipt {
	t.Helper()
	r, err := m.Stage(token, fixture(token.Version))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func ready(t *testing.T, m *Model, token Token) {
	t.Helper()
	r := stage(t, m, token)
	for _, external := range []bool{false, true} {
		if err := confirm(m, token, r, external); err != nil {
			t.Fatal(err)
		}
	}
}

func expectRead(t *testing.T, m *Model, version string) {
	t.Helper()
	id, rows, err := m.Read()
	if err != nil || id != version || !reflect.DeepEqual(rows, fixture(version)) {
		t.Fatalf("read %s: version=%s rows=%d err=%v", version, id, len(rows), err)
	}
}

func TestOrdinaryReparseFailurePreserves300Outputs(t *testing.T) {
	for _, kind := range []string{"file", "manual"} {
		for _, phase := range []string{"parse", "sql", "external", "publish"} {
			t.Run(kind+"/"+phase, func(t *testing.T) {
				m := model(t, kind)
				token := begin(t, m, "new")
				if phase != "parse" {
					r := stage(t, m, token)
					if phase != "sql" {
						if err := confirm(m, token, r, false); err != nil {
							t.Fatal(err)
						}
					}
					if phase == "publish" {
						if err := confirm(m, token, r, true); err != nil {
							t.Fatal(err)
						}
						if err := m.Publish(token, Rejected); err != nil {
							t.Fatal(err)
						}
					} else if err := m.Fail(token); err != nil {
						t.Fatal(err)
					}
				} else if err := m.Fail(token); err != nil {
					t.Fatal(err)
				}
				expectRead(t, m, "old")
				if err := m.Publish(token, Committed); !errors.Is(err, ErrStale) {
					t.Fatalf("late publish: %v", err)
				}
			})
		}
	}
}

func TestExact300IdentitiesAndAtomicPublication(t *testing.T) {
	for _, kind := range []string{"file", "manual"} {
		t.Run(kind, func(t *testing.T) {
			m := model(t, kind)
			token := begin(t, m, "new")
			r := stage(t, m, token)
			if len(r.IDs) != 300 {
				t.Fatalf("IDs=%d", len(r.IDs))
			}
			if err := confirm(m, token, r, false); err != nil {
				t.Fatal(err)
			}
			if err := m.Publish(token, Committed); !errors.Is(err, ErrNotReady) {
				t.Fatalf("partial publish: %v", err)
			}
			expectRead(t, m, "old")
			if err := confirm(m, token, r, true); err != nil {
				t.Fatal(err)
			}
			if err := m.Publish(token, Committed); err != nil {
				t.Fatal(err)
			}
			expectRead(t, m, "new")
			versions, _, unresolved := m.Retained()
			if versions != 2 || unresolved {
				t.Fatalf("retained=%d unresolved=%v", versions, unresolved)
			}
			if err := m.Fail(token); !errors.Is(err, ErrStale) {
				t.Fatalf("late failure: %v", err)
			}
		})
	}
}

func TestReceiptRejectsSameCountWrongIdentityAndScope(t *testing.T) {
	for _, mutation := range []string{"duplicate", "wrong_id", "missing", "digest", "version", "tenant", "kb", "doc"} {
		t.Run(mutation, func(t *testing.T) {
			m := model(t, "file")
			token := begin(t, m, "new")
			r := stage(t, m, token)
			switch mutation {
			case "duplicate":
				r.IDs[1] = r.IDs[0]
			case "wrong_id":
				r.IDs[1] = "foreign"
			case "missing":
				r.IDs = r.IDs[:299]
			case "digest":
				r.Digest = "wrong"
			case "version":
				r.Version = "old"
			case "tenant":
				r.Scope.Tenant++
			case "kb":
				r.Scope.KB = "foreign"
			case "doc":
				r.Scope.Knowledge = "foreign"
			}
			if err := confirm(m, token, r, true); !errors.Is(err, ErrManifest) {
				t.Fatalf("receipt: %v", err)
			}
			expectRead(t, m, "old")
		})
	}
}

func TestManifestRejectsParentReuseAndRetainedIDs(t *testing.T) {
	for _, mutation := range []string{"question_parent_id", "foreign_parent", "question_parent", "old_ids", "empty", "text_parent", "kind", "empty_body"} {
		t.Run(mutation, func(t *testing.T) {
			m := model(t, "manual")
			token := begin(t, m, "new")
			rows := fixture("new")
			switch mutation {
			case "question_parent_id":
				rows[1].ID = rows[0].ID
			case "foreign_parent":
				rows[1].Parent = "old/text/000"
			case "question_parent":
				rows[1].Parent = rows[2].ID
			case "old_ids":
				rows = fixture("old")
			case "empty":
				rows = nil
			case "text_parent":
				rows[0].Parent = rows[3].ID
			case "kind":
				rows[1].Kind = "image"
			case "empty_body":
				rows[0].Content = ""
			}
			if _, err := m.Stage(token, rows); !errors.Is(err, ErrManifest) {
				t.Fatalf("stage: %v", err)
			}
			expectRead(t, m, "old")
		})
	}
}

func TestUnknownCommitNeverCleansOrReplays(t *testing.T) {
	for _, result := range []Outcome{Committed, Rejected} {
		t.Run(fmt.Sprint(result), func(t *testing.T) {
			m := model(t, "file")
			token := begin(t, m, "new")
			ready(t, m, token)
			if err := m.Publish(token, Unknown); !errors.Is(err, ErrUnknown) {
				t.Fatal(err)
			}
			expectRead(t, m, "old")
			if _, err := m.Begin("next", "task/next"); !errors.Is(err, ErrUnknown) {
				t.Fatalf("replay admitted: %v", err)
			}
			if err := m.Fail(token); !errors.Is(err, ErrUnknown) {
				t.Fatalf("unknown failed: %v", err)
			}
			if err := m.Publish(token, Committed); !errors.Is(err, ErrUnknown) {
				t.Fatalf("republish: %v", err)
			}
			if err := m.Reconcile(token, Unknown, systemAuthority(token)); !errors.Is(err, ErrUnknown) {
				t.Fatal(err)
			}
			wrong := token
			wrong.Task = "foreign"
			if err := m.Reconcile(wrong, Committed, systemAuthority(wrong)); !errors.Is(err, ErrStale) {
				t.Fatal(err)
			}
			v, c, u := m.Retained()
			if v != 1 || c != 1 || !u {
				t.Fatalf("lost retained data: %d/%d/%v", v, c, u)
			}
			if err := m.Reconcile(token, result, systemAuthority(token)); err != nil {
				t.Fatal(err)
			}
			want := "old"
			if result == Committed {
				want = "new"
			}
			expectRead(t, m, want)
		})
	}
}

func TestRevocationAndRegrantFenceEveryDelivery(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(fmt.Sprint(unknown), func(t *testing.T) {
			m := model(t, "manual")
			token := begin(t, m, "new")
			ready(t, m, token)
			if unknown {
				_ = m.Publish(token, Unknown)
			}
			m.SetAccess(false, false)
			if _, rows, err := m.Read(); !errors.Is(err, ErrRevoked) || rows != nil {
				t.Fatal("revoked body visible")
			}
			if err := m.Publish(token, Committed); !errors.Is(err, ErrRevoked) {
				t.Fatal(err)
			}
			m.SetAccess(true, true)
			if err := m.Publish(token, Committed); !errors.Is(err, ErrRevoked) {
				t.Fatal(err)
			}
			if unknown {
				if err := m.Reconcile(token, Committed, systemAuthority(token)); err != nil {
					t.Fatal(err)
				}
				expectRead(t, m, "new")
			} else {
				expectRead(t, m, "old")
			}
		})
	}
}

func TestConcurrentAttemptsHaveOneWinnerAndWholeSnapshots(t *testing.T) {
	m := model(t, "file")
	var tokens [16]Token
	var beginErrors [16]error
	var wg sync.WaitGroup
	for i := range tokens {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tokens[i], beginErrors[i] = m.Begin(fmt.Sprintf("new%d", i), fmt.Sprintf("task%d", i))
		}(i)
	}
	wg.Wait()
	for _, err := range beginErrors {
		if err != nil {
			t.Fatal(err)
		}
	}
	var winner Token
	var r Receipt
	for _, token := range tokens {
		if staged, err := m.Stage(token, fixture(token.Version)); err == nil {
			if winner.Version != "" {
				t.Fatal("multiple current candidates")
			}
			winner = token
			r = staged
		} else if !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
	}
	if winner.Version == "" {
		t.Fatal("no winner")
	}
	if err := confirm(m, winner, r, false); err != nil {
		t.Fatal(err)
	}
	if err := confirm(m, winner, r, true); err != nil {
		t.Fatal(err)
	}
	before := make(chan struct{}, 16)
	after := make(chan struct{})
	readerErrors := make(chan error, 32)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			version, rows, err := m.Read()
			if err != nil || version != "old" || !reflect.DeepEqual(rows, fixture("old")) {
				readerErrors <- fmt.Errorf("pre-publication snapshot: %s %v", version, err)
			}
			before <- struct{}{}
			<-after
			version, rows, err = m.Read()
			if err != nil || version != winner.Version || !reflect.DeepEqual(rows, fixture(winner.Version)) {
				readerErrors <- fmt.Errorf("post-publication snapshot: %s %v", version, err)
			}
		}()
	}
	for i := 0; i < 16; i++ {
		<-before
	}
	if err := m.Publish(winner, Committed); err != nil {
		t.Fatal(err)
	}
	close(after)
	wg.Wait()
	close(readerErrors)
	for err := range readerErrors {
		t.Error(err)
	}
	expectRead(t, m, winner.Version)
	for _, token := range tokens {
		if err := m.Fail(token); !errors.Is(err, ErrStale) {
			t.Fatalf("late task: %v", err)
		}
	}
}

func TestDefaultOffPersonalBoundaryAndCopies(t *testing.T) {
	scope := Scope{Tenant: 1, KB: "kb", Knowledge: "doc", Kind: "file"}
	m, err := New(scope, "old", fixture("old"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Begin("new", "task"); !errors.Is(err, ErrDisabled) {
		t.Fatal(err)
	}
	expectRead(t, m, "old")
	for _, invalid := range []Scope{
		{Tenant: 1, KB: "kb", Knowledge: "doc", Kind: "file", PersonalManaged: true},
		{Tenant: 1, KB: "kb", Knowledge: "doc", Kind: "url"}, {},
	} {
		if _, err := New(invalid, "old", fixture("old"), enabledOptions()); !errors.Is(err, ErrScope) {
			t.Fatal(err)
		}
	}
	m = model(t, "file")
	token := begin(t, m, "new")
	rows := fixture("new")
	r, err := m.Stage(token, rows)
	if err != nil {
		t.Fatal(err)
	}
	rows[0].Content = "mutated"
	if err := confirm(m, token, r, false); err != nil {
		t.Fatal(err)
	}
	if err := confirm(m, token, r, true); err != nil {
		t.Fatal(err)
	}
	if err := m.Publish(token, Committed); err != nil {
		t.Fatal(err)
	}
	_, returned, _ := m.Read()
	returned[0].Content = "mutated again"
	expectRead(t, m, "new")
}

func TestConcurrentPublishAndWriteOnlyRevocation(t *testing.T) {
	m := model(t, "manual")
	token := begin(t, m, "new")
	ready(t, m, token)
	results := make(chan error, 16)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results <- m.Publish(token, Committed) }()
	}
	wg.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, ErrStale) {
			t.Fatal(err)
		}
	}
	if winners != 1 {
		t.Fatalf("publish winners=%d", winners)
	}
	expectRead(t, m, "new")
	token = begin(t, m, "next")
	ready(t, m, token)
	m.SetAccess(true, false)
	if err := m.Publish(token, Committed); !errors.Is(err, ErrRevoked) {
		t.Fatal(err)
	}
	expectRead(t, m, "new")
}

func TestTaskScopeAndCandidateCannotBeReused(t *testing.T) {
	m := model(t, "file")
	token := begin(t, m, "new")
	if _, err := m.Begin("another", token.Task); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if _, err := m.Begin("new", "another-task"); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	if _, err := m.Begin("old", "another-task"); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	forged := token
	forged.Scope.Knowledge = "another-doc"
	if _, err := m.Stage(forged, fixture("new")); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	stage(t, m, token)
	if _, err := m.Stage(token, fixture("new")); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	next := begin(t, m, "next")
	if _, err := m.Stage(next, fixture("new")); !errors.Is(err, ErrManifest) {
		t.Fatal(err)
	}
	expectRead(t, m, "old")
}
