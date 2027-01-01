package reparseversion

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

type syntheticPGSettings struct {
	Port, Password, LegacyDSN string
	Environment               []string
}

func syntheticPGConfig(s syntheticPGSettings) (*pgx.ConnConfig, error) {
	// No arbitrary DSN, libpq environment, service file, Unix socket, DNS or
	// alternate-host resolution is accepted, even before a lazy SQL opener.
	if s.LegacyDSN != "" {
		return nil, errors.New("DSN overrides are forbidden")
	}
	for _, entry := range append(os.Environ(), s.Environment...) {
		if strings.HasPrefix(strings.ToUpper(strings.SplitN(entry, "=", 2)[0]), "PG") {
			return nil, errors.New("libpq environment is forbidden")
		}
	}
	port, err := strconv.ParseUint(s.Port, 10, 16)
	if err != nil || port < 1024 || strconv.FormatUint(port, 10) != s.Port || len(s.Password) < 16 || len(s.Password) > 128 {
		return nil, errors.New("invalid synthetic connection fields")
	}
	uri := url.URL{Scheme: "postgres", Host: net.JoinHostPort("127.0.0.1", s.Port), Path: "/reparseversion_synthetic", User: url.UserPassword("postgres", s.Password), RawQuery: "sslmode=disable&connect_timeout=3"}
	config, err := pgx.ParseConfig(uri.String())
	if err != nil {
		return nil, errors.New("invalid synthetic driver configuration")
	}
	if config.Host != "127.0.0.1" || config.Port != uint16(port) || config.Database != "reparseversion_synthetic" || config.User != "postgres" || config.Password != s.Password || config.TLSConfig != nil || len(config.Fallbacks) != 0 || len(config.RuntimeParams) != 0 || config.ValidateConnect != nil {
		return nil, errors.New("unexpected effective driver target or fallback")
	}
	config.Fallbacks = nil
	config.ConnectTimeout = 3 * time.Second
	address := net.JoinHostPort("127.0.0.1", s.Port)
	config.LookupFunc = func(_ context.Context, host string) ([]string, error) {
		if host != "127.0.0.1" {
			return nil, errors.New("lookup target rejected")
		}
		return []string{"127.0.0.1"}, nil
	}
	config.DialFunc = func(ctx context.Context, network, target string) (net.Conn, error) {
		if network != "tcp" || target != address {
			return nil, errors.New("dial target rejected")
		}
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", address)
	}
	return config, nil
}

func openSyntheticPG(s syntheticPGSettings, open func(*pgx.ConnConfig) *sql.DB) (*sql.DB, error) {
	config, err := syntheticPGConfig(s)
	if err != nil {
		return nil, err
	}
	return open(config), nil
}

func TestRevisionPGGuardRejectsBeforeOpen(t *testing.T) {
	password := strings.Repeat("x", 32)
	cases := []syntheticPGSettings{
		{LegacyDSN: "postgres://postgres@127.0.0.1:5432/reparseversion_synthetic?host=192.0.2.1&database=production"},
		{LegacyDSN: "postgres://postgres@127.0.0.1:5432/reparseversion_synthetic?port=5433"},
		{Port: "5432", Password: password, Environment: []string{"PGHOST=192.0.2.1"}},
		{Port: "5432", Password: password, Environment: []string{"PGSERVICE=other"}},
		{Port: "5432", Password: password, Environment: []string{"PGOPTIONS=-c search_path=public"}},
		{Port: "5432,5433", Password: password}, {Port: "5432", Password: ""},
		{Port: "05432", Password: password}, {Port: "0", Password: password}, {Port: "65536", Password: password},
		{Port: "5432", Password: password, Environment: []string{"PGPASSFILE=other"}},
		{Port: "5432", Password: password, Environment: []string{"PGHOSTADDR=192.0.2.1"}},
		{Port: "5432", Password: password, Environment: []string{"PGTARGETSESSIONATTRS=read-write"}},
	}
	for i, s := range cases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			calls := 0
			_, err := openSyntheticPG(s, func(*pgx.ConnConfig) *sql.DB { calls++; return nil })
			if err == nil || calls != 0 {
				t.Fatalf("guard did not fail before open: err=%v calls=%d", err, calls)
			}
		})
	}
}

func TestRevisionPGFinalConfigurationHasNoFallback(t *testing.T) {
	config, err := syntheticPGConfig(syntheticPGSettings{Port: "5432", Password: strings.Repeat("x", 32)})
	if err != nil {
		t.Fatal(err)
	}
	if config.Host != "127.0.0.1" || config.Port != 5432 || config.Database != "reparseversion_synthetic" || len(config.Fallbacks) != 0 || config.TLSConfig != nil || len(config.RuntimeParams) != 0 {
		t.Fatal("effective target changed")
	}
	for _, target := range []struct{ network, address string }{{"tcp", "192.0.2.1:5432"}, {"tcp", "127.0.0.1:5433"}, {"unix", "/tmp/.s.PGSQL.5432"}} {
		if conn, err := config.DialFunc(context.Background(), target.network, target.address); err == nil || conn != nil {
			t.Fatal("dial override accepted")
		}
	}
	if _, err := config.LookupFunc(context.Background(), "localhost"); err == nil {
		t.Fatal("DNS fallback accepted")
	}
}
