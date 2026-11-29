package taskruntime

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"testing"
)

func recordedWiring(events *[]string) Wiring {
	step := func(name string) func() error {
		return func() error { *events = append(*events, name); return nil }
	}
	return Wiring{
		ProvideRedisClient: step("client"), ProvideConsumerServers: step("seven-consumer-providers"),
		ProvideRedisInspectors: step("inspectors"), InstallRedisLimiter: step("redis-limiter"),
		ProvideInlineExecutor: step("inline-executor"), InstallInlineLimiter: step("inline-limiter"),
		StartRedisConsumers: step("start-consumers"), RegisterInlineConsumers: step("register-inline-handlers"),
	}
}

func TestDefaultCombinedKeepsRedisAndLiteOrder(t *testing.T) {
	for _, tc := range []struct {
		name  string
		redis bool
		want  []string
	}{
		{
			"redis", true,
			[]string{"client", "seven-consumer-providers", "inspectors", "redis-limiter", "start-consumers"},
		},
		{"lite", false, []string{"inline-executor", "inline-limiter", "register-inline-handlers"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assembly, err := New(Combined, tc.redis)
			if err != nil {
				t.Fatal(err)
			}
			var events []string
			wiring := recordedWiring(&events)
			if err := assembly.Register(wiring); err != nil {
				t.Fatal(err)
			}
			if len(events) != len(tc.want)-1 {
				t.Fatal("provider registration must not start consumers")
			}
			if err := assembly.Start(wiring); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(events, tc.want) {
				t.Fatalf("legacy task order changed: %v", events)
			}
		})
	}
}

func TestEnqueueOnlyCannotRegisterOrStartConsumers(t *testing.T) {
	assembly, err := New(EnqueueOnly, true)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	wiring := recordedWiring(&events)
	forbidden := func() error { t.Fatal("enqueue-only evaluated a consumer or inline operation"); return nil }
	wiring.ProvideConsumerServers = forbidden
	wiring.StartRedisConsumers = forbidden
	wiring.ProvideInlineExecutor = forbidden
	wiring.RegisterInlineConsumers = forbidden
	if err := assembly.Register(wiring); err != nil {
		t.Fatal(err)
	}
	if err := assembly.Start(wiring); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(events, []string{"client", "inspectors", "redis-limiter"}) {
		t.Fatalf("enqueue-only task components differ: %v", events)
	}
}

func TestSplitScopesRejectLiteBeforeAnyWork(t *testing.T) {
	for _, scope := range []Scope{EnqueueOnly, ConsumerWorker} {
		if _, err := New(scope, false); !errors.Is(err, ErrRedisRequired) {
			t.Fatal("split role must not silently use inline execution")
		}
	}
	if _, err := New(Scope(255), true); err == nil {
		t.Fatal("unknown task scope must refuse")
	}
}

func TestConsumerWorkerKeepsFollowupEnqueueAndConsumerActivation(t *testing.T) {
	assembly, err := New(ConsumerWorker, true)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	wiring := recordedWiring(&events)
	if err := assembly.Register(wiring); err != nil {
		t.Fatal(err)
	}
	if err := assembly.Start(wiring); err != nil {
		t.Fatal(err)
	}
	want := []string{"client", "seven-consumer-providers", "inspectors", "redis-limiter", "start-consumers"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("task worker lost follow-up enqueue or consumer activation: %v", events)
	}
}

func TestRegistrationErrorsDoNotStartConsumerAndMissingWiringIsAtomic(t *testing.T) {
	assembly, _ := New(ConsumerWorker, true)
	var events []string
	wiring := recordedWiring(&events)
	wiring.ProvideRedisInspectors = nil
	if err := assembly.Register(wiring); err == nil || len(events) != 0 {
		t.Fatal("missing callback should fail before provider registration")
	}
	wiring = recordedWiring(&events)
	expected := errors.New("synthetic provide failure")
	wiring.ProvideConsumerServers = func() error { return expected }
	if err := assembly.Register(wiring); !errors.Is(err, expected) {
		t.Fatal("registration failure was lost")
	}
	if !reflect.DeepEqual(events, []string{"client"}) {
		t.Fatal("a failed registration must not construct later services or start consumers")
	}
}

func TestUnsupportedApplicationRolesRefuse(t *testing.T) {
	for _, role := range []ApplicationRole{RoleAPI, RoleWorker, RoleScheduler, "unknown"} {
		if CheckApplicationRole(role) == nil {
			t.Fatalf("incomplete or unlocked application role %q was accepted", role)
		}
	}
	for _, role := range []ApplicationRole{"", RoleAll} {
		if err := CheckApplicationRole(role); err != nil {
			t.Fatal("legacy all entry must remain compatible")
		}
	}
}

func TestActualDefaultContainerUsesTaskAssemblyBoundary(t *testing.T) {
	path := filepath.Join("..", "..", "container", "container.go")
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var build *ast.FuncDecl
	for _, declaration := range file.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok && function.Name.Name == "BuildContainer" {
			build = function
		}
	}
	if build == nil {
		t.Fatal("actual application builder missing")
	}
	var calls []string
	ast.Inspect(build.Body, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		if identifier, ok := call.Fun.(*ast.Ident); ok {
			if identifier.Name == "registerTaskRuntimeProviders" || identifier.Name == "activateTaskRuntime" {
				calls = append(calls, identifier.Name)
			}
		}
		if selector, ok := call.Fun.(*ast.SelectorExpr); ok {
			for _, forbidden := range []string{"RunAsynqServer", "RegisterSyncHandlers", "NewCoreAsynqServer"} {
				if selector.Sel.Name == forbidden {
					t.Error("default container bypasses the actual task boundary")
				}
			}
			if selector.Sel.Name == "New" && len(call.Args) == 2 {
				if scope, ok := call.Args[0].(*ast.SelectorExpr); ok && scope.Sel.Name == "Combined" {
					calls = append(calls, "Combined")
				}
			}
		}
		return true
	})
	if !reflect.DeepEqual(calls, []string{"Combined", "registerTaskRuntimeProviders", "activateTaskRuntime"}) {
		t.Fatalf("new boundary is disconnected or legacy default changed: %v", calls)
	}
}

func TestActualRoleEntryRejectsBeforeCallingLegacyBuilder(t *testing.T) {
	path := filepath.Join("..", "..", "container", "task_runtime.go")
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "BuildContainerForRole" {
			continue
		}
		if len(function.Body.List) != 2 {
			t.Fatal("role entry performs work outside preflight then default build")
		}
		guard, ok := function.Body.List[0].(*ast.IfStmt)
		if !ok {
			t.Fatal("role entry does not begin with role preflight")
		}
		assign, ok := guard.Init.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 {
			t.Fatal("role preflight missing")
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			t.Fatal("role preflight is not a call")
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "CheckApplicationRole" {
			t.Fatal("actual role entry bypasses validated complete-role refusal")
		}
		returned, ok := guard.Body.List[0].(*ast.ReturnStmt)
		if !ok || len(returned.Results) != 2 {
			t.Fatal("unsupported role must return before building anything")
		}
		return
	}
	t.Fatal("actual guarded role entry missing")
}
