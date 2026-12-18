package store

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Benchmarks for Put, Get, Compact, and reopen.
//
// make bench runs them and cmd/benchmd turns the output into docs/bench.md.
// The flint-workload line is how that program learns the key and value
// sizes, so the write-up matches this file.

const (
	benchKeyLen = 16
	benchValLen = 64

	// benchGetN is the number of keys Get cycles through.
	benchGetN = 10000
)

// benchSizes is how many live keys Compact and Reopen measure.
var benchSizes = []int{1000, 10000, 50000}

var benchVal = bytes.Repeat([]byte{'v'}, benchValLen)

var workloadOnce sync.Once

func noteWorkload() {
	workloadOnce.Do(func() {
		fmt.Fprintf(os.Stdout, "flint-workload: key=%d value=%d get=%d\n", benchKeyLen, benchValLen, benchGetN)
		os.Stdout.Sync()
	})
}

// writeBenchKey fills dst with "key-" and a zero-padded counter.
// dst must be benchKeyLen bytes. The counter is decimal, so two calls
// with different i values do not share a key until i no longer fits.
func writeBenchKey(dst []byte, i int) {
	for p := range dst {
		dst[p] = '0'
	}
	copy(dst, "key-")
	for p := len(dst) - 1; p >= 4; p-- {
		dst[p] = byte('0' + i%10)
		i /= 10
	}
}

func benchKey(i int) []byte {
	dst := make([]byte, benchKeyLen)
	writeBenchKey(dst, i)
	return dst
}

func openBench(tb testing.TB, dir string, fsync bool) *DB {
	tb.Helper()
	db, err := OpenOptions(dir, Options{FsyncOnWrite: fsync})
	if err != nil {
		tb.Fatal(err)
	}
	return db
}

func fillBench(tb testing.TB, db *DB, n int) {
	tb.Helper()
	key := make([]byte, benchKeyLen)
	for i := 0; i < n; i++ {
		writeBenchKey(key, i)
		if err := db.Put(key, benchVal); err != nil {
			tb.Fatal(err)
		}
	}
}

// prepareCompacted builds a closed database whose log is one compacted
// file plus a hint. Reopen times Open on that directory.
func prepareCompacted(tb testing.TB, n int) string {
	tb.Helper()
	dir := tb.TempDir()
	db := openBench(tb, dir, false)
	fillBench(tb, db, n)
	if err := db.Compact(); err != nil {
		tb.Fatal(err)
	}
	if err := db.Close(); err != nil {
		tb.Fatal(err)
	}
	// One read, outside the timed loop, so a bad log fails here.
	db, err := Open(dir)
	if err != nil {
		tb.Fatal(err)
	}
	got, err := db.Get(benchKey(n - 1))
	if err != nil {
		tb.Fatal(err)
	}
	if !bytes.Equal(got, benchVal) {
		tb.Fatalf("key %d: got %d bytes", n-1, len(got))
	}
	if err := db.Close(); err != nil {
		tb.Fatal(err)
	}
	if hints := countHints(tb, dir); hints != 1 {
		tb.Fatalf("hint files = %d, want 1", hints)
	}
	return dir
}

func countHints(tb testing.TB, dir string) int {
	tb.Helper()
	n, err := hintCount(dir)
	if err != nil {
		tb.Fatal(err)
	}
	return n
}

func hintCount(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if isHintName(e.Name()) {
			n++
		}
	}
	return n, nil
}

func isHintName(name string) bool {
	return strings.HasSuffix(name, ".hint") && !strings.HasSuffix(name, ".tmp")
}

// removeHints deletes hint files and returns how many it removed.
// The data file stays, so the next Open scans every record.
func removeHints(tb testing.TB, dir string) int {
	tb.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		tb.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if !isHintName(e.Name()) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			tb.Fatal(err)
		}
		n++
	}
	return n
}

func BenchmarkPut(b *testing.B) {
	noteWorkload()
	cases := []struct {
		name  string
		fsync bool
	}{
		{name: "fsync-off", fsync: false},
		{name: "fsync-on", fsync: true},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			dir := b.TempDir()
			db := openBench(b, dir, tc.fsync)
			key := make([]byte, benchKeyLen)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				writeBenchKey(key, i)
				if err := db.Put(key, benchVal); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if err := db.Close(); err != nil {
				b.Fatal(err)
			}
		})
	}
}

func BenchmarkGet(b *testing.B) {
	noteWorkload()
	dir := b.TempDir()
	db := openBench(b, dir, false)
	keys := make([][]byte, benchGetN)
	for i := 0; i < benchGetN; i++ {
		keys[i] = benchKey(i)
	}
	for i := 0; i < benchGetN; i++ {
		if err := db.Put(keys[i], benchVal); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := db.Get(keys[i%benchGetN])
		if err != nil {
			b.Fatal(err)
		}
		if len(got) != benchValLen {
			b.Fatalf("value length %d", len(got))
		}
	}
	b.StopTimer()
	if err := db.Close(); err != nil {
		b.Fatal(err)
	}
}

func BenchmarkCompact(b *testing.B) {
	noteWorkload()
	for _, n := range benchSizes {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			dir := b.TempDir()
			db := openBench(b, dir, false)
			fillBench(b, db, n)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := db.Compact(); err != nil {
					b.Fatal(err)
				}
			}
			b.StopTimer()
			if err := db.Close(); err != nil {
				b.Fatal(err)
			}
		})
	}
}

func BenchmarkReopen(b *testing.B) {
	noteWorkload()
	for _, n := range benchSizes {
		b.Run("hint/"+strconv.Itoa(n), func(b *testing.B) {
			dir := prepareCompacted(b, n)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				db, err := Open(dir)
				if err != nil {
					b.Fatal(err)
				}
				if err := db.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("scan/"+strconv.Itoa(n), func(b *testing.B) {
			dir := prepareCompacted(b, n)
			if removeHints(b, dir) != 1 {
				b.Fatal("hint file was not removed")
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				db, err := Open(dir)
				if err != nil {
					b.Fatal(err)
				}
				if err := db.Close(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestBenchPrepareRoundTrip is a small stand-in for the benchmarks.
// go test does not run Benchmark functions, so this checks that a
// compacted log still opens after the hint file is removed.
func TestBenchPrepareRoundTrip(t *testing.T) {
	const n = 8
	dir := prepareCompacted(t, n)
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.Get(benchKey(0))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, benchVal) {
		t.Fatalf("got %q", got)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if removeHints(t, dir) != 1 {
		t.Fatal("hint file was not removed")
	}
	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, err = db.Get(benchKey(n - 1))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, benchVal) {
		t.Fatalf("scan got %q", got)
	}
}
