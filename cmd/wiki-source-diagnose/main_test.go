package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
)

func TestWikiSourceDiagnosticCLIRejectsBeforeDatabase(t *testing.T) {
	const secret = "SECRET-DSN-prompt-key"
	t.Setenv("WIKI_DIAG_POSTGRES_DSN", secret)
	for _, args := range [][]string{
		{},
		{"--kb", secret},
		{"--unknown", secret},
		{
			"--tenant", "10009", "--kb", "913b0c7f-de48-4e8c-a198-5276c21d79e5",
			"--source", "a3b7dc2a-e970-5267-9602-ed8633005c69", "--observed-app-source", secret,
		},
		{
			"--tenant", "10009", "--kb", "913b0c7f-de48-4e8c-a198-5276c21d79e5",
			"--source", "a3b7dc2a-e970-5267-9602-ed8633005c69", "--deadline", "9s",
		},
	} {
		var out bytes.Buffer
		err := run(args, &out)
		if err == nil || out.Len() != 0 || strings.Contains(err.Error(), secret) {
			t.Fatal("invalid CLI arguments reached database or leaked data")
		}
	}
}

func TestWikiSourceDiagnosticCLIRuntimeBranches(t *testing.T) {
	base := []string{
		"--tenant",
		"10009",
		"--kb",
		"913b0c7f-de48-4e8c-a198-5276c21d79e5",
		"--source",
		"a3b7dc2a-e970-5267-9602-ed8633005c69",
	}
	sha := strings.Repeat("a", 40)
	at := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	called := 0
	read := func(
		_ context.Context, dsn string, s repository.WikiSourceDiagnosticScope, d time.Duration,
	) (repository.WikiSourceDiagnosticReport, error) {
		called++
		if dsn != "SECRET-private-DSN" || !s.Valid() || d != 8*time.Second {
			t.Fatal("reader arguments changed")
		}
		return repository.WikiSourceDiagnosticReport{Status: "observed"}, nil
	}
	t.Setenv("WIKI_DIAG_POSTGRES_DSN", "SECRET-private-DSN")
	for _, extra := range [][]string{
		{"--observed-app-source", sha},
		{"--observed-app-at", at},
		{
			"--observed-app-source", sha, "--observed-app-at",
			time.Now().Add(2 * time.Minute).UTC().Format(time.RFC3339),
		},
		{"--observed-app-source", sha, "--observed-app-at", "SECRET invalid date"},
	} {
		var out bytes.Buffer
		args := append(append([]string{}, base...), extra...)
		err := runWithReader(args, &out, read)
		if err == nil || err.Error() != "invalid_runtime_observation" || called != 0 ||
			out.Len() != 0 {
			t.Fatal("invalid runtime observation reached reader")
		}
	}
	t.Setenv("WIKI_DIAG_POSTGRES_DSN", "")
	var out bytes.Buffer
	if err := runWithReader(base, &out, read); err == nil ||
		err.Error() != "diagnostic_database_not_configured" ||
		called != 0 {
		t.Fatal("missing DSN guard failed")
	}
	t.Setenv("WIKI_DIAG_POSTGRES_DSN", "SECRET-private-DSN")
	args := append(
		append([]string{}, base...),
		"--observed-app-source",
		sha,
		"--observed-app-at",
		at,
	)
	if err := runWithReader(args, &out, read); err != nil {
		t.Fatal("valid observation rejected")
	}
	var report repository.WikiSourceDiagnosticReport
	if json.Unmarshal(out.Bytes(), &report) != nil || report.Runtime == nil ||
		report.Runtime.AppSourceSHA != sha ||
		report.Runtime.Provenance != "operator_supplied_not_reverified" ||
		report.Runtime.ObservedAt.Format(time.RFC3339) != at ||
		called != 1 ||
		strings.Contains(out.String(), "SECRET") {
		t.Fatal("runtime provenance or redaction failed")
	}
	out.Reset()
	badReader := func(
		context.Context, string, repository.WikiSourceDiagnosticScope, time.Duration,
	) (repository.WikiSourceDiagnosticReport, error) {
		return repository.WikiSourceDiagnosticReport{}, errors.New("SECRET driver error")
	}
	if err := runWithReader(base, &out, badReader); err == nil ||
		err.Error() != "diagnostic_database_unavailable" ||
		out.Len() != 0 {
		t.Fatal("raw driver error escaped")
	}
}
