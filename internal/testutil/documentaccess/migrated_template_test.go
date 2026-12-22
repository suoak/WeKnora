package documentaccess

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	"github.com/Tencent/WeKnora/internal/types"
	sqliteDriver "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
)

func templateDigest(t *testing.T, path string) [sha256.Size]byte {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	var out [sha256.Size]byte
	copy(out[:], hash.Sum(nil))
	return out
}

func fixturePath(t *testing.T, f *Fixture) string {
	t.Helper()
	var rows []struct{ Name, File string }
	require.NoError(t, f.DB.Raw("PRAGMA database_list").Scan(&rows).Error)
	for _, r := range rows {
		if r.Name == "main" {
			return r.File
		}
	}
	t.Fatal("main SQLite database absent")
	return ""
}

func TestMigratedTemplateFormalParityAndIsolation(t *testing.T) {
	// Both sides run the actual migrator, native SQLite and unchanged Seed.
	direct := NewFresh(t)
	first := NewFromMigratedTemplate(t)
	second := NewFromMigratedTemplate(t)
	value, err := processMigratedTemplate.get()
	require.NoError(t, err)
	originalDigest := templateDigest(t, value.path)
	require.Equal(t, value.sum, originalDigest)
	require.LessOrEqual(t, value.size, migratedTemplateMaxBytes)
	var directSchema, copySchema []struct{ Type, Name, TblName, SQL string }
	query := "SELECT type,name,tbl_name,sql FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type,name"
	require.NoError(t, direct.DB.Raw(query).Scan(&directSchema).Error)
	require.NoError(t, first.DB.Raw(query).Scan(&copySchema).Error)
	require.NotEmpty(t, directSchema)
	require.Equal(t, directSchema, copySchema)
	type state struct {
		Version int64
		Dirty   bool
	}
	var left, right state
	require.NoError(t, direct.DB.Raw("SELECT version,dirty FROM schema_migrations").Scan(&left).Error)
	require.NoError(t, first.DB.Raw("SELECT version,dirty FROM schema_migrations").Scan(&right).Error)
	require.Equal(t, left, right)
	require.False(t, right.Dirty)
	for _, q := range []string{"SELECT id,name,business FROM tenants ORDER BY id", "SELECT id,tenant_id,username FROM users ORDER BY id", "SELECT user_id,tenant_id,role,status FROM tenant_members ORDER BY user_id,tenant_id", "SELECT id,tenant_id,knowledge_base_id,title,channel FROM knowledges ORDER BY id"} {
		var a, b []map[string]any
		require.NoError(t, direct.DB.Raw(q).Scan(&a).Error)
		require.NoError(t, first.DB.Raw(q).Scan(&b).Error)
		require.Equal(t, a, b)
	}
	for _, f := range []*Fixture{direct, first, second} {
		pool, err := f.DB.DB()
		require.NoError(t, err)
		require.Equal(t, 1, pool.Stats().MaxOpenConnections)
		var fk, busy int
		var journal string
		require.NoError(t, f.DB.Raw("PRAGMA foreign_keys").Scan(&fk).Error)
		require.NoError(t, f.DB.Raw("PRAGMA busy_timeout").Scan(&busy).Error)
		require.NoError(t, f.DB.Raw("PRAGMA journal_mode").Scan(&journal).Error)
		require.Equal(t, 1, fk)
		require.Equal(t, 5000, busy)
		require.Equal(t, "delete", journal)
		for _, c := range []struct {
			user, kb, doc string
			allowed       bool
		}{{"B", "public-kb", "public-doc", true}, {"B", "public-kb", "denied-doc", false}, {"D", "private-kb", "sensitive", true}, {"B", "private-kb", "sensitive", false}} {
			grant, err := f.Reader.Authorize(Web(c.user, 99), c.kb, c.doc, types.DocumentRead)
			if c.allowed {
				require.NoError(t, err)
				require.NotNil(t, grant)
			} else {
				require.ErrorIs(t, err, access.ErrForbidden)
				require.Nil(t, grant)
			}
		}
		_, err = repository.NewKnowledgeRepository(f.DB).GetKnowledgeByIDOnly(Web("B", 99), "no-such-document")
		require.ErrorIs(t, err, repository.ErrKnowledgeNotFound)
		err = f.DB.Exec("INSERT INTO tenants(id,name,business) VALUES(99,'duplicate','synthetic')").Error
		var native sqliteDriver.Error
		require.ErrorAs(t, err, &native)
		require.Equal(t, sqliteDriver.ErrConstraintPrimaryKey, native.ExtendedCode)
	}
	a, err := first.DB.DB()
	require.NoError(t, err)
	b, err := second.DB.DB()
	require.NoError(t, err)
	require.NotSame(t, a, b)
	aPath, bPath := fixturePath(t, first), fixturePath(t, second)
	require.NotEqual(t, aPath, bPath)
	require.NotEqual(t, value.path, aPath)
	aInfo, err := os.Stat(aPath)
	require.NoError(t, err)
	bInfo, err := os.Stat(bPath)
	require.NoError(t, err)
	require.False(t, os.SameFile(aInfo, bInfo))
	require.NoError(t, first.DB.Exec("UPDATE knowledges SET title='private-copy-mutation' WHERE id='public-doc'").Error)
	var title string
	require.NoError(t, second.DB.Raw("SELECT title FROM knowledges WHERE id='public-doc'").Scan(&title).Error)
	require.Equal(t, PublicText, title)
	require.NoError(t, a.Close())
	require.NoError(t, os.Remove(aPath))
	require.Equal(t, originalDigest, templateDigest(t, value.path))
	// The immutable base contains no application fixture rows from Seed.
	empty, err := sql.Open("sqlite3", value.path)
	require.NoError(t, err)
	var synthetic int
	require.NoError(t, empty.QueryRow("SELECT COUNT(*) FROM users WHERE id IN ('A','B','C','D')").Scan(&synthetic))
	require.Zero(t, synthetic)
	require.NoError(t, empty.Close())
	t.Run("survives_first_fixture_cleanup", func(t *testing.T) {
		f := NewFromMigratedTemplate(t)
		require.NoError(t, f.DB.Raw("SELECT title FROM knowledges WHERE id='public-doc'").Scan(&title).Error)
		require.Equal(t, PublicText, title)
	})
	require.Equal(t, originalDigest, templateDigest(t, value.path))
}

