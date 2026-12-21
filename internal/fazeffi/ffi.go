// Package fazeffi is Ceraa's binding for the faze engine, driven through the
// faze-cdylib C ABI (the fz_* exports) instead of the Go module. It mirrors
// the surface Ceraa uses from gitlab.com/emperormk01/faze: Open with optional
// at-rest encryption, a DB with Get/Put/Delete/Keys/Scan/Close, buffered
// transactions, and ErrNotFound. The cdylib ships as libfaze_cdylib.so next
// to the binary; Load resolves it from CERAA_FAZE_SO, the executable's
// directory, then the normal dlopen search path.
package fazeffi

import (
	"ceraa/internal/envs"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"unsafe"
)

/*
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>

static void *fz_lib;
static void* (*p_fz_open)(const char*, int, int);
static void* (*p_fz_open_keyed)(const char*, int, int, const uint8_t*, size_t);
static int   (*p_fz_put)(void*, const uint8_t*, size_t, const uint8_t*, size_t);
static long  (*p_fz_get)(void*, const uint8_t*, size_t, uint8_t*, size_t);
static int   (*p_fz_delete)(void*, const uint8_t*, size_t);
static uint8_t* (*p_fz_keys_collect)(void*, size_t*);
static uint8_t* (*p_fz_keys_range)(void*, const uint8_t*, size_t, const uint8_t*, size_t, size_t*);
static void  (*p_fz_free)(void*, size_t);
static int   (*p_fz_close)(void*);

static const char* fz_last_err(void) { return dlerror(); }

static int fz_load(const char* path) {
	if (fz_lib) return 0;
	dlerror();
	fz_lib = dlopen(path, RTLD_NOW | RTLD_LOCAL);
	if (!fz_lib) return -1;
	#define FZSYM(var, name) do { *(void**)(&var) = dlsym(fz_lib, name); if (!var) { fz_lib = NULL; return -2; } } while (0)
	FZSYM(p_fz_open, "fz_open");
	FZSYM(p_fz_open_keyed, "fz_open_keyed");
	FZSYM(p_fz_put, "fz_put");
	FZSYM(p_fz_get, "fz_get");
	FZSYM(p_fz_delete, "fz_delete");
	FZSYM(p_fz_keys_collect, "fz_keys_collect");
	FZSYM(p_fz_keys_range, "fz_keys_range");
	FZSYM(p_fz_free, "fz_free");
	FZSYM(p_fz_close, "fz_close");
	#undef FZSYM
	return 0;
}

static void* c_open(const char* d, int ns, int mb) { return p_fz_open(d, ns, mb); }
static void* c_open_keyed(const char* d, int ns, int mb, const uint8_t* k, size_t kl) { return p_fz_open_keyed(d, ns, mb, k, kl); }
static int c_put(void* db, const uint8_t* k, size_t kl, const uint8_t* v, size_t vl) { return p_fz_put(db, k, kl, v, vl); }
static long c_get(void* db, const uint8_t* k, size_t kl, uint8_t* o, size_t cap) { return p_fz_get(db, k, kl, o, cap); }
static int c_delete(void* db, const uint8_t* k, size_t kl) { return p_fz_delete(db, k, kl); }
static uint8_t* c_keys_collect(void* db, size_t* n) { return p_fz_keys_collect(db, n); }
static uint8_t* c_keys_range(void* db, const uint8_t* s, size_t sl, const uint8_t* e, size_t el, size_t* n) { return p_fz_keys_range(db, s, sl, e, el, n); }
static void c_free(void* p, size_t n) { p_fz_free(p, n); }
static int c_close(void* db) { return p_fz_close(db); }
*/
import "C"

// ErrNotFound is returned when a key holds no value.
var ErrNotFound = errors.New("fazeffi: not found")

// EncryptionConfig carries key material for at-rest sealing. The engine
// validates it at open: a rejected key makes Open fail.
type EncryptionConfig struct{ key []byte }

