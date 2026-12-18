package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"flint-kv/internal/record"
)

func openDB(t *testing.T) (*DB, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "db")
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, dir
}

func TestPutGet(t *testing.T) {
	db, _ := openDB(t)

	key := []byte{0x00, 0xff}
	val := []byte("bin\x00ary")
	if err := db.Put(key, val); err != nil {
		t.Fatal(err)
	}
	got, err := db.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, val) {
		t.Fatalf("got %q", got)
	}
	got[0] ^= 0xff
	got, err = db.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, val) {
		t.Fatalf("mutated buffer leaked into the store: %q", got)
	}

	if err := db.Put([]byte("empty"), nil); err != nil {
		t.Fatal(err)
	}
	got, err = db.Get([]byte("empty"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("empty value: %q", got)
	}
}

func TestOverwrite(t *testing.T) {
	db, _ := openDB(t)
	if err := db.Put([]byte("k"), []byte("v1")); err != nil {
		t.Fatal(err)
	}
	first := db.index["k"]
	if first.file != db.activeID || first.offset != 0 || first.size <= 0 {
		t.Fatalf("first entry %+v active %d", first, db.activeID)
	}

	if err := db.Put([]byte("k"), []byte("v2")); err != nil {
		t.Fatal(err)
	}
	second := db.index["k"]
	if second.file != first.file || second.offset != first.offset+first.size || second.size <= 0 {
		t.Fatalf("first %+v second %+v", first, second)
	}
	if err := db.Put([]byte("other"), []byte("stay")); err != nil {
		t.Fatal(err)
	}
	got, err := db.Get([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v2" {
		t.Fatalf("got %q", got)
	}
	got, err = db.Get([]byte("other"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "stay" {
		t.Fatalf("other key: %q", got)
	}
}

func TestDelete(t *testing.T) {
	db, _ := openDB(t)
	if err := db.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("other"), []byte("stay")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("k")); err != nil {
		t.Fatal(err)
	}
	if _, ok := db.index["k"]; ok {
		t.Fatal("delete left the key in the index")
	}
	_, err := db.Get([]byte("k"))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted: got %v", err)
	}
	got, err := db.Get([]byte("other"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "stay" {
		t.Fatalf("other key: %q", got)
	}

	if err := db.Delete([]byte("missing")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("k"), []byte("back")); err != nil {
		t.Fatal(err)
	}
	got, err = db.Get([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "back" {
		t.Fatalf("put after delete: %q", got)
	}
}

func TestKeys(t *testing.T) {
	db, _ := openDB(t)
	keys, err := db.Keys()
	if err != nil {
		t.Fatal(err)
	}
	if keys == nil || len(keys) != 0 {
		t.Fatalf("empty store: %#v", keys)
	}

	for _, k := range []string{"b", "a", "c"} {
		if err := db.Put([]byte(k), []byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Delete([]byte("c")); err != nil {
		t.Fatal(err)
	}
	keys, err = db.Keys()
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || string(keys[0]) != "a" || string(keys[1]) != "b" {
		t.Fatalf("got %#v", keys)
	}
	keys[0][0] = 'Z'
	keys, err = db.Keys()
	if err != nil {
		t.Fatal(err)
	}
	if string(keys[0]) != "a" {
		t.Fatalf("caller mutated the stored key: %q", keys[0])
	}
}

func TestNotFound(t *testing.T) {
	db, _ := openDB(t)
	_, err := db.Get([]byte("missing"))
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}

func TestEmptyKey(t *testing.T) {
	db, _ := openDB(t)
	if err := db.Put(nil, []byte("v")); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("put nil: got %v", err)
	}
	if err := db.Put([]byte{}, []byte("v")); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("put empty: got %v", err)
	}
	if _, err := db.Get(nil); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("get: got %v", err)
	}
	if _, err := db.Get([]byte{}); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("get empty: got %v", err)
	}
	if err := db.Delete(nil); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("delete: got %v", err)
	}
	if err := db.Delete([]byte{}); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("delete empty: got %v", err)
	}

	// A rejected key must not land in the index or the log.
	if len(db.index) != 0 {
		t.Fatalf("index has %d keys", len(db.index))
	}
	info, err := os.Stat(filepath.Join(db.dir, dataFileName(db.activeID)))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Fatalf("log grew to %d", info.Size())
	}
}

func TestReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	puts := []struct {
		key string
		val string
	}{
		{"a", "1"},
		{"a", "2"},
		{"b", "3"},
	}
	for _, p := range puts {
		if err := db.Put([]byte(p.key), []byte(p.val)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Delete([]byte("b")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("c"), []byte("4")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("c")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("c"), []byte("5")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Old records stay in the log. Replay, not compaction, rebuilds the index.
	path := filepath.Join(dir, dataFileName(1))
	if n := countRecords(t, path); n != 7 {
		t.Fatalf("log records: %d", n)
	}

	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	got, err := db.Get([]byte("a"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "2" {
		t.Fatalf("a: %q", got)
	}
	if _, err := db.Get([]byte("b")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("b: got %v", err)
	}
	got, err = db.Get([]byte("c"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "5" {
		t.Fatalf("c: %q", got)
	}
	if ent := db.index["a"]; ent.file != 1 || ent.offset <= 0 {
		t.Fatalf("replayed entry %+v", ent)
	}
}

func TestReplayMultipleFiles(t *testing.T) {
	dir := t.TempDir()
	writeLog(t, filepath.Join(dir, "000001.data"), []record.Record{
		{Kind: record.Set, Key: []byte("a"), Value: []byte("old")},
		{Kind: record.Set, Key: []byte("keep"), Value: []byte("yes")},
		{Kind: record.Set, Key: []byte("b"), Value: []byte("b1")},
	})
	writeLog(t, filepath.Join(dir, "000002.data"), []record.Record{
		{Kind: record.Set, Key: []byte("a"), Value: []byte("new")},
		{Kind: record.Del, Key: []byte("b")},
		{Kind: record.Set, Key: []byte("c"), Value: []byte("c1")},
	})

	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if db.activeID != 2 {
		t.Fatalf("active file %d", db.activeID)
	}
	got, err := db.Get([]byte("a"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new" || db.index["a"].file != 2 {
		t.Fatalf("a=%q entry %+v", got, db.index["a"])
	}
	got, err = db.Get([]byte("keep"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "yes" || db.index["keep"].file != 1 {
		t.Fatalf("keep=%q entry %+v", got, db.index["keep"])
	}
	if _, err := db.Get([]byte("b")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("b: got %v", err)
	}
	got, err = db.Get([]byte("c"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "c1" || db.index["c"].file != 2 {
		t.Fatalf("c=%q entry %+v", got, db.index["c"])
	}

	if err := db.Put([]byte("d"), []byte("d1")); err != nil {
		t.Fatal(err)
	}
	if db.index["d"].file != 2 || db.index["d"].offset <= 0 {
		t.Fatalf("new put %+v", db.index["d"])
	}
}

func TestTornTail(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, dataFileName(1))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	good := info.Size()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{0x01, 0x02, 0x03, 0x04}); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.Get([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v" {
		t.Fatalf("got %q", got)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != good {
		t.Fatalf("torn tail not truncated: size %d, want %d", info.Size(), good)
	}

	if err := db.Put([]byte("n"), []byte("w")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, err = db.Get([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v" {
		t.Fatalf("k: %q", got)
	}
	got, err = db.Get([]byte("n"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "w" {
		t.Fatalf("n: %q", got)
	}
	if n := countRecords(t, path); n != 2 {
		t.Fatalf("log records: %d", n)
	}
}

func TestChecksumMismatch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, dataFileName(db.activeID))
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	buf[len(buf)-1] ^= 0xff
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = db.Get([]byte("k"))
	if !errors.Is(err, record.ErrChecksum) {
		t.Fatalf("get: got %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	_, err = Open(dir)
	if !errors.Is(err, record.ErrChecksum) {
		t.Fatalf("open: got %v", err)
	}
}

func TestClosed(t *testing.T) {
	db, dir := openDB(t)
	if err := db.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get([]byte("k")); !errors.Is(err, ErrClosed) {
		t.Fatalf("get: got %v", err)
	}
	if err := db.Put([]byte("k"), []byte("v")); !errors.Is(err, ErrClosed) {
		t.Fatalf("put: got %v", err)
	}
	if err := db.Delete([]byte("k")); !errors.Is(err, ErrClosed) {
		t.Fatalf("delete: got %v", err)
	}
	if _, err := db.Keys(); !errors.Is(err, ErrClosed) {
		t.Fatalf("keys: got %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}

	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	got, err := db.Get([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "v" {
		t.Fatalf("got %q", got)
	}
}

func TestLocked(t *testing.T) {
	_, dir := openDB(t)
	_, err := Open(dir)
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("got %v", err)
	}
}

func TestConcurrentPutGet(t *testing.T) {
	db, _ := openDB(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := []byte(fmt.Sprintf("k%d", i))
			for n := 0; n < 20; n++ {
				val := []byte(fmt.Sprintf("v%d", n))
				if err := db.Put(key, val); err != nil {
					t.Error(err)
					return
				}
				got, err := db.Get(key)
				if err != nil {
					t.Error(err)
					return
				}
				if !bytes.Equal(got, val) {
					t.Errorf("key %s: got %q, want %q", key, got, val)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestOpenRejectsEmptyPath(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("empty path opened")
	}
}

func writeLog(t *testing.T, path string, recs []record.Record) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, rec := range recs {
		if _, err := record.Append(f, rec, false); err != nil {
			t.Fatal(err)
		}
	}
}

func countRecords(t *testing.T, path string) int {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n := 0
	for {
		_, err := record.Decode(f)
		if errors.Is(err, io.EOF) {
			return n
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
}
