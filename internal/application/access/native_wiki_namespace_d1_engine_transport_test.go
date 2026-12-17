package access_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

const (
	d1EngineChildEnv     = "WEKNORA_D1_ENGINE_CHILD"
	d1EngineMarker       = "D1_ENGINE_CHILD_RECEIPT:"
	d1EnginePayloadBytes = 8 << 20
	d1EngineHeapBytes    = 4 << 20
	d1EngineFileBytes    = 32 << 20
	d1EngineLogBytes     = 1 << 20
)

type d1EngineReceipt struct {
	Case                                                               string
	PayloadBytes, HeapBytes, FileBytes                                 int64
	StorageClass                                                       string
	Queries, DriverQueries, RegisteredRows, HeaderCount, MaterialCount uint64
	Lifetimes                                                          uint8
	Observed                                                           int
	OldSQLiteCode                                                      int
	Elapsed                                                            string
}

// Bounds captured child output without blocking its pipe or hiding overflow.
type d1EngineOutput struct {
	bytes.Buffer
	overflow bool
}

func (b *d1EngineOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := d1EngineLogBytes - b.Len()
	if len(p) > remaining {
		b.overflow = true
		p = p[:remaining]
	}
	_, _ = b.Buffer.Write(p)
	return n, nil
}

func TestD1EngineBoundedChildren(t *testing.T) {
	for _, name := range []string{"user_text_nul", "user_blob_invalid", "kb_text_nul", "document_blob_invalid", "small_full_namespace"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestD1EngineChild$", "-test.v", "-test.count=1", "-test.timeout=80s")
			cmd.Env = append(os.Environ(), d1EngineChildEnv+"="+name)
			cmd.WaitDelay = 5 * time.Second
			var output d1EngineOutput
			cmd.Stdout = &output
			cmd.Stderr = &output
			started := time.Now()
			err := cmd.Run() // CommandContext cancels only this child; Run reaps it.
			require.NoError(t, err, "case=%s elapsed=%s child output:\n%s", name, time.Since(started), output.String())
			require.NoError(t, ctx.Err())
			require.False(t, output.overflow, "bounded child log exceeded1MiB")
			require.Contains(t, output.String(), "--- PASS: TestD1EngineChild")
			var receipts []d1EngineReceipt
			for _, line := range strings.Split(output.String(), "\n") {
				if strings.HasPrefix(line, d1EngineMarker) {
					var r d1EngineReceipt
					require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, d1EngineMarker)), &r))
					receipts = append(receipts, r)
				}
			}
			require.Len(t, receipts, 1, "parent must observe exactly one completed actual child receipt")
			require.Equal(t, name, receipts[0].Case)
			require.EqualValues(t, d1EngineHeapBytes, receipts[0].HeapBytes)
			t.Logf("child_exit=0 parent_elapsed=%s log_bytes=%d receipt=%+v", time.Since(started), output.Len(), receipts[0])
		})
	}
}

