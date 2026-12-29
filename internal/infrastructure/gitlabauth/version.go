package gitlabauth

import (
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
)

func verifyContentVersion(header http.Header, expected string) error {
	if expected == "" {
		return nil // Existing non-Web callers retain their original contract.
	}
	decoded, err := hex.DecodeString(expected)
	if err != nil || len(decoded) != 32 {
		return errors.New("GitLab stored content version unavailable")
	}
	actual := header.Get("X-Gitlab-Content-Sha256")
	if len(actual) != 64 || !strings.EqualFold(actual, expected) {
		return errors.New("GitLab current readable content version differs or is unavailable")
	}
	return nil
}
