package sessionstore

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// newTestStore builds a Store over the file layout, so the package's store
// tests keep running hermetically against a temp directory while production
// stores carry their records in faze. fileStorage is the test-only backend:
// production never constructs it.
// fileStorage keeps the record in <dir>/<id>.json, atomically replaced.
type fileStorage struct{ dir string }

func (f fileStorage) path(id string) string { return filepath.Join(f.dir, id+".json") }

func (f fileStorage) Load(id string) ([]byte, error) {
	return os.ReadFile(f.path(id))
}

func (f fileStorage) Save(id string, data []byte) error {
	return atomicWriteFile(f.path(id), data, 0o644)
}

func (f fileStorage) Delete(id string) error {
	if err := os.Remove(f.path(id)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete session %s: %w", id, err)
	}
	return nil
}

func (f fileStorage) Exists(id string) bool {
	info, err := os.Stat(f.path(id))
	return err == nil && !info.IsDir()
}

func (f fileStorage) Modified(id string) (time.Time, error) {
	info, err := os.Stat(f.path(id))
	if err != nil {
		return time.Time{}, fmt.Errorf("stat session %s: %w", id, err)
	}
	return info.ModTime(), nil
}

func (f fileStorage) List() ([]string, error) {
	matches, err := filepath.Glob(filepath.Join(f.dir, "*.json"))
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(matches))
	for _, m := range matches {
		ids = append(ids, filepath.Base(m[:len(m)-len(filepath.Ext(m))]))
	}
	return ids, nil
}

// newTestStore builds a Store over the file layout, so the package's store
// tests keep running hermetically against a temp directory while production
// stores carry their records in faze.
func newTestStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{dir: dir, st: fileStorage{dir: dir}}, nil
}