// Direct invocation is a helper Skip, not product acceptance; only the parent
// owns the finite child set. SQLite hard_heap_limit limits SQLite's allocator,
// not Go allocations, RSS, CPU or whole-process memory.
func TestD1EngineChild(t *testing.T) {
	name := os.Getenv(d1EngineChildEnv)
	if name == "" {
		t.Skip("isolated child only; TestD1EngineBoundedChildren owns execution")
	}
	require.Contains(t, []string{"user_text_nul", "user_blob_invalid", "kb_text_nul", "document_blob_invalid", "small_full_namespace"}, name)
	f := n1Real(t, true) // Actual migrated schema/services and all original guards.
	pool, err := f.db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	r := d1EngineReceipt{Case: name}
	kind := types.NativeWikiNamespaceD1User
	table, column, id := "users", "email", "B"
	switch name {
	case "kb_text_nul":
		table, column, id = "knowledge_bases", "name", "public-kb"
		kind = types.NativeWikiNamespaceD1KnowledgeBase
	case "document_blob_invalid":
		table, column, id = "knowledges", "title", "public-doc"
		kind = types.NativeWikiNamespaceD1Document
	}
	if name != "small_full_namespace" {
		// Populate before applying the engine cap; payload references do not
		// escape this block. Fixture size and storage type are checked in SQL.
		func() {
			var payload any
			if strings.Contains(name, "text") {
				payload = strings.Repeat("界\x00", d1EnginePayloadBytes/4)
			} else {
				payload = bytes.Repeat([]byte{0xff, 0, 0xfe, 0x80}, d1EnginePayloadBytes/4)
			}
			require.NoError(t, f.db.Exec("UPDATE "+table+" SET "+column+"=? WHERE id=?", payload, id).Error)
		}()
		require.NoError(t, f.db.Raw("SELECT octet_length("+column+"),typeof("+column+") FROM "+table+" WHERE id=?", id).Row().Scan(&r.PayloadBytes, &r.StorageClass))
		require.EqualValues(t, d1EnginePayloadBytes, r.PayloadBytes)
		if strings.Contains(name, "text") {
			require.Equal(t, "text", r.StorageClass)
		} else {
			require.Equal(t, "blob", r.StorageClass)
		}
	}
	var databaseList []struct{ Name, File string }
	require.NoError(t, f.db.Raw("PRAGMA database_list").Scan(&databaseList).Error)
	for _, row := range databaseList {
		if row.Name == "main" {
			info, e := os.Stat(row.File)
			require.NoError(t, e)
			r.FileBytes = info.Size()
		}
	}
	require.Positive(t, r.FileBytes)
	require.LessOrEqual(t, r.FileBytes, int64(d1EngineFileBytes))
	require.NoError(t, f.db.Exec("PRAGMA shrink_memory").Error)
	require.NoError(t, f.db.Exec("PRAGMA hard_heap_limit="+strconv.Itoa(d1EngineHeapBytes)).Error)
	require.NoError(t, f.db.Raw("PRAGMA hard_heap_limit").Row().Scan(&r.HeapBytes))
	require.EqualValues(t, d1EngineHeapBytes, r.HeapBytes)
	started := time.Now()
	h, readErr := access.NewNativeWikiD1ForTest(f.db, f.ctx, "public-kb", []string{"public-doc"})
	require.NotNil(t, h)
	defer func() { _ = h.Abort(readErr) }()
	if name == "small_full_namespace" {
		require.NoError(t, readErr)
		require.Zero(t, h.OriginalObservedCount())
		require.NoError(t, h.Check())
		require.Zero(t, h.OriginalObservedCount())
		require.NoError(t, h.Complete())
		require.Equal(t, 1, h.OriginalObservedCount())
		require.Equal(t, uint8(3), h.D1Result().Lifetimes)
	} else {
		var budget *types.WikiMetadataReadBudgetError
		require.ErrorAs(t, readErr, &budget, "direct-column D1 header must budget-refuse, not SQLITE_NOMEM")
		require.Zero(t, h.OriginalObservedCount())
		require.Positive(t, h.D1Result().Headers[kind])
		require.Zero(t, h.D1Result().Materials[kind], "large outer value must not reach model hydration/material")
	}
	require.True(t, h.Released())
	require.Zero(t, pool.Stats().InUse)
	result := h.D1Result()
	r.Queries, r.DriverQueries, r.RegisteredRows = result.Queries, result.DriverQueries, result.RegisteredRows
	r.HeaderCount, r.MaterialCount = result.Headers[kind], result.Materials[kind]
	r.Lifetimes, r.Observed = result.Lifetimes, h.OriginalObservedCount()
	require.Equal(t, r.Queries, r.DriverQueries)
	require.Equal(t, r.DriverQueries, r.RegisteredRows)
	r.Elapsed = time.Since(started).String()
	require.Less(t, time.Since(started), 2*time.Second, "original product deadline remains unchanged")
	if name != "small_full_namespace" {
		// Comparison is confined to this bounded child, AFTER the genuine D1
		// refusal and owner release. It is not a replacement D1 header.
		var oldBytes int64
		oldErr := f.db.Raw("SELECT length(CAST("+column+" AS BLOB)) FROM "+table+" WHERE id=?", id).Row().Scan(&oldBytes)
		var sqliteErr sqlite3.Error
		require.True(t, errors.As(oldErr, &sqliteErr), "actual old CAST must return sqlite3.Error, got %T: %v", oldErr, oldErr)
		require.Equal(t, sqlite3.ErrNomem, sqliteErr.Code, "observed engine allocation failure, not fabricated OOM")
		r.OldSQLiteCode = int(sqliteErr.Code)
	}
	encoded, err := json.Marshal(r)
	require.NoError(t, err)
	fmt.Println(d1EngineMarker + string(encoded))
}
