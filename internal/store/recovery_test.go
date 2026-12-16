package store

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"flint-kv/internal/record"
)

// recordHeader is the on-disk header: crc, type, key length, value length.
const recordHeader = 13

// abandon closes db the way a crashed process would.
// The data file is not synced. Descriptors are released and the lock is
// dropped, so the directory can be opened again. Bytes already written
// stay in the file. db must not be used after abandon.
func abandon(t *testing.T, db *DB) {
	t.Helper()
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		t.Fatal("abandon: store already closed")
	}
	db.closed = true

	if db.active != nil {
		if err := db.active.Close(); err != nil {
			t.Fatal(err)
		}
		db.active = nil
	}
	for id, f := range db.readers {
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		delete(db.readers, id)
	}
	if db.lock != nil {
		if err := syscall.Flock(int(db.lock.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
		if err := db.lock.Close(); err != nil {
			t.Fatal(err)
		}
		db.lock = nil
	}
}

// appendTornRecord writes the first n bytes of rec onto a data file.
// n is short of a full record, which is the tail a crash mid-write leaves.
// The store must not have the file open.
func appendTornRecord(t *testing.T, dir string, id uint32, rec record.Record, n int) {
	t.Helper()
	buf, err := record.Encode(rec)
	if err != nil {
		t.Fatal(err)
	}
	if n <= 0 || n >= len(buf) {
		t.Fatalf("torn cut %d, record length %d", n, len(buf))
	}
	appendRaw(t, dir, id, buf[:n])
}

// appendRaw writes b at the end of a data file.
// The store must not have the file open.
func appendRaw(t *testing.T, dir string, id uint32, b []byte) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, dataFileName(id)), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func checkKeys(t *testing.T, db *DB, want map[string]string, absent []string) {
	t.Helper()
	for k, v := range want {
		got, err := db.Get([]byte(k))
		if err != nil {
			t.Fatalf("get %s: %v", k, err)
		}
		if string(got) != v {
			t.Fatalf("get %s: got %q, want %q", k, got, v)
		}
	}
	for _, k := range absent {
		_, err := db.Get([]byte(k))
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("get %s: got %v", k, err)
		}
	}
}

