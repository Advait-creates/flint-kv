package store

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"flint-kv/internal/record"
)

func TestCompactShrinksLog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("x"), 4096)
	if err := db.Put([]byte("keep"), []byte("yes")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		if err := db.Put([]byte("k"), big); err != nil {
			t.Fatal(err)
		}
		key := []byte(fmt.Sprintf("d%02d", i))
		if err := db.Put(key, big); err != nil {
			t.Fatal(err)
		}
		if err := db.Delete(key); err != nil {
			t.Fatal(err)
		}
	}
	before := dataBytes(t, dir)
	if before < int64(len(big)*20) {
		t.Fatalf("log did not grow: %d", before)
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	after := dataBytes(t, dir)
	if after >= before {
		t.Fatalf("data file did not shrink: %d to %d", before, after)
	}

	names := namesWithSuffix(t, dir, ".data")
	if len(names) != 1 || names[0] != dataFileName(db.activeID) {
		t.Fatalf("data files %v, active %d", names, db.activeID)
	}
	recs := readAllRecords(t, filepath.Join(dir, names[0]))
	if len(recs) != 2 {
		t.Fatalf("compacted records: %d", len(recs))
	}
	for _, rec := range recs {
		if rec.Kind != record.Set {
			t.Fatalf("tombstone left behind: %q", rec.Key)
		}
	}
	got, err := db.Get([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, big) {
		t.Fatalf("k length %d", len(got))
	}
	got, err = db.Get([]byte("keep"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "yes" {
		t.Fatalf("keep: %q", got)
	}
	if _, err := db.Get([]byte("d00")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted key: %v", err)
	}
	if len(db.readers) != 0 {
		t.Fatalf("old files still open: %d", len(db.readers))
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
	checkKeys(t, db, map[string]string{"keep": "yes", "n": "w"}, []string{"d00", "d19"})
	got, err = db.Get([]byte("k"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, big) {
		t.Fatalf("k after reopen length %d", len(got))
	}
}

func TestCompactPreservesKeys(t *testing.T) {
	dir := t.TempDir()
	binKey := []byte{0x00, 0xff}
	writeLog(t, filepath.Join(dir, "000001.data"), []record.Record{
		{Kind: record.Set, Key: []byte("keep"), Value: []byte("yes")},
		{Kind: record.Set, Key: []byte("a"), Value: []byte("1")},
		{Kind: record.Set, Key: []byte("gone"), Value: []byte("x")},
		{Kind: record.Set, Key: []byte("a"), Value: []byte("2")},
		{Kind: record.Set, Key: []byte("e"), Value: nil},
		{Kind: record.Set, Key: binKey, Value: []byte("bin")},
	})
	writeLog(t, filepath.Join(dir, "000002.data"), []record.Record{
		{Kind: record.Del, Key: []byte("gone")},
		{Kind: record.Set, Key: []byte("b"), Value: []byte("3")},
		{Kind: record.Set, Key: []byte("a"), Value: []byte("4")},
	})

	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if db.activeID != 3 {
		t.Fatalf("active file %d", db.activeID)
	}
	if len(namesWithSuffix(t, dir, ".data")) != 1 {
		t.Fatalf("data files %v", namesWithSuffix(t, dir, ".data"))
	}
	if hints := namesWithSuffix(t, dir, ".hint"); len(hints) != 1 || hints[0] != hintFileName(db.activeID) {
		t.Fatalf("hints %v, active %d", hints, db.activeID)
	}
	for k, ent := range db.index {
		if ent.file != db.activeID {
			t.Fatalf("key %q still on file %d", k, ent.file)
		}
	}

	want := map[string]string{
		"keep":         "yes",
		"a":            "4",
		"b":            "3",
		"e":            "",
		string(binKey): "bin",
	}
	checkKeys(t, db, want, []string{"gone"})
	got, err := db.Get([]byte("e"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("empty value: %q", got)
	}

	// A second compaction writes the next file and drops the previous hint.
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if db.activeID != 4 {
		t.Fatalf("second active file %d", db.activeID)
	}
	if len(namesWithSuffix(t, dir, ".data")) != 1 || len(namesWithSuffix(t, dir, ".hint")) != 1 {
		t.Fatalf("files after second compact data=%v hint=%v", namesWithSuffix(t, dir, ".data"), namesWithSuffix(t, dir, ".hint"))
	}
	recs := readAllRecords(t, filepath.Join(dir, dataFileName(db.activeID)))
	if len(recs) != len(want) {
		t.Fatalf("records %d, live keys %d", len(recs), len(want))
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checkKeys(t, db, want, []string{"gone"})
}

func TestWritesAfterCompactSurviveReopen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("a"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("b"), []byte("2")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("c"), []byte("3")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("b")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("a"), []byte("9")); err != nil {
		t.Fatal(err)
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, dataFileName(db.activeID))
	hintPath := filepath.Join(dir, hintFileName(db.activeID))
	coveredAtCompact := fileSize(t, path)
	entries, covered, err := readHint(hintPath, coveredAtCompact)
	if err != nil {
		t.Fatal(err)
	}
	if covered != coveredAtCompact {
		t.Fatalf("hint covers %d, file is %d", covered, coveredAtCompact)
	}
	if len(entries) != 2 {
		t.Fatalf("hint entries %d", len(entries))
	}

	if err := db.Put([]byte("a"), []byte("8")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("d"), []byte("4")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("c")); err != nil {
		t.Fatal(err)
	}
	if db.index["d"].offset < coveredAtCompact {
		t.Fatalf("new key landed at %d, compacted prefix ended at %d", db.index["d"].offset, coveredAtCompact)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// The hint still describes the compacted prefix. The later writes are past it.
	size := fileSize(t, path)
	entries, covered, err = readHint(hintPath, size)
	if err != nil {
		t.Fatal(err)
	}
	if covered != coveredAtCompact || covered >= size {
		t.Fatalf("hint covers %d, compacted %d, file %d", covered, coveredAtCompact, size)
	}
	for _, e := range entries {
		if e.key == "d" {
			t.Fatal("hint lists a key written after compaction")
		}
	}

	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checkKeys(t, db, map[string]string{"a": "8", "d": "4"}, []string{"b", "c"})
	if db.index["d"].offset < covered {
		t.Fatalf("reopened d at %d, hint covers %d", db.index["d"].offset, covered)
	}
}

func TestCompactCrashLeftovers(t *testing.T) {
	t.Run("temp", func(t *testing.T) {
		dir := t.TempDir()
		writeLog(t, filepath.Join(dir, "000001.data"), []record.Record{
			{Kind: record.Set, Key: []byte("a"), Value: []byte("old")},
			{Kind: record.Set, Key: []byte("b"), Value: []byte("b")},
			{Kind: record.Set, Key: []byte("a"), Value: []byte("new")},
			{Kind: record.Del, Key: []byte("b")},
			{Kind: record.Set, Key: []byte("c"), Value: []byte("c")},
		})
		// A crash before rename: the temp is not a data file, even when it
		// holds a full record that would change the answer.
		writeLog(t, filepath.Join(dir, "000002.data.tmp"), []record.Record{
			{Kind: record.Set, Key: []byte("a"), Value: []byte("wrong")},
			{Kind: record.Set, Key: []byte("b"), Value: []byte("back")},
		})
		if err := os.WriteFile(filepath.Join(dir, "000002.hint.tmp"), []byte("FHNT"), 0o644); err != nil {
			t.Fatal(err)
		}
		before := fileSize(t, filepath.Join(dir, "000001.data"))

		db, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		checkKeys(t, db, map[string]string{"a": "new", "c": "c"}, []string{"b", "wrong"})
		if names := namesWithSuffix(t, dir, ".data"); len(names) != 1 || names[0] != "000001.data" {
			t.Fatalf("data files %v", names)
		}
		if fileSize(t, filepath.Join(dir, "000001.data")) != before {
			t.Fatal("original log changed")
		}
		if _, err := os.Stat(filepath.Join(dir, "000002.data.tmp")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temp file: %v", err)
		}
		if err := db.Put([]byte("z"), []byte("ok")); err != nil {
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
		checkKeys(t, db, map[string]string{"a": "new", "c": "c", "z": "ok"}, []string{"b"})
	})

	t.Run("new file and old file", func(t *testing.T) {
		// Crash after the new file was renamed and before the old one was
		// removed. The hint for the new file is only a prefix of a header.
		dir := t.TempDir()
		writeLog(t, filepath.Join(dir, "000001.data"), []record.Record{
			{Kind: record.Set, Key: []byte("a"), Value: []byte("old")},
			{Kind: record.Set, Key: []byte("b"), Value: []byte("b")},
			{Kind: record.Set, Key: []byte("a"), Value: []byte("new")},
			{Kind: record.Del, Key: []byte("b")},
			{Kind: record.Set, Key: []byte("c"), Value: []byte("c")},
		})
		writeLog(t, filepath.Join(dir, "000002.data"), []record.Record{
			{Kind: record.Set, Key: []byte("a"), Value: []byte("new")},
			{Kind: record.Set, Key: []byte("c"), Value: []byte("c")},
		})
		if err := os.WriteFile(filepath.Join(dir, "000002.hint"), []byte("FHNT"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeLog(t, filepath.Join(dir, "000003.data.tmp"), []record.Record{
			{Kind: record.Set, Key: []byte("a"), Value: []byte("wrong")},
		})

		db, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		checkKeys(t, db, map[string]string{"a": "new", "c": "c"}, []string{"b"})
		if _, err := os.Stat(filepath.Join(dir, "000003.data.tmp")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temp file: %v", err)
		}
		if err := db.Put([]byte("a"), []byte("after")); err != nil {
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
		checkKeys(t, db, map[string]string{"a": "after", "c": "c"}, []string{"b"})
	})

	t.Run("hint and damaged new file", func(t *testing.T) {
		// Same crash window, with a finished hint. Damaging the new log
		// must not fail Open: the hint supplies the index, and the old
		// log still supplies the delete.
		dir := t.TempDir()
		writeLog(t, filepath.Join(dir, "000001.data"), []record.Record{
			{Kind: record.Set, Key: []byte("a"), Value: []byte("old")},
			{Kind: record.Set, Key: []byte("b"), Value: []byte("b")},
			{Kind: record.Set, Key: []byte("a"), Value: []byte("new")},
			{Kind: record.Del, Key: []byte("b")},
			{Kind: record.Set, Key: []byte("c"), Value: []byte("c")},
		})
		end, entries := writeLogEntries(t, filepath.Join(dir, "000002.data"), []record.Record{
			{Kind: record.Set, Key: []byte("a"), Value: []byte("new")},
			{Kind: record.Set, Key: []byte("c"), Value: []byte("c")},
		})
		if err := writeHintFile(filepath.Join(dir, "000002.hint"), end, entries); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "000002.data")
		buf, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		buf[len(buf)-1] ^= 0xff
		if err := os.WriteFile(path, buf, 0o644); err != nil {
			t.Fatal(err)
		}

		db, err := Open(dir)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		defer db.Close()
		got, err := db.Get([]byte("a"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "new" {
			t.Fatalf("a: %q", got)
		}
		if _, err := db.Get([]byte("b")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("b: %v", err)
		}
		if _, err := db.Get([]byte("c")); !errors.Is(err, record.ErrChecksum) {
			t.Fatalf("c: %v", err)
		}
		if db.index["c"].file != 2 {
			t.Fatalf("c indexed on file %d", db.index["c"].file)
		}
	})
}

func TestHintFallback(t *testing.T) {
	cases := []struct {
		name string
		hurt func(t *testing.T, path string)
	}{
		{
			name: "missing",
			hurt: func(t *testing.T, path string) {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "partial",
			hurt: func(t *testing.T, path string) {
				if err := os.Truncate(path, 8); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "corrupt",
			hurt: func(t *testing.T, path string) {
				buf, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				buf[len(buf)/2] ^= 0xff
				if err := os.WriteFile(path, buf, 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, id := compactedStore(t)
			tc.hurt(t, filepath.Join(dir, hintFileName(id)))

			db, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			checkKeys(t, db, map[string]string{"a": "2", "c": "3"}, []string{"b"})
			if err := db.Put([]byte("a"), []byte("later")); err != nil {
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
			checkKeys(t, db, map[string]string{"a": "later", "c": "3"}, []string{"b"})
		})
	}
}

func TestOpenUsesHint(t *testing.T) {
	dir, id := compactedStore(t)
	// compactedStore writes a=2, c=3 and deletes b. Add a key that sorts last
	// so its value is the last byte in the file.
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("z"), []byte("zulu")); err != nil {
		t.Fatal(err)
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	id = db.activeID
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, dataFileName(id))
	hintPath := filepath.Join(dir, hintFileName(id))
	prefix := fileSize(t, path)
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	buf[len(buf)-1] ^= 0xff
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	// A finished record after the hinted prefix. A full scan would stop at
	// the bad checksum in front of it.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := record.Append(f, record.Record{Kind: record.Set, Key: []byte("n"), Value: []byte("later")}, false); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(dir)
	if err != nil {
		t.Fatalf("open with a valid hint: %v", err)
	}
	checkKeys(t, db, map[string]string{"a": "2", "c": "3", "n": "later"}, []string{"b"})
	if _, err := db.Get([]byte("z")); !errors.Is(err, record.ErrChecksum) {
		t.Fatalf("damaged value: %v", err)
	}
	if db.index["n"].offset != prefix {
		t.Fatalf("suffix key at %d, prefix ended at %d", db.index["n"].offset, prefix)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Same bytes, no hint: Open has to scan and the bad record fails it.
	if err := os.Remove(hintPath); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); !errors.Is(err, record.ErrChecksum) {
		t.Fatalf("open without hint: %v", err)
	}
}

func TestTornTailAfterCompact(t *testing.T) {
	dir, id := compactedStore(t)
	path := filepath.Join(dir, dataFileName(id))
	good := fileSize(t, path)
	appendRaw(t, dir, id, []byte{0xff, 0xfe, 0xfd, 0xfc})

	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if fileSize(t, path) != good {
		t.Fatalf("torn tail not truncated: %d, want %d", fileSize(t, path), good)
	}
	checkKeys(t, db, map[string]string{"a": "2", "c": "3"}, []string{"b"})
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
	checkKeys(t, db, map[string]string{"a": "2", "c": "3", "n": "w"}, []string{"b"})
}

func TestCompactDropsEveryKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Compacting a store that has never held a key still publishes a file.
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("a"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("b"), []byte("2")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("b")); err != nil {
		t.Fatal(err)
	}
	if dataBytes(t, dir) == 0 {
		t.Fatal("deletes left an empty log")
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if dataBytes(t, dir) != 0 {
		t.Fatalf("compacted size %d", dataBytes(t, dir))
	}
	if len(db.index) != 0 {
		t.Fatalf("index has %d keys", len(db.index))
	}
	hintPath := filepath.Join(dir, hintFileName(db.activeID))
	entries, covered, err := readHint(hintPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	if covered != 0 || len(entries) != 0 {
		t.Fatalf("hint covered %d entries %d", covered, len(entries))
	}
	if err := db.Put([]byte("c"), []byte("3")); err != nil {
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
	checkKeys(t, db, map[string]string{"c": "3"}, []string{"a", "b"})
}

func TestCompactClosed(t *testing.T) {
	db, _ := openDB(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Compact(); !errors.Is(err, ErrClosed) {
		t.Fatalf("got %v", err)
	}
}

func TestCompactWithoutPerWriteSync(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "db")
	db, err := OpenOptions(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("a"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("a"), []byte("2")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("b"), []byte("3")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("b")); err != nil {
		t.Fatal(err)
	}
	if err := db.Compact(); err != nil {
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
	checkKeys(t, db, map[string]string{"a": "2"}, []string{"b"})
	if n := countRecords(t, filepath.Join(dir, dataFileName(db.activeID))); n != 1 {
		t.Fatalf("records %d", n)
	}
}

func TestCompactDuringPuts(t *testing.T) {
	db, dir := openDB(t)
	var wg sync.WaitGroup
	errc := make(chan error, 8)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := []byte(fmt.Sprintf("k%d", i))
			for n := 0; n < 40; n++ {
				if err := db.Put(key, []byte(fmt.Sprintf("%d", n))); err != nil {
					errc <- err
					return
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := 0; n < 8; n++ {
			if err := db.Compact(); err != nil {
				errc <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Error(err)
	}
	if t.Failed() {
		return
	}

	want := map[string]string{"k0": "39", "k1": "39", "k2": "39", "k3": "39"}
	checkKeys(t, db, want, nil)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	checkKeys(t, db, want, nil)
}

func TestHintLayout(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "000001.hint")

	body := make([]byte, 20+20+1)
	copy(body[0:4], "FHNT")
	binary.BigEndian.PutUint32(body[4:8], 1)
	binary.BigEndian.PutUint64(body[8:16], 40)
	binary.BigEndian.PutUint32(body[16:20], 1)
	binary.BigEndian.PutUint32(body[20:24], 1)
	binary.BigEndian.PutUint64(body[24:32], 0)
	binary.BigEndian.PutUint64(body[32:40], 40)
	body[40] = 'k'
	raw := append(body, checksumBytes(body)...)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	entries, covered, err := readHint(path, 40)
	if err != nil {
		t.Fatal(err)
	}
	if covered != 40 || len(entries) != 1 || entries[0].key != "k" || entries[0].offset != 0 || entries[0].size != 40 {
		t.Fatalf("entries %+v covered %d", entries, covered)
	}

	// A file shorter than the hint claims is not a match.
	if _, _, err := readHint(path, 39); err == nil {
		t.Fatal("hint accepted past the end of the data file")
	}

	raw[len(raw)-1] ^= 0xff
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readHint(path, 40); err == nil {
		t.Fatal("corrupt hint accepted")
	}

	if err := os.WriteFile(path, raw[:8], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readHint(path, 40); err == nil {
		t.Fatal("short hint accepted")
	}

	if _, _, err := readHint(filepath.Join(dir, "missing.hint"), 0); err == nil {
		t.Fatal("missing hint accepted")
	}
}

// compactedStore writes a=1, a=2, b=9, delete b, c=3, then compacts.
// It returns the directory and the compacted file id. The store is closed.
func compactedStore(t *testing.T) (string, uint32) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "db")
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, put := range []struct{ k, v string }{
		{"a", "1"},
		{"a", "2"},
		{"b", "9"},
		{"c", "3"},
	} {
		if err := db.Put([]byte(put.k), []byte(put.v)); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Delete([]byte("b")); err != nil {
		t.Fatal(err)
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	id := db.activeID
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return dir, id
}

func dataBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var n int64
	for _, name := range namesWithSuffix(t, dir, ".data") {
		n += fileSize(t, filepath.Join(dir, name))
	}
	return n
}

func namesWithSuffix(t *testing.T, dir, suffix string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func readAllRecords(t *testing.T, path string) []record.Record {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var recs []record.Record
	for {
		rec, err := record.Decode(f)
		if errors.Is(err, io.EOF) {
			return recs
		}
		if err != nil {
			t.Fatal(err)
		}
		recs = append(recs, rec)
	}
}

// writeLogEntries writes recs and returns the file size and a hint entry
// for each set. Deletes are not hinted; compaction does not keep them.
func writeLogEntries(t *testing.T, path string, recs []record.Record) (int64, []hintEntry) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var entries []hintEntry
	var end int64
	for _, rec := range recs {
		offset, err := record.Append(f, rec, false)
		if err != nil {
			t.Fatal(err)
		}
		pos, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Kind == record.Set {
			entries = append(entries, hintEntry{
				key:    string(rec.Key),
				offset: offset,
				size:   pos - offset,
			})
		}
		end = pos
	}
	return end, entries
}

func checksumBytes(b []byte) []byte {
	sum := crc32.ChecksumIEEE(b)
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], sum)
	return out[:]
}
