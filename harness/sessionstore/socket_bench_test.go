package sessionstore

// socket_bench_test.go measures the session socket's wire path on its own,
// with a record the size of a real long session, so framing cost is read off
// a benchmark rather than inferred from a production profile.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// loadBenchRecord takes CERAA_BENCH_RECORD, a real stored session record
// (the one that ballooned production past 1.7 GB), and falls back to a
// synthetic record of the same shape when unset.
func loadBenchRecord(b *testing.B) []byte {
	if p := os.Getenv("CERAA_BENCH_RECORD"); p != "" {
		rec, err := os.ReadFile(p)
		if err != nil {
			b.Fatalf("read CERAA_BENCH_RECORD: %v", err)
		}
		if len(rec) == 0 {
			b.Fatal("CERAA_BENCH_RECORD is empty")
		}
		return rec
	}
	return benchRecord(13 << 20)
}

func benchRecord(n int) []byte {
	rec := make([]byte, n)
	rec[0] = '{'
	rec[n-1] = '}'
	for i := 64; i < n-1; i += 64 {
		rec[i] = '\n'
	}
	return rec
}

// vmHWMKb reads the process high-water RSS, the number that tripped the
// production heap trap.
func vmHWMKb(tb testing.TB) int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		tb.Fatal(err)
	}
	for _, ln := range bytes.Split(b, []byte{'\n'}) {
		if bytes.HasPrefix(ln, []byte("VmHWM:")) {
			fields := bytes.Fields(ln)
			if len(fields) > 1 {
				kb, _ := strconv.ParseInt(string(fields[1]), 10, 64)
				return kb
			}
		}
	}
	return 0
}

// BenchmarkSocketBigRecord drives save+load pairs of a whole-transcript-sized
// record over the session socket, the pattern a busy run repeats hundreds of
// times.
func BenchmarkSocketBigRecord(b *testing.B) {
	rec := loadBenchRecord(b)
	recSize := len(rec)
	dir := b.TempDir()
	sock := filepath.Join(dir, "session.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveOn(ctx, sock, fileStorage{dir: dir})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st, ok := dialSessionSocket(sock)
	if !ok {
		b.Fatal("socket did not answer")
	}
	hwm0 := vmHWMKb(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := st.Save("bench-rec", rec); err != nil {
			b.Fatalf("save: %v", err)
		}
		if _, err := st.Load("bench-rec"); err != nil {
			b.Fatalf("load: %v", err)
		}
	}
	b.StopTimer()
	hwm1 := vmHWMKb(b)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	b.Logf("record %d B, %d save+load pairs: VmHWM %.1f -> %.1f MB (+%.1f MB), total alloc %.1f MB (%.2f MB/pair)",
		recSize, b.N, float64(hwm0)/1024, float64(hwm1)/1024, float64(hwm1-hwm0)/1024,
		float64(ms.TotalAlloc)/1e6, float64(ms.TotalAlloc)/float64(b.N)/1e6)
}

// BenchmarkDirectBigRecord drives save+load pairs of the same record through
// the direct faze storage the daemon now holds itself, no socket in the path.
// It boots the way the daemon does at startup: the record file sits in the
// sessions directory and is imported into a fresh faze database, then the
// busy pattern of a whole-transcript save plus load repeats.
func BenchmarkDirectBigRecord(b *testing.B) {
	rec := loadBenchRecord(b)
	var sess Session
	if err := json.Unmarshal(rec, &sess); err != nil {
		b.Fatalf("decode record: %v", err)
	}
	if sess.ID == "" {
		b.Fatal("record has no id")
	}
	dir := b.TempDir()
	os.Setenv("CERAA_FAZE_DIR", filepath.Join(dir, "faze"))
	defer os.Unsetenv("CERAA_FAZE_DIR")
	if err := os.WriteFile(filepath.Join(dir, sess.ID+".json"), rec, 0o644); err != nil {
		b.Fatal(err)
	}
	st := newFazeStorage()
	importSessionFiles(dir, st)
	if !st.Exists(sess.ID) {
		b.Fatalf("import did not bring in %s", sess.ID)
	}
	hwm0 := vmHWMKb(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := st.Save(sess.ID, rec); err != nil {
			b.Fatalf("save: %v", err)
		}
		if _, err := st.Load(sess.ID); err != nil {
			b.Fatalf("load: %v", err)
		}
	}
	b.StopTimer()
	hwm1 := vmHWMKb(b)
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	b.Logf("record %d B, %d save+load pairs: VmHWM %.1f -> %.1f MB (+%.1f MB), total alloc %.1f MB (%.2f MB/pair)",
		len(rec), b.N, float64(hwm0)/1024, float64(hwm1)/1024, float64(hwm1-hwm0)/1024,
		float64(ms.TotalAlloc)/1e6, float64(ms.TotalAlloc)/float64(b.N)/1e6)
}