// NewEncryptionConfig wraps key material for at-rest sealing.
func NewEncryptionConfig(key []byte) (*EncryptionConfig, error) {
	if len(key) == 0 {
		return nil, errors.New("fazeffi: empty encryption key")
	}
	return &EncryptionConfig{key: append([]byte(nil), key...)}, nil
}

// Options configures an open. Encryption nil or empty means plaintext.
type Options struct {
	Dir        string
	Encryption *EncryptionConfig
	NoSync     bool
	MemtableMB int
}

var (
	loadMu  sync.Mutex
	loaded  bool
	loadErr error
)

// Load resolves and dlopens the cdylib, once per process.
func Load() error {
	loadMu.Lock()
	defer loadMu.Unlock()
	if loaded {
		return loadErr
	}
	path := envs.Raw("CERAA_FAZE_SO")
	if path == "" {
		if exe, err := os.Executable(); err == nil {
			cand := filepath.Join(filepath.Dir(exe), "libfaze_cdylib.so")
			if _, statErr := os.Stat(cand); statErr == nil {
				path = cand
			}
		}
	}
	if path == "" {
		path = "libfaze_cdylib.so"
	}
	cpath := C.CString(path)
	rc := C.fz_load(cpath)
	C.free(unsafe.Pointer(cpath))
	if rc != 0 {
		if e := C.fz_last_err(); e != nil {
			loadErr = fmt.Errorf("fazeffi: cannot load %s: %s", path, C.GoString(e))
		} else {
			loadErr = fmt.Errorf("fazeffi: cannot load %s (missing export)", path)
		}
		return loadErr
	}
	loaded = true
	return nil
}

// DB is one open faze database. Every call serializes behind mu, the same
// single-writer posture the flock on the data directory gives the daemon.
type DB struct {
	mu      sync.Mutex
	h       unsafe.Pointer
	scratch []byte
}

// Open opens the database at opts.Dir.
func Open(opts Options) (*DB, error) {
	if err := Load(); err != nil {
		return nil, err
	}
	cdir := C.CString(opts.Dir)
	defer C.free(unsafe.Pointer(cdir))
	// The memtable is resident C memory the Go side never sees: 32 MB of it
	// sits in RSS from boot even for a one-shot CLI call, and it was the
	// single biggest anonymous block in the smaps audit. Records here are
	// KB-sized, so 4 MB holds a healthy batch of writes.
	ns, mb := 0, 4
	if opts.NoSync {
		ns = 1
	}
	if opts.MemtableMB > 0 {
		mb = opts.MemtableMB
	}
	var h unsafe.Pointer
	if opts.Encryption != nil && len(opts.Encryption.key) > 0 {
		h = C.c_open_keyed(cdir, C.int(ns), C.int(mb), (*C.uint8_t)(unsafe.Pointer(&opts.Encryption.key[0])), C.size_t(len(opts.Encryption.key)))
	} else {
		h = C.c_open(cdir, C.int(ns), C.int(mb))
	}
	if h == nil {
		return nil, fmt.Errorf("fazeffi: open %s failed", opts.Dir)
	}
	return &DB{h: h, scratch: make([]byte, 1<<16)}, nil
}

// cPtr hands a byte slice to C. An empty slice passes a non-null dummy with
// length zero, since the engine builds slices from raw parts.
func cPtr(b []byte) (*C.uint8_t, C.size_t) {
	if len(b) == 0 {
		var one C.uint8_t
		return &one, 0
	}
	return (*C.uint8_t)(unsafe.Pointer(&b[0])), C.size_t(len(b))
}

// Get returns the value stored under key, or ErrNotFound.
func (d *DB) Get(key []byte) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.getLocked(key)
}

// scratchCap bounds the shared read buffer. Records here are KB-sized, but
// one archive document can be megabytes; growing the scratch to hold it
// would pin that much for the life of the process. Past the cap the value
// is read straight into its own buffer instead.
const scratchCap = 1 << 20

