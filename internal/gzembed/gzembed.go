// Package gzembed holds binary assets that ship gzipped to keep released
// binaries small and are decompressed exactly once, at startup, so runtime
// never pays a lazy-read latency on first use.
package gzembed

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"sort"
	"strings"
	"time"
)

// Decompress inflates one gzip payload. A corrupt payload is a build fault,
// so it fails loudly here instead of surfacing later as odd behavior.
func Decompress(data []byte) []byte {
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		panic("gzembed: corrupt embedded gzip asset: " + err.Error())
	}
	defer z.Close()
	raw, err := io.ReadAll(z)
	if err != nil {
		panic("gzembed: corrupt embedded gzip asset: " + err.Error())
	}
	return raw
}

// FS is a read-only fs.FS over already-decompressed bytes, so a package can
// swap an embed.FS for startup-decompressed content without changing the
// paths its callers walk and read.
type FS struct {
	files map[string][]byte
	dirs  map[string][]fs.DirEntry
}

// NewFS builds an FS from decompressed contents keyed by path, for example
// "templates/foo.yaml". Parent directories materialize automatically.
func NewFS(files map[string][]byte) *FS {
	f := &FS{files: files, dirs: map[string][]fs.DirEntry{}}
	members := map[string][]string{}
	var ensure func(dir string)
	ensure = func(dir string) {
		if dir == "." || dir == "" {
			return
		}
		if _, ok := f.dirs[dir]; ok {
			return
		}
		f.dirs[dir] = nil
		ensure(parent(dir))
	}
	for name := range files {
		dir := parent(name)
		if dir == "" {
			dir = "."
		}
		if dir != "." {
			ensure(dir)
		}
		members[dir] = append(members[dir], name)
	}
	for dir, names := range members {
		sort.Strings(names)
		for _, name := range names {
			f.dirs[dir] = append(f.dirs[dir], entry{base: base(name), size: int64(len(files[name]))})
		}
	}
	for dir := range f.dirs {
		if dir == "." || dir == "" {
			continue
		}
		up := parent(dir)
		if up == "" {
			up = "."
		}
		f.dirs[up] = append(f.dirs[up], entry{base: base(dir), dir: true})
	}
	return f
}

func parent(p string) string {
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return ""
	}
	return p[:i]
}

func base(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func (f *FS) Open(name string) (fs.File, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	if data, ok := f.files[name]; ok {
		return &openFile{info: info{name: base(name), size: int64(len(data))}, data: data}, nil
	}
	if entries, ok := f.dirs[name]; ok {
		return &openDir{info: info{name: base(name), dir: true}, entries: entries}, nil
	}
	return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
}

type info struct {
	name string
	size int64
	dir  bool
}

func (i info) Name() string { return i.name }
func (i info) Size() int64  { return i.size }
func (i info) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o555
	}
	return 0o444
}
func (i info) ModTime() time.Time { return time.Time{} }
func (i info) IsDir() bool        { return i.dir }
func (i info) Sys() any           { return nil }

type entry struct {
	base string
	size int64
	dir  bool
}

func (e entry) Name() string { return e.base }
func (e entry) IsDir() bool  { return e.dir }
func (e entry) Type() fs.FileMode {
	if e.dir {
		return fs.ModeDir
	}
	return 0
}
func (e entry) Info() (fs.FileInfo, error) { return info{name: e.base, size: e.size, dir: e.dir}, nil }

type openFile struct {
	info   info
	data   []byte
	offset int64
}

func (f *openFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *openFile) Close() error               { return nil }
func (f *openFile) Read(b []byte) (int, error) {
	if f.offset >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(b, f.data[f.offset:])
	f.offset += int64(n)
	return n, nil
}

type openDir struct {
	info    info
	entries []fs.DirEntry
	offset  int
}

func (d *openDir) Stat() (fs.FileInfo, error) { return d.info, nil }
func (d *openDir) Close() error               { return nil }
func (d *openDir) Read([]byte) (int, error) {
	return 0, &fs.PathError{Op: "read", Path: d.info.name, Err: errors.New("is a directory")}
}
func (d *openDir) ReadDir(count int) ([]fs.DirEntry, error) {
	remaining := d.entries[d.offset:]
	if count <= 0 {
		d.offset = len(d.entries)
		return remaining, nil
	}
	if len(remaining) == 0 {
		return nil, io.EOF
	}
	if count > len(remaining) {
		count = len(remaining)
	}
	d.offset += count
	return remaining[:count], nil
}
