// Package prbmanifest contains the isolated PR-B test resource contract only.
package prbmanifest

import (
	"errors"
	"net"
	"net/url"
	"regexp"
	"strconv"
)

// PostgresDSNEnv names the isolated PostgreSQL test connection variable.
const PostgresDSNEnv = "PRB_MANIFEST_TEST_POSTGRES_DSN"

var testDatabase = regexp.MustCompile(`^[a-z][a-z0-9_]{0,54}_test$`)

// ValidateDSN never embeds parser errors or input in an error. Even malformed
// credentials must not reach logs, test JSON, reports or CI artifacts.
func ValidateDSN(raw string) error {
	deny := errors.New("PR-B requires an explicit loopback PostgreSQL URL for an isolated *_test database")
	u, err := url.Parse(raw)
	if err != nil || u == nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Opaque != "" ||
		u.Fragment != "" ||
		u.User == nil ||
		u.User.Username() == "" {
		return deny
	}
	password, ok := u.User.Password()
	if !ok || password == "" {
		return deny
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil || !ip.IsLoopback() {
		return deny
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return deny
	}
	if len(u.Path) < 2 || u.Path[0] != '/' || !testDatabase.MatchString(u.Path[1:]) {
		return deny
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query) == 0 {
		return deny
	}
	for key, values := range query {
		if len(values) != 1 {
			return deny
		}
		switch key {
		case "sslmode":
			if values[0] != "disable" {
				return deny
			}
		case "connect_timeout":
			seconds, err := strconv.Atoi(values[0])
			if err != nil || seconds < 1 || seconds > 10 {
				return deny
			}
		default:
			return deny
		}
	}
	if query.Get("sslmode") != "disable" || query.Get("connect_timeout") == "" {
		return deny
	}
	return nil
}