func TestMigratedTemplateConcurrentDistinctCopies(t *testing.T) {
	value, err := processMigratedTemplate.get()
	require.NoError(t, err)
	before := templateDigest(t, value.path)
	t.Run("copies", func(t *testing.T) {
		for i := 0; i < 4; i++ {
			t.Run(string(rune('A'+i)), func(t *testing.T) {
				t.Parallel()
				f := NewFromMigratedTemplate(t)
				require.NoError(t, f.DB.Exec("UPDATE tenants SET business='owned-mutation' WHERE id=99").Error)
				var n int64
				require.NoError(t, f.DB.Raw("SELECT COUNT(*) FROM knowledges WHERE id='public-doc'").Scan(&n).Error)
				require.EqualValues(t, 1, n)
			})
		}
	})
	require.Equal(t, before, templateDigest(t, value.path))
}

func TestMigratedTemplateFailuresDoNotFallbackOrAdopt(t *testing.T) {
	cwd, err := os.Getwd()
	require.NoError(t, err)
	parent := t.TempDir()
	missing := filepath.Join(parent, "not-created")
	t.Setenv("GOTMPDIR", missing)
	var failed migratedTemplateCache
	value, firstErr := failed.get()
	require.ErrorIs(t, firstErr, os.ErrNotExist)
	require.Empty(t, value.path)
	t.Setenv("GOTMPDIR", parent)
	value, secondErr := failed.get()
	require.Same(t, firstErr, secondErr)
	require.Empty(t, value.path)
	after, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, cwd, after)
	// Closed copy failures are consistency units, never fabricated DB authority.
	source := filepath.Join(parent, "consistency-only.bin")
	require.NoError(t, os.WriteFile(source, []byte("original"), 0600))
	fake := migratedTemplate{path: source, size: 8, sum: sha256.Sum256([]byte("original"))}
	require.NoError(t, os.WriteFile(source, []byte("tampered"), 0600))
	require.Error(t, copyMigratedTemplate(fake, filepath.Join(parent, "corrupt-copy")))
	require.NoError(t, os.Remove(source))
	require.ErrorIs(t, copyMigratedTemplate(fake, filepath.Join(parent, "missing-copy")), os.ErrNotExist)
	_, err = os.Stat(missing)
	require.True(t, errors.Is(err, os.ErrNotExist), "failed initialization did not create/adopt a replacement")
}

// A bounded self-test process gets its own private once. The parent validation
// still uses monitored explicit task temp; the child clears only GOTMPDIR to
// exercise standard helper invocation below the same ordinary TEMP/TMP.
func TestMigratedTemplateUnsetGOTMPDIRUsesFreshDefault(t *testing.T) {
	const childFlag = "DOCUMENTACCESS_TEMPLATE_DEFAULT_CHILD"
	if os.Getenv(childFlag) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMigratedTemplateUnsetGOTMPDIRUsesFreshDefault$", "-test.count=1", "-test.timeout=120s")
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "GOTMPDIR=") && !strings.HasPrefix(entry, childFlag+"=") {
				cmd.Env = append(cmd.Env, entry)
			}
		}
		cmd.Env = append(cmd.Env, "GOTMPDIR=", childFlag+"=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "ordinary helper child: %s", output)
		return
	}
	require.Empty(t, os.Getenv("GOTMPDIR"))
	cwd, err := os.Getwd()
	require.NoError(t, err)
	f := NewFromMigratedTemplate(t)
	value, err := processMigratedTemplate.get()
	require.NoError(t, err)
	parent, err := filepath.Abs(os.TempDir())
	require.NoError(t, err)
	parent, err = filepath.EvalSymlinks(parent)
	require.NoError(t, err)
	require.Equal(t, filepath.Clean(parent), filepath.Dir(filepath.Dir(value.path)))
	require.NotEqual(t, value.path, fixturePath(t, f))
	grant, err := f.Reader.Authorize(Web("B", 99), "public-kb", "public-doc", types.DocumentRead)
	require.NoError(t, err)
	require.NotNil(t, grant)
	after, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, cwd, after)
	require.Equal(t, value.sum, templateDigest(t, value.path))
}

func TestMigratedTemplateNewIsolationAndNoSeed(t *testing.T) {
	first := New(t)
	second := New(t)
	require.NoError(t, first.DB.Exec("UPDATE knowledges SET title='isolated-a' WHERE id='public-doc'").Error)
	var title string
	require.NoError(t, second.DB.Raw("SELECT title FROM knowledges WHERE id='public-doc'").Scan(&title).Error)
	require.Equal(t, PublicText, title, "parallel fixtures must not share mutable rows")
	a, err := first.DB.DB()
	require.NoError(t, err)
	b, err := second.DB.DB()
	require.NoError(t, err)
	require.NotSame(t, a, b, "fixtures must never share a connection pool")
	require.NotEqual(t, fixturePath(t, first), fixturePath(t, second))
}
