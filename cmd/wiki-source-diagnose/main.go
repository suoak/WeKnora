// wiki-source-diagnose is an operator-only, metadata-only, read-only diagnostic.
package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime/debug"
	"time"

	"github.com/Tencent/WeKnora/internal/application/repository"
	_ "github.com/jackc/pgx/v5/stdlib"
)

type diagnosticReader func(
	context.Context, string, repository.WikiSourceDiagnosticScope, time.Duration,
) (repository.WikiSourceDiagnosticReport, error)

func run(args []string, stdout io.Writer) error {
	return runWithReader(args, stdout, readDiagnosticDatabase)
}

func runWithReader(args []string, stdout io.Writer, read diagnosticReader) error {
	fs := flag.NewFlagSet("wiki-source-diagnose", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	tenant := fs.Uint64("tenant", 0, "exact owning tenant")
	kb := fs.String("kb", "", "exact KB UUID")
	source := fs.String("source", "", "exact source UUID")
	deadline := fs.Duration("deadline", 8*time.Second, "read timeout, maximum 8s")
	runtimeSHA := fs.String(
		"observed-app-source",
		"",
		"operator-observed full App source SHA, optional",
	)
	runtimeAt := fs.String(
		"observed-app-at",
		"",
		"operator observation timestamp RFC3339, required with App source",
	)
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		return errors.New("invalid_arguments")
	}
	scope := repository.WikiSourceDiagnosticScope{Tenant: *tenant, KB: *kb, Source: *source}
	if !scope.Valid() || *deadline <= 0 || *deadline > 8*time.Second {
		return errors.New("invalid_scope_or_bounds")
	}
	var runtime *repository.WikiSourceDiagnosticRuntime
	if *runtimeSHA != "" || *runtimeAt != "" {
		decoded, decodeErr := hex.DecodeString(*runtimeSHA)
		observed, timeErr := time.Parse(time.RFC3339, *runtimeAt)
		if decodeErr != nil || len(decoded) != 20 || timeErr != nil ||
			observed.After(time.Now().Add(time.Minute)) {
			return errors.New("invalid_runtime_observation")
		}
		runtime = &repository.WikiSourceDiagnosticRuntime{
			AppSourceSHA: *runtimeSHA,
			ObservedAt:   observed.UTC(),
			Provenance:   "operator_supplied_not_reverified",
		}
	}
	dsn := os.Getenv("WIKI_DIAG_POSTGRES_DSN")
	if dsn == "" {
		return errors.New("diagnostic_database_not_configured")
	}
	result, err := read(context.Background(), dsn, scope, *deadline)
	if err != nil {
		return errors.New("diagnostic_database_unavailable")
	}
	result.Runtime = runtime
	result.SourceSHA = "unknown"
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && len(setting.Value) == 40 {
				result.SourceSHA = setting.Value
			}
			if setting.Key == "vcs.modified" {
				v := setting.Value == "true"
				result.SourceModified = &v
			}
		}
	}
	if err = json.NewEncoder(stdout).Encode(result); err != nil {
		return errors.New("diagnostic_output_failed")
	}
	if result.Status != "observed" {
		return errors.New("diagnostic_incomplete")
	}
	return nil
}

func readDiagnosticDatabase(
	ctx context.Context,
	dsn string,
	scope repository.WikiSourceDiagnosticScope,
	deadline time.Duration,
) (repository.WikiSourceDiagnosticReport, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return repository.WikiSourceDiagnosticReport{}, errors.New(
			"diagnostic_database_unavailable",
		)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return repository.DiagnoseWikiSource(ctx, db, scope, deadline), nil
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
