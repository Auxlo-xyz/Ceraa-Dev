package sessionstore

import "os"

// newTestStore builds a Store over the file layout, so the package's store
// tests keep running hermetically against a temp directory while production
// stores carry their records in faze.
func newTestStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{dir: dir, st: fileStorage{dir: dir}}, nil
}
