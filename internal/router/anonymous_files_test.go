package router

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type protectDuringFileRead struct {
	io.Reader
	protect func()
}

func (r *protectDuringFileRead) Read(buffer []byte) (int, error) {
	n, err := r.Reader.Read(buffer)
	r.protect()
	return n, err
}

func (r *protectDuringFileRead) Close() error { return nil }

func TestAssetAnonymousStreamClearsBytesWhenObjectGainsProtection(t *testing.T) {
	protected := false
	denied := errors.New("object gained protected owner")
	reader := guardAnonymousFileReader(&protectDuringFileRead{
		Reader: strings.NewReader("protected-content"), protect: func() { protected = true },
	}, func() error {
		if protected {
			return denied
		}
		return nil
	})
	buffer := make([]byte, 32)
	n, err := reader.Read(buffer)
	require.Zero(t, n)
	require.ErrorIs(t, err, denied)
	require.Equal(t, make([]byte, len(buffer)), buffer)
}