// TestCrashRecovery writes a log, drops the process without Close, and
// sometimes leaves a partial last record. Reopen keeps the finished
// records, drops the tail, and accepts a new write that survives another open.
//
// Both sync modes are covered. This is process death after Write returned,
// so the page cache still holds the bytes. Losing a finished but unsynced
// record takes a power failure, which this test cannot stage.
func TestCrashRecovery(t *testing.T) {
	type wr struct {
		del bool
		key string
		val string
	}
	cases := []struct {
		name   string
		writes []wr
		tear   string
		want   map[string]string
		absent []string
	}{
		{
			name: "abandon",
			writes: []wr{
				{key: "a", val: "1"},
				{key: "a", val: "2"},
				{key: "b", val: "3"},
				{del: true, key: "b"},
				{key: "c", val: "4"},
			},
			want:   map[string]string{"a": "2", "c": "4"},
			absent: []string{"b"},
		},
		{
			name: "torn_header",
			writes: []wr{
				{key: "a", val: "1"},
				{key: "b", val: "2"},
			},
			tear:   "header",
			want:   map[string]string{"a": "1", "b": "2"},
			absent: []string{"torn"},
		},
		{
			name: "torn_value",
			writes: []wr{
				{key: "k", val: "hello"},
				{key: "other", val: "stay"},
			},
			tear:   "value",
			want:   map[string]string{"k": "hello", "other": "stay"},
			absent: []string{"extra"},
		},
		{
			name: "torn_after_delete",
			writes: []wr{
				{key: "a", val: "1"},
				{key: "b", val: "2"},
				{del: true, key: "a"},
				{key: "c", val: "3"},
			},
			tear:   "value",
			want:   map[string]string{"b": "2", "c": "3"},
			absent: []string{"a", "extra"},
		},
		{
			name: "garbage_tail",
			writes: []wr{
				{key: "x", val: "yes"},
				{key: "y", val: "ok"},
			},
			tear: "garbage",
			want: map[string]string{"x": "yes", "y": "ok"},
		},
	}

	modes := []struct {
		name string
		opts Options
	}{
		{name: "fsync", opts: Options{FsyncOnWrite: true}},
		{name: "nosync", opts: Options{}},
	}

	for _, mode := range modes {
		for _, tc := range cases {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				dir := filepath.Join(t.TempDir(), "db")
				db, err := OpenOptions(dir, mode.opts)
				if err != nil {
					t.Fatal(err)
				}
				if db.fsyncOnWrite != mode.opts.FsyncOnWrite {
					t.Fatalf("fsyncOnWrite %v", db.fsyncOnWrite)
				}
				for _, w := range tc.writes {
					if w.del {
						if err := db.Delete([]byte(w.key)); err != nil {
							t.Fatal(err)
						}
						continue
					}
					if err := db.Put([]byte(w.key), []byte(w.val)); err != nil {
						t.Fatal(err)
					}
				}
				id := db.activeID
				path := filepath.Join(dir, dataFileName(id))
				abandon(t, db)

				good := fileSize(t, path)
				switch tc.tear {
				case "":
				case "header":
					// 6 bytes is inside the 13-byte header.
					appendTornRecord(t, dir, id, record.Record{
						Kind:  record.Set,
						Key:   []byte("torn"),
						Value: []byte("nope"),
					}, 6)
				case "value":
					rec := record.Record{
						Kind:  record.Set,
						Key:   []byte("extra"),
						Value: []byte("0123456789abcdef"),
					}
					// Stop halfway through the value, past the header and key.
					n := recordHeader + len(rec.Key) + len(rec.Value)/2
					appendTornRecord(t, dir, id, rec, n)
				case "garbage":
					appendRaw(t, dir, id, []byte{0xff, 0xfe, 0xfd, 0xfc, 0xfb, 0xfa, 0xf9, 0xf8})
				default:
					t.Fatalf("bad tear %q", tc.tear)
				}
				if tc.tear != "" && fileSize(t, path) <= good {
					t.Fatal("torn tail did not grow the file")
				}

				db, err = Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				if got := fileSize(t, path); got != good {
					t.Fatalf("recovered size %d, want %d", got, good)
				}
				if n := countRecords(t, path); n != len(tc.writes) {
					t.Fatalf("records %d, want %d", n, len(tc.writes))
				}
				checkKeys(t, db, tc.want, tc.absent)

				if err := db.Put([]byte("zz"), []byte("ok")); err != nil {
					t.Fatal(err)
				}
				if db.index["zz"].offset != good {
					t.Fatalf("put landed at %d, log ended at %d", db.index["zz"].offset, good)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}

				db, err = Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				want := map[string]string{"zz": "ok"}
				for k, v := range tc.want {
					want[k] = v
				}
				checkKeys(t, db, want, tc.absent)
				if n := countRecords(t, path); n != len(tc.writes)+1 {
					t.Fatalf("records after rewrite %d, want %d", n, len(tc.writes)+1)
				}
			})
		}
	}
}

func TestEmptyDataFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, dataFileName(1))
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(db.index) != 0 {
		t.Fatalf("index has %d keys", len(db.index))
	}
	if fileSize(t, path) != 0 {
		t.Fatalf("empty file grew to %d", fileSize(t, path))
	}
	if err := db.Put([]byte("a"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if db.index["a"].offset != 0 {
		t.Fatalf("first put at %d", db.index["a"].offset)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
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
	if string(got) != "1" {
		t.Fatalf("got %q", got)
	}
	if n := countRecords(t, path); n != 1 {
		t.Fatalf("records %d", n)
	}
}

func TestFsyncOnWrite(t *testing.T) {
	db, _ := openDB(t)
	if !db.fsyncOnWrite {
		t.Fatal("Open left per-write sync off")
	}

	if _, err := OpenOptions("", Options{}); err == nil {
		t.Fatal("empty path opened")
	}

	dir := filepath.Join(t.TempDir(), "db")
	db, err := OpenOptions(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if db.fsyncOnWrite {
		t.Fatal("zero Options synced each write")
	}
	if err := db.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	// Close is the flush point when FsyncOnWrite is off.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(dir)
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

// Golden logs live in testdata. Each .data file is a log with a torn or
// empty tail. The .golden file next to it is what Open should keep:
//
//	size <bytes kept>
//	records <complete records>
//	tail <bytes discarded>
//	key=value
//	-absent
//
// Lines starting with # are comments. The files were built with record.Encode,
// then cut: torn_header stops 6 bytes into the next header, torn_value and
// torn_after_delete stop halfway through a value, garbage_tail is 8 raw bytes.
func TestRecoveryGolden(t *testing.T) {
	names := []string{
		"empty",
		"torn_header",
		"torn_value",
		"torn_after_delete",
		"garbage_tail",
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			spec := readGolden(t, filepath.Join("testdata", name+".golden"))
			src := filepath.Join("testdata", name+".data")
			raw, err := os.ReadFile(src)
			if err != nil {
				t.Fatal(err)
			}
			if int64(len(raw)) != spec.size+spec.tail {
				t.Fatalf("fixture is %d bytes, size %d + tail %d", len(raw), spec.size, spec.tail)
			}

			dir := t.TempDir()
			path := filepath.Join(dir, dataFileName(1))
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				t.Fatal(err)
			}

			db, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := fileSize(t, path); got != spec.size {
				t.Fatalf("recovered size %d, want %d", got, spec.size)
			}
			if n := countRecords(t, path); n != spec.records {
				t.Fatalf("records %d, want %d", n, spec.records)
			}
			checkKeys(t, db, spec.want, spec.absent)

			if err := db.Put([]byte("zz"), []byte("ok")); err != nil {
				t.Fatal(err)
			}
			if db.index["zz"].offset != spec.size {
				t.Fatalf("put landed at %d, log ended at %d", db.index["zz"].offset, spec.size)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			db, err = Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			want := map[string]string{"zz": "ok"}
			for k, v := range spec.want {
				want[k] = v
			}
			checkKeys(t, db, want, spec.absent)
			if n := countRecords(t, path); n != spec.records+1 {
				t.Fatalf("records after rewrite %d, want %d", n, spec.records+1)
			}
		})
	}
}

type goldenFile struct {
	size    int64
	records int
	tail    int64
	want    map[string]string
	absent  []string
}

func readGolden(t *testing.T, path string) goldenFile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	spec := goldenFile{want: map[string]string{}}
	var sawSize, sawRecords, sawTail bool
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		where := path + ":" + strconv.Itoa(i+1)
		switch {
		case strings.HasPrefix(line, "size "):
			spec.size, err = strconv.ParseInt(strings.TrimPrefix(line, "size "), 10, 64)
			if err != nil {
				t.Fatalf("%s: %v", where, err)
			}
			sawSize = true
		case strings.HasPrefix(line, "records "):
			spec.records, err = strconv.Atoi(strings.TrimPrefix(line, "records "))
			if err != nil {
				t.Fatalf("%s: %v", where, err)
			}
			sawRecords = true
		case strings.HasPrefix(line, "tail "):
			spec.tail, err = strconv.ParseInt(strings.TrimPrefix(line, "tail "), 10, 64)
			if err != nil {
				t.Fatalf("%s: %v", where, err)
			}
			sawTail = true
		case strings.HasPrefix(line, "-"):
			key := strings.TrimPrefix(line, "-")
			if key == "" {
				t.Fatalf("%s: empty absent key", where)
			}
			spec.absent = append(spec.absent, key)
		default:
			key, val, ok := strings.Cut(line, "=")
			if !ok || key == "" {
				t.Fatalf("%s: bad line %q", where, line)
			}
			if _, dup := spec.want[key]; dup {
				t.Fatalf("%s: duplicate key %s", where, key)
			}
			spec.want[key] = val
		}
	}
	if !sawSize || !sawRecords || !sawTail {
		t.Fatalf("%s: need size, records, and tail", path)
	}
	return spec
}
