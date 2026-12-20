package documentaccess

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Tencent/WeKnora/internal/database"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const migratedTemplateMaxBytes int64 = 64 << 20

// Only completed file metadata is retained, never a DB, Tx, service, scope or
// proof. Its fresh private directory belongs to this test process/task (not
// the first subtest's Cleanup) and remains for task-owned cleanup after exit.
// SHA-256 checks copy consistency; it is not authentication/source authority.
type (
	migratedTemplate struct {
		path string
		size int64
		sum  [sha256.Size]byte
	}
	migratedTemplateCache struct {
		once  sync.Once
		value migratedTemplate
		err   error
	}
)

var processMigratedTemplate migratedTemplateCache

func (c *migratedTemplateCache) get() (migratedTemplate, error) {
	c.once.Do(func() {
		c.err = errors.New("migrated template initialization did not complete")
		c.value, c.err = createMigratedTemplate()
	})
	return c.value, c.err
}

// NewFromMigratedTemplate uses all actual migrations once per test process,
// then copies the closed empty database into each fixture's own distinct file.
// GOTMPDIR, or the ordinary os.TempDir when unset, chooses only a fresh
// allocation parent, never an adopted DB.
// New and Seed remain unchanged and available for migration-specific tests.
func NewFromMigratedTemplate(t *testing.T) *Fixture {
	t.Helper()
	template, err := processMigratedTemplate.get()
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "business.sqlite")
	require.NoError(t, copyMigratedTemplate(template, path))
	db, err := gorm.Open(sqlite.Open(path+"?_foreign_keys=on&_busy_timeout=5000"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = conn.Close() })
	return Seed(t, db)
}

func createMigratedTemplate() (value migratedTemplate, err error) {
	cwd, err := os.Getwd()
	if err != nil {
		return value, err
	}
	root := cwd
	for {
		if _, statErr := os.Stat(filepath.Join(root, "go.mod")); statErr == nil {
			break
		}
		parent := filepath.Dir(root)
		if parent == root {
			return value, errors.New("migration repository root not found")
		}
		root = parent
	}
	parent := os.Getenv("GOTMPDIR")
	explicitParent := parent != ""
	if !explicitParent {
		parent = os.TempDir()
	}
	absolute, err := filepath.Abs(parent)
	if err != nil {
		return value, err
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return value, err
	}
	if explicitParent && filepath.Clean(resolved) != filepath.Clean(absolute) {
		return value, errors.New("migrated template parent redirects")
	}
	// Ordinary platform temp paths can use system directory aliases (for
	// example /var on macOS). Allocate under the resolved actual directory.
	absolute = resolved
	info, err := os.Lstat(absolute)
	if err != nil {
		return value, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return value, errors.New("migrated template parent is not a plain directory")
	}
	dir, err := os.MkdirTemp(absolute, "documentaccess-migrated-template-")
	if err != nil {
		return value, err
	}
	path := filepath.Join(dir, "empty.sqlite")
	if err = os.Chdir(root); err != nil {
		return value, err
	}
	defer func() { err = errors.Join(err, os.Chdir(cwd)) }()
	// The existing migrator's deferred Close finishes before this call returns.
	if err = database.RunMigrationsWithOptions("sqlite3://unused", database.MigrationOptions{SQLiteDBPath: path}); err != nil {
		return value, err
	}
	// Reopen with the same native driver to check persisted completion and join
	// its own close error before publishing. No durability/journal PRAGMA changes.
	if err = checkMigratedTemplateCompletion(path); err != nil {
		return value, err
	}
	for _, suffix := range []string{"-wal", "-journal", "-shm"} {
		if _, sideErr := os.Lstat(path + suffix); sideErr == nil {
			return value, fmt.Errorf("migration sidecar remains: %s", suffix)
		} else if !errors.Is(sideErr, os.ErrNotExist) {
			return value, sideErr
		}
	}
	file, err := os.Open(path)
	if err != nil {
		return value, err
	}
	stat, statErr := file.Stat()
	if statErr != nil {
		return value, errors.Join(statErr, file.Close())
	}
	if !stat.Mode().IsRegular() || stat.Size() <= 0 || stat.Size() > migratedTemplateMaxBytes {
		return value, errors.Join(errors.New("migrated template size/type refused"), file.Close())
	}
	hash := sha256.New()
	n, readErr := io.Copy(hash, io.LimitReader(file, migratedTemplateMaxBytes+1))
	if err = errors.Join(readErr, file.Close()); err != nil {
		return value, err
	}
	if n != stat.Size() {
		return value, errors.New("migrated template changed during hashing")
	}
	if err = os.Chmod(path, 0444); err != nil {
		return value, err
	}
	value.path = path
	value.size = n
	copy(value.sum[:], hash.Sum(nil))
	return value, nil
}

func checkMigratedTemplateCompletion(path string) (err error) {
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	var version int64
	var dirty bool
	if err = db.QueryRow("SELECT version,dirty FROM schema_migrations").Scan(&version, &dirty); err != nil {
		return err
	}
	if version <= 0 || dirty {
		return errors.New("formal migration completion refused")
	}
	return nil
}

func copyMigratedTemplate(value migratedTemplate, path string) (err error) {
	if value.path == "" || value.size <= 0 || value.size > migratedTemplateMaxBytes {
		return errors.New("invalid migrated template metadata")
	}
	src, err := os.Open(value.path)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	stat, err := src.Stat()
	if err != nil {
		return err
	}
	if !stat.Mode().IsRegular() || stat.Size() != value.size {
		return errors.New("migrated template length/type changed")
	}
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dst.Close()) }()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(src, migratedTemplateMaxBytes+1))
	if err != nil {
		return err
	}
	var sum [sha256.Size]byte
	copy(sum[:], hash.Sum(nil))
	if n != value.size || sum != value.sum {
		return errors.New("migrated template copy consistency failed")
	}
	return dst.Sync()
}
