package prbmanifest

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestPRBManifestCIContract(t *testing.T) {
	root, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(root)
		require.NotEqual(t, parent, root)
		root = parent
	}
	raw, err := os.ReadFile(filepath.Join(root, ".github/workflows/prb-manifest-isolated.yml"))
	require.NoError(t, err)
	var workflow struct {
		On          map[string]any    `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Jobs        map[string]struct {
			Timeout int               `yaml:"timeout-minutes"`
			Env     map[string]string `yaml:"env"`
			Steps   []struct {
				Uses string         `yaml:"uses"`
				With map[string]any `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &workflow))
	require.Len(t, workflow.On, 1)
	require.Contains(t, workflow.On, "workflow_dispatch")
	require.Equal(t, map[string]string{"contents": "read"}, workflow.Permissions)
	job := workflow.Jobs["qualification"]
	require.Greater(t, job.Timeout, 0)
	require.LessOrEqual(t, job.Timeout, 60)
	require.NotContains(t, job.Env, PostgresDSNEnv)
	require.NotEmpty(t, job.Steps)
	require.Equal(t, "actions/checkout@v6", job.Steps[0].Uses)
	require.Equal(t, "${{ inputs.source_sha }}", job.Steps[0].With["ref"])
	require.Equal(t, false, job.Steps[0].With["persist-credentials"])
	require.Equal(t, 2, job.Steps[0].With["fetch-depth"])
	require.NotContains(t, string(raw), "secrets.")
	requiredRaw, err := os.ReadFile(filepath.Join(root, "scripts/ci/prb_manifest_required.json"))
	require.NoError(t, err)
	var required map[string][]string
	require.NoError(t, json.Unmarshal(requiredRaw, &required))
	packages := map[string]string{
		"config":     "internal/config",
		"types":      "internal/types",
		"guard":      "internal/testutil/prbmanifest",
		"access":     "internal/application/access",
		"repository": "internal/application/repository",
		"postgres":   "internal/application/repository/retriever/postgres",
		"service":    "internal/application/service",
		"router":     "internal/router",
	}
	// Read only the frozen qualification sources. Scanning every test in this
	// large checkout made a static guard itself exceed the Windows test budget.
	sources := map[string][]string{
		"config": {
			"personal_mcp_manifest_test.go",
		}, "types": {"portal_manifest_test.go"}, "guard": {"dsn_test.go", "ci_contract_test.go"},
		"access": {
			"portal_manifest_test.go",
			"portal_manifest_timeout_test.go",
			"portal_manifest_content_test.go",
			"portal_manifest_retrieval_test.go",
		},
		"repository": {
			"portal_kb_manifest_test.go",
			"portal_manifest_resource_postgres_test.go",
			"portal_manifest_differential_postgres_test.go",
		},
		"postgres": {"portal_manifest_parse_unix_test.go", "portal_manifest_test.go"},
		"service":  {"portal_manifest_content_test.go"}, "router": {"portal_manifest_postgres_test.go"},
	}
	for suite, pkg := range map[string]string{"repository_extensions": "repository", "router_native": "router"} {
		packages[suite], sources[suite] = packages[pkg], sources[pkg]
	}
	script, err := os.ReadFile(filepath.Join(root, "scripts/ci/prb_manifest_run.sh"))
	require.NoError(t, err)
	require.Contains(
		t,
		string(script),
		"539762700d42e3a2bb3128aabbb3dc4a35a3e87ff9402821fe9cd13fcbd73302  docker/Dockerfile.app.knowhub-release",
	)
	require.Contains(t, string(script), "dst=/app/.github/workflows/prb-manifest-isolated.yml,readonly")
	native, extensions, found := strings.Cut(string(script), "CREATE EXTENSION")
	require.True(t, found)
	require.NotContains(t, native, "SCHEMA paradedb")
	for suite, phase := range map[string]string{
		"repository":            native,
		"router_native":         native,
		"repository_extensions": extensions,
		"router":                extensions,
	} {
		binary, _, _ := strings.Cut(suite, "_")
		match := regexp.MustCompile(`(?m)^ *run_suite ` + suite + " " + binary + ` '([^']+)'\r?$`).
			FindStringSubmatch(phase)
		require.Len(t, match, 2, suite)
		for _, test := range required[suite] {
			require.Regexp(t, match[1], strings.SplitN(test, "/", 2)[0], suite)
		}
	}
	require.Len(t, required, len(packages))
	for suite, relative := range packages {
		declared := map[string]bool{}
		for _, name := range sources[suite] {
			file := filepath.Join(root, relative, name)
			parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
			require.NoError(t, err)
			for _, decl := range parsed.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
					declared[fn.Name.Name] = true
				}
			}
		}
		require.NotEmpty(t, required[suite])
		for _, name := range required[suite] {
			parent := strings.SplitN(name, "/", 2)[0]
			require.True(t, declared[parent], "CI must require a real test declaration: %s/%s", suite, parent)
		}
	}
}