func (d *DB) getLocked(key []byte) ([]byte, error) {
	kp, kl := cPtr(key)
	for {
		if len(d.scratch) == 0 {
			d.scratch = make([]byte, 1<<16)
		}
		n := int64(C.c_get(d.h, kp, kl, (*C.uint8_t)(unsafe.Pointer(&d.scratch[0])), C.size_t(len(d.scratch))))
		if n <= 0 {
			return nil, ErrNotFound
		}
		if n > int64(len(d.scratch)) {
			// The engine reports the value's full length even when it only
			// copied what fit; grow and read again, unless it is too big to
			// keep - then read it once more into an exact buffer and skip
			// the copy.
			if n > scratchCap {
				out := make([]byte, int(n))
				if int64(C.c_get(d.h, kp, kl, (*C.uint8_t)(unsafe.Pointer(&out[0])), C.size_t(len(out)))) != n {
					return nil, ErrNotFound
				}
				return out, nil
			}
			d.scratch = make([]byte, int(n)+64)
			continue
		}
		out := make([]byte, int(n))
		copy(out, d.scratch[:n])
		return out, nil
	}
}

// Put stores val under key. Commits are durable by default.
func (d *DB) Put(key, val []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.putLocked(key, val)
}

func (d *DB) putLocked(key, val []byte) error {
	kp, kl := cPtr(key)
	vp, vl := cPtr(val)
	if rc := C.c_put(d.h, kp, kl, vp, vl); rc != 0 {
		return fmt.Errorf("fazeffi: put failed (%d)", int(rc))
	}
	return nil
}

// Delete removes key; deleting a missing key is not an error.
func (d *DB) Delete(key []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.deleteLocked(key)
}

func (d *DB) deleteLocked(key []byte) error {
	kp, kl := cPtr(key)
	if rc := C.c_delete(d.h, kp, kl); rc != 0 {
		return fmt.Errorf("fazeffi: delete failed (%d)", int(rc))
	}
	return nil
}

// Keys returns every key in [start, end); a nil bound is unbounded on that
// side, the same shape the engine's keys takes.
func (d *DB) Keys(start, end []byte) ([][]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.keysLocked(start, end)
}

func (d *DB) keysLocked(start, end []byte) ([][]byte, error) {
	buf, err := d.keysRangeBuf(start, end)
	if err != nil {
		return nil, err
	}
	if len(buf) < 8 {
		return nil, errors.New("fazeffi: corrupt key buffer")
	}
	cnt := binary.LittleEndian.Uint64(buf[:8])
	off := 8
	keys := make([][]byte, 0, cnt)
	for i := uint64(0); i < cnt && off+4 <= len(buf); i++ {
		kl := int(binary.LittleEndian.Uint32(buf[off:]))
		off += 4
		if off+kl > len(buf) {
			return nil, errors.New("fazeffi: corrupt key buffer")
		}
		keys = append(keys, append([]byte(nil), buf[off:off+kl]...))
		off += kl
	}
	return keys, nil
}

// keysRangeBuf calls fz_keys_range (or fz_keys_collect when both bounds are
// empty, keeping the all-keys walk on its cheaper export) and copies the
// packed buffer into Go memory, freeing the C allocation.
func (d *DB) keysRangeBuf(start, end []byte) ([]byte, error) {
	var p *C.uint8_t
	var outLen C.size_t
	if len(start) == 0 && len(end) == 0 {
		p = (*C.uint8_t)(C.c_keys_collect(d.h, &outLen))
	} else {
		sp, sl := cPtr(start)
		ep, el := cPtr(end)
		p = (*C.uint8_t)(C.c_keys_range(d.h, sp, sl, ep, el, &outLen))
	}
	if p == nil {
		return nil, fmt.Errorf("fazeffi: keys failed")
	}
	defer C.c_free(unsafe.Pointer(p), outLen)
	return C.GoBytes(unsafe.Pointer(p), C.int(outLen)), nil
}

// Entry is one scanned record.
type Entry struct {
	Key   []byte
	Value []byte
	tomb  bool
}

// IsTomb reports a tombstone. The keys walk only surfaces live keys, so a
// scanned entry is never a tombstone here; the method stays for parity with
// the engine's scan shape.
func (e Entry) IsTomb() bool { return e.tomb }

