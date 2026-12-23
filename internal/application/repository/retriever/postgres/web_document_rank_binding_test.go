package postgres

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

func TestWebRankPostgresIntegerProjectionCodec(t *testing.T) {
	codecs := pgtype.NewMap()
	// PostgreSQL describes an untyped SELECT $1 target as text. This is a
	// client-side failure, so no server SQLSTATE accompanies the failed rank.
	_, err := codecs.Encode(pgtype.TextOID, pgtype.TextFormatCode, int64(2), nil)
	require.Error(t, err)

	// CAST($1 AS bigint) supplies the integer OID before pgx encodes the value.
	encoded, err := codecs.Encode(pgtype.Int8OID, pgtype.BinaryFormatCode, int64(2), nil)
	require.NoError(t, err)
	var owner uint64
	require.NoError(t, codecs.Scan(pgtype.Int8OID, pgtype.BinaryFormatCode, encoded, &owner))
	require.EqualValues(t, 2, owner)
}
