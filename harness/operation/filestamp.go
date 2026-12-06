package operation

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// fileStamp is the on-disk identity of a file as the tools last saw it.
//
// Every read, edit and write records one, and every mutation checks it first.
// The check is what stops an edit from silently overwriting a file that
// changed underneath it - by a shell command, another process, or a second
// agent - between the model's read and its write.
type fileStamp struct {
	modTime time.Time
	size    int64
}

var fileStamps sync.Map // absolute path -> fileStamp

func canonicalEditPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// recordFileStamp remembers a file's identity after the tools read or changed it.
func recordFileStamp(path string) {
	info, err := os.Stat(path)
	if err != nil {
		fileStamps.Delete(canonicalEditPath(path))
		return
	}
	fileStamps.Store(canonicalEditPath(path), fileStamp{modTime: info.ModTime(), size: info.Size()})
}

// checkFileStamp refuses a mutation when the file changed since the tools last
// saw it. A path with no stamp (never read, or just created) is allowed: the
// check guards against stale knowledge, and there is none to be stale.
//
// Modification time plus size, not a content hash: the check runs on every
// mutation and only needs to notice a change, not identify it.
func checkFileStamp(path string) error {
	key := canonicalEditPath(path)
	value, ok := fileStamps.Load(key)
	if !ok {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		// Missing or unreadable: the operation itself reports that better.
		return nil
	}
	stamp := value.(fileStamp)
	if info.ModTime().Equal(stamp.modTime) && info.Size() == stamp.size {
		return nil
	}
	return fmt.Errorf("%s changed on disk since it was last read; read it again before editing", key)
}

// forgetFileStamp drops a deleted file's entry.
func forgetFileStamp(path string) {
	fileStamps.Delete(canonicalEditPath(path))
}