// Scan returns every live entry in [start, end), key-sorted. Keys whose
// value no longer reads are skipped, the way tombstones were.
func (d *DB) Scan(start, end []byte) ([]Entry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	keys, err := d.keysLocked(start, end)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(keys))
	for _, k := range keys {
		v, err := d.getLocked(k)
		if err != nil {
			continue
		}
		out = append(out, Entry{Key: k, Value: v})
	}
	return out, nil
}

// Close flushes and closes the database.
func (d *DB) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.h == nil {
		return nil
	}
	rc := C.c_close(d.h)
	d.h = nil
	if rc != 0 {
		return fmt.Errorf("fazeffi: close failed (%d)", int(rc))
	}
	return nil
}

type txnOp struct {
	del      bool
	key, val []byte
}

// Txn buffers writes and reads through to the database, the shape the
// bbolt-era callers expect. Commit applies the buffered operations in
// insertion order (a later Set overrides an earlier Delete for the same key
// and vice versa), one durable write per op, not as one atomic batch: the
// cdylib ABI has no batch primitive.
type Txn struct {
	db      *DB
	ops     []txnOp
	pending map[string][]byte
	deletes map[string]bool
}

// NewTxn opens a write transaction.
func (d *DB) NewTxn() *Txn {
	return &Txn{db: d, pending: map[string][]byte{}, deletes: map[string]bool{}}
}

// Get returns the value under key, seeing the transaction's own writes.
func (t *Txn) Get(key []byte) ([]byte, error) {
	s := string(key)
	if v, ok := t.pending[s]; ok {
		return append([]byte(nil), v...), nil
	}
	if t.deletes[s] {
		return nil, ErrNotFound
	}
	return t.db.Get(key)
}

// Set buffers a write.
func (t *Txn) Set(key, val []byte) {
	s := string(key)
	kc := append([]byte(nil), key...)
	vc := append([]byte(nil), val...)
	// The buffered op and the read-your-writes view share one copy: Get
	// hands the view out copied, so nothing can mutate the committed value.
	t.ops = append(t.ops, txnOp{key: kc, val: vc})
	t.pending[s] = vc
	delete(t.deletes, s)
}

// Delete buffers a delete.
func (t *Txn) Delete(key []byte) {
	s := string(key)
	t.ops = append(t.ops, txnOp{del: true, key: append([]byte(nil), key...)})
	t.deletes[s] = true
	delete(t.pending, s)
}

// Commit applies the buffered operations in insertion order.
func (t *Txn) Commit() error {
	t.db.mu.Lock()
	defer t.db.mu.Unlock()
	for _, op := range t.ops {
		if op.del {
			if err := t.db.deleteLocked(op.key); err != nil {
				return err
			}
		} else if err := t.db.putLocked(op.key, op.val); err != nil {
			return err
		}
	}
	t.ops, t.pending, t.deletes = nil, nil, nil
	return nil
}

// Scan returns every live entry in [start, end), key-sorted, reading
// through the transaction's own writes. Keys deleted in this transaction
// are skipped, and a value no longer readable is skipped the way a
// tombstone was.
func (t *Txn) Scan(start, end []byte) ([]Entry, error) {
	keys, err := t.db.Keys(start, end)
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(keys))
	for _, k := range keys {
		v, err := t.Get(k)
		if err != nil {
			continue
		}
		out = append(out, Entry{Key: k, Value: v})
	}
	return out, nil
}

// DeleteRange buffers a delete of every key in [start, end). The keys are
// collected first and buffered one by one, since the cdylib ABI has no
// range delete.
func (t *Txn) DeleteRange(start, end []byte) error {
	keys, err := t.db.Keys(start, end)
	if err != nil {
		return err
	}
	for _, k := range keys {
		t.Delete(k)
	}
	return nil
}

// Rollback discards the buffered operations.
func (t *Txn) Rollback() {
	t.ops, t.pending, t.deletes = nil, nil, nil
}
