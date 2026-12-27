// Package pgfixtureguard refuses ambiguous/operator PostgreSQL configurations
// before test fixture connections or DDL. It is not application configuration.
package pgfixtureguard

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Database is the single disposable CI database admitted for this fixture.
const Database = "synthetic_business_data_test"

// OptIn is separate from the DSN so an inherited operator DSN is not consent.
const OptIn = "BUSINESSDATA_PHASE1_FIXTURE_OPT_IN"

// ErrUnsafe is fixed and never includes a DSN, password or server identity.
var ErrUnsafe = errors.New("synthetic PostgreSQL fixture refused")

// OperatorVariables must be absent; this fixture has exactly one explicit DSN
// and must not inherit a service/passfile, alternate target or operator URL.
var OperatorVariables = []string{
	"DATABASE_URL", "POSTGRES_DSN", "PGDSN", "PGSERVICE", "PGSERVICEFILE",
	"PGHOST", "PGHOSTADDR", "PGPORT", "PGDATABASE", "PGUSER", "PGPASSWORD", "PGPASSFILE",
}

// Parse admits only opt-in, literal loopback TCP, a dedicated *_test database,
// an explicit synthetic postgres login and the controlled local service port.
// Parsing is pure with respect to connections; no network or DDL is attempted.
func Parse(dsn, optIn string, operator map[string]string) (*pgx.ConnConfig, error) {
	if optIn != "1" {
		return nil, ErrUnsafe
	}
	for _, name := range OperatorVariables {
		if operator[name] != "" {
			return nil, ErrUnsafe
		}
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") ||
		u.User == nil || u.User.Username() != "postgres" || u.Path != "/"+Database ||
		u.Fragment != "" || u.Opaque != "" || u.Port() != "5432" {
		return nil, ErrUnsafe
	}
	ip := net.ParseIP(u.Hostname())
	password, supplied := u.User.Password()
	if ip == nil || !ip.IsLoopback() || !supplied || password == "" {
		return nil, ErrUnsafe
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query) != 1 || len(query["sslmode"]) != 1 || query.Get("sslmode") != "disable" {
		return nil, ErrUnsafe
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || cfg.Host != u.Hostname() || cfg.Port != 5432 || cfg.Database != Database ||
		cfg.User != "postgres" || cfg.Password != password || len(cfg.Fallbacks) != 0 || cfg.TLSConfig != nil {
		return nil, ErrUnsafe
	}
	cfg.ConnectTimeout = 5 * time.Second
	return cfg, nil
}

// VerifyConnection checks the authenticated server session before any DDL.
// A local Docker port may map to a non-loopback server address, so endpoint
// safety is established by Parse and database/login identity by this query.
func VerifyConnection(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return ErrUnsafe
	}
	var database, user, session string
	var tcp bool
	if err := db.QueryRowContext(ctx, `SELECT current_database(),current_user,session_user,
inet_server_addr() IS NOT NULL`).Scan(&database, &user, &session, &tcp); err != nil ||
		database != Database || user != "postgres" || session != "postgres" || !tcp {
		return ErrUnsafe
	}
	return nil
}

// PrivateDatabase owns only a generated schema, never public or a database.
// Its DSN is credential material and must remain in process, never logged.
type PrivateDatabase struct {
	db     *sql.DB
	admin  *sql.DB
	schema string
	dsn    string
}

// DB returns the pool whose search_path contains only this fixture schema.
func (p *PrivateDatabase) DB() *sql.DB { return p.db }

// ScopedDSN supplies the same private schema to the bounded business pool.
func (p *PrivateDatabase) ScopedDSN() string { return p.dsn }

// String never renders connection material.
func (*PrivateDatabase) String() string { return "private synthetic PostgreSQL fixture" }

// GoString also redacts connection material in diagnostic formatting.
func (*PrivateDatabase) GoString() string { return "private synthetic PostgreSQL fixture" }

// OpenPrivate verifies target and authenticated identity, then creates a unique
// schema. It never drops public, creates a database or installs an extension.
func OpenPrivate(ctx context.Context, dsn, optIn string, operator map[string]string) (*PrivateDatabase, error) {
	cfg, err := Parse(dsn, optIn, operator)
	if err != nil {
		return nil, err
	}
	admin := stdlib.OpenDB(*cfg)
	admin.SetMaxOpenConns(1)
	if err := VerifyConnection(ctx, admin); err != nil {
		_ = admin.Close()
		return nil, ErrUnsafe
	}
	schema := "phase1_fixture_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+quoted); err != nil {
		_ = admin.Close()
		return nil, ErrUnsafe
	}
	p := &PrivateDatabase{admin: admin, schema: schema}
	cfg.RuntimeParams["search_path"] = schema
	p.db = stdlib.OpenDB(*cfg)
	p.db.SetMaxOpenConns(4)
	p.db.SetMaxIdleConns(1)
	var current string
	if err := p.db.QueryRowContext(ctx, "SELECT current_schema()").Scan(&current); err != nil || current != schema {
		_ = p.Close()
		return nil, ErrUnsafe
	}
	u, err := url.Parse(dsn)
	if err != nil {
		_ = p.Close()
		return nil, ErrUnsafe
	}
	q := u.Query()
	q.Set("search_path", schema)
	q.Set("connect_timeout", "5")
	u.RawQuery = q.Encode()
	p.dsn = u.String()
	return p, nil
}

// Close removes exactly the generated schema after rechecking server identity.
// Business pools using ScopedDSN must be closed first by the fixture owner.
func (p *PrivateDatabase) Close() error {
	if p == nil || p.admin == nil {
		return nil
	}
	if p.db != nil {
		_ = p.db.Close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	defer func() { _ = p.admin.Close() }()
	if VerifyConnection(ctx, p.admin) != nil {
		return ErrUnsafe
	}
	if _, err := p.admin.ExecContext(ctx, "DROP SCHEMA "+pgx.Identifier{p.schema}.Sanitize()+" CASCADE"); err != nil {
		return ErrUnsafe
	}
	return nil
}
