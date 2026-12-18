// Package store is a Bitcask-style key-value database.
//
// A directory holds an append-only log. Open replays that log into an
// in-memory index. The index maps each live key to the file, offset, and
// size of its latest record. Put and Delete append one record and update
// the index. Get reads that one record back. Keys lists the live keys.
//
// Compact rewrites live keys into a new data file and drops overwritten
// values and tombstones. It writes a hint file so the next Open can rebuild
// the index without scanning every record. A missing or broken hint is
// ignored and the data file is scanned instead.
//
// A later set replaces an earlier one. A delete removes the key. Closing
// and opening the directory rebuilds the same index from the log. Open
// syncs every write. OpenOptions can leave that sync until Close.
package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"flint-kv/internal/record"
)

const (
	lockFile = "LOCK"

	// Data files are named 000001.data, 000002.data, and so on.
	// Compact writes the next id and then removes the older files.
	// The index records the file id so a later file overrides an earlier
	// one when a crash leaves both on disk.
	dataFileWidth = 6
)

var (
	// ErrNotFound is returned by Get when the key is not in the store.
	ErrNotFound = errors.New("store: key not found")

	// ErrEmptyKey is returned when a key has length zero.
	ErrEmptyKey = errors.New("store: empty key")

	// ErrClosed is returned when a method is used after Close.
	ErrClosed = errors.New("store: closed")

	// ErrLocked is returned when the directory is already open.
	ErrLocked = errors.New("store: directory already open")
)

// Options is the durability choice for OpenOptions.
// A zero Options leaves per-write sync off. Open sets FsyncOnWrite.
type Options struct {
	// FsyncOnWrite syncs the data file after every Put and Delete.
	// Close syncs even when this is false, so a clean shutdown still
	// flushes the log. A crash before that sync can lose the unsynced
	// tail. The next open drops a torn last record in either mode.
	FsyncOnWrite bool
}

// indexEntry is the location of the latest record for one key.
type indexEntry struct {
	file   uint32
	offset int64
	size   int64
}

// dataFile is one log file in the directory, in replay order.
type dataFile struct {
	id   uint32
	name string
}

// DB is an open database. Methods are safe for concurrent use.
type DB struct {
	mu           sync.Mutex
	dir          string
	index        map[string]indexEntry
	activeID     uint32
	active       *os.File
	readers      map[uint32]*os.File
	lock         *os.File
	closed       bool
	fsyncOnWrite bool
}

// Open opens the database in dir, creating the directory if needed.
// It replays every data file to rebuild the index. A torn tail left by
// a crash is truncated. A checksum failure is returned as-is.
//
// Each Put and Delete syncs the data file. Use OpenOptions to turn that off.
func Open(dir string) (*DB, error) {
	return OpenOptions(dir, Options{FsyncOnWrite: true})
}

// OpenOptions is Open with an explicit sync choice.
func OpenOptions(dir string, opts Options) (*DB, error) {
	if dir == "" {
		return nil, errors.New("store: empty path")
	}
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}

	lock, err := acquireLock(dir)
	if err != nil {
		return nil, err
	}
	db := &DB{
		dir:          dir,
		index:        make(map[string]indexEntry),
		readers:      make(map[uint32]*os.File),
		lock:         lock,
		fsyncOnWrite: opts.FsyncOnWrite,
	}
	// A crash mid-compaction can leave a temp file next to the real log.
	// It is not a data file. Drop it so the directory does not fill up.
	if err := removeCompactTemps(dir); err != nil {
		db.Close()
		return nil, err
	}

	files, err := listDataFiles(dir)
	if err != nil {
		db.Close()
		return nil, err
	}
	if len(files) == 0 {
		if err := db.createActive(1); err != nil {
			db.Close()
			return nil, err
		}
		return db, nil
	}

	last := files[len(files)-1].id
	for _, df := range files {
		if err := db.replayFile(df, df.id == last); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

// Put appends a set record and makes it the latest value for key.
// An empty key is rejected. value may be empty.
func (db *DB) Put(key, value []byte) error {
	if len(key) == 0 {
		return ErrEmptyKey
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return ErrClosed
	}

	offset, size, err := db.append(record.Record{Kind: record.Set, Key: key, Value: value})
	if err != nil {
		return err
	}
	// string(key) copies, so the caller can reuse the buffer.
	db.index[string(key)] = indexEntry{file: db.activeID, offset: offset, size: size}
	return nil
}

// Get returns the value stored for key.
// A missing key is ErrNotFound. An empty key is rejected.
// The returned slice is owned by the caller.
func (db *DB) Get(key []byte) ([]byte, error) {
	if len(key) == 0 {
		return nil, ErrEmptyKey
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return nil, ErrClosed
	}

	ent, ok := db.index[string(key)]
	if !ok {
		return nil, ErrNotFound
	}
	f, err := db.dataFile(ent.file)
	if err != nil {
		return nil, err
	}
	rec, err := readRecord(f, ent.offset, ent.size)
	if err != nil {
		return nil, err
	}
	if rec.Kind != record.Set || !bytes.Equal(rec.Key, key) {
		return nil, errors.New("store: index does not match record")
	}
	return rec.Value, nil
}

// Keys returns the live keys in sorted order.
// The slices are copies owned by the caller. An empty store returns
// an empty slice, not nil. A closed database returns ErrClosed.
func (db *DB) Keys() ([][]byte, error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return nil, ErrClosed
	}
	names := make([]string, 0, len(db.index))
	for k := range db.index {
		names = append(names, k)
	}
	sort.Strings(names)
	keys := make([][]byte, len(names))
	for i, k := range names {
		keys[i] = []byte(k)
	}
	return keys, nil
}

// Delete appends a tombstone and drops key from the index.
// Deleting a key that is already absent does not write a record.
// An empty key is rejected.
func (db *DB) Delete(key []byte) error {
	if len(key) == 0 {
		return ErrEmptyKey
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return ErrClosed
	}
	if _, ok := db.index[string(key)]; !ok {
		return nil
	}
	if _, _, err := db.append(record.Record{Kind: record.Del, Key: key}); err != nil {
		return err
	}
	delete(db.index, string(key))
	return nil
}

// Close flushes and closes the database.
// Further Put, Get, Delete, Keys, and Compact calls return ErrClosed.
// Close is safe to call more than once.
func (db *DB) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return nil
	}
	db.closed = true

	var first error
	keep := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	if db.active != nil {
		keep(db.active.Sync())
		keep(db.active.Close())
		db.active = nil
	}
	for id, f := range db.readers {
		keep(f.Close())
		delete(db.readers, id)
	}
	if db.lock != nil {
		keep(syscall.Flock(int(db.lock.Fd()), syscall.LOCK_UN))
		keep(db.lock.Close())
		db.lock = nil
	}
	return first
}

func (db *DB) createActive(id uint32) error {
	path := filepath.Join(db.dir, dataFileName(id))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	// Persist the directory entry before acknowledging the new file.
	if err := syncDir(db.dir); err != nil {
		f.Close()
		return err
	}
	db.active = f
	db.activeID = id
	return nil
}

func (db *DB) replayFile(df dataFile, active bool) error {
	flag := os.O_RDONLY
	if active {
		flag = os.O_RDWR
	}
	f, err := os.OpenFile(filepath.Join(db.dir, df.name), flag, 0)
	if err != nil {
		return err
	}

	end, err := db.buildIndex(f, df.id)
	if errors.Is(err, record.ErrTornRecord) {
		// The tail is a partial write from a crash. Drop it so the next
		// append is not hidden behind bytes Decode will never skip.
		if terr := f.Truncate(end); terr != nil {
			f.Close()
			return terr
		}
		if terr := f.Sync(); terr != nil {
			f.Close()
			return terr
		}
		if _, terr := f.Seek(end, io.SeekStart); terr != nil {
			f.Close()
			return terr
		}
		err = nil
	}
	if err != nil {
		f.Close()
		return err
	}
	if active {
		db.active = f
		db.activeID = df.id
		return nil
	}
	db.readers[df.id] = f
	return nil
}

// buildIndex loads the records in f into the index.
// A valid hint file fills the compacted prefix. Bytes past the length
// the hint covers are scanned, which is where writes after compaction
// land. A missing or bad hint scans the whole file.
// The returned offset is the first byte after the last good record.
func (db *DB) buildIndex(f *os.File, fileID uint32) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	size := info.Size()
	entries, covered, herr := readHint(filepath.Join(db.dir, hintFileName(fileID)), size)
	if herr == nil {
		for _, e := range entries {
			db.index[e.key] = indexEntry{file: fileID, offset: e.offset, size: e.size}
		}
		if covered == size {
			return size, nil
		}
		return replayFrom(f, fileID, db.index, covered)
	}
	return replayFrom(f, fileID, db.index, 0)
}

// replayFrom applies records in f to index, starting at start.
// It returns the offset just past the last good record.
// On a torn tail the error is record.ErrTornRecord and the offset is
// still the last good byte boundary.
func replayFrom(f *os.File, fileID uint32, index map[string]indexEntry, start int64) (int64, error) {
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return start, err
	}
	offset := start
	for {
		rec, err := record.Decode(f)
		if errors.Is(err, io.EOF) {
			return offset, nil
		}
		if err != nil {
			return offset, err
		}
		pos, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return offset, err
		}
		switch rec.Kind {
		case record.Set:
			index[string(rec.Key)] = indexEntry{
				file:   fileID,
				offset: offset,
				size:   pos - offset,
			}
		case record.Del:
			delete(index, string(rec.Key))
		default:
			return offset, fmt.Errorf("store: bad record kind %d", rec.Kind)
		}
		offset = pos
	}
}

// append writes rec to the active file and returns its offset and size.
// A failed write is truncated back so a torn tail cannot sit in front of
// the next record. The caller holds db.mu.
func (db *DB) append(rec record.Record) (int64, int64, error) {
	before, err := db.active.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, 0, err
	}
	offset, err := record.Append(db.active, rec, db.fsyncOnWrite)
	if err != nil {
		if terr := db.active.Truncate(before); terr != nil {
			return 0, 0, errors.Join(err, terr)
		}
		return 0, 0, err
	}
	if offset != before {
		return 0, 0, fmt.Errorf("store: append offset %d, file size was %d", offset, before)
	}
	pos, err := db.active.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, 0, err
	}
	return offset, pos - offset, nil
}

func (db *DB) dataFile(id uint32) (*os.File, error) {
	if id == db.activeID {
		return db.active, nil
	}
	f, ok := db.readers[id]
	if !ok {
		return nil, fmt.Errorf("store: data file %d is not open", id)
	}
	return f, nil
}

func readRecord(f *os.File, offset, size int64) (record.Record, error) {
	if size <= 0 {
		return record.Record{}, fmt.Errorf("store: bad record size %d", size)
	}
	n := int(size)
	if int64(n) != size {
		return record.Record{}, fmt.Errorf("store: record size %d does not fit", size)
	}
	buf := make([]byte, n)
	if _, err := f.ReadAt(buf, offset); err != nil {
		return record.Record{}, err
	}
	return record.Decode(bytes.NewReader(buf))
}

func listDataFiles(dir string) ([]dataFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []dataFile
	seen := make(map[uint32]string)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		id, ok := parseDataFile(e.Name())
		if !ok {
			continue
		}
		if prev, dup := seen[id]; dup {
			return nil, fmt.Errorf("store: data file id %d is both %s and %s", id, prev, e.Name())
		}
		seen[id] = e.Name()
		files = append(files, dataFile{id: id, name: e.Name()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].id < files[j].id })
	return files, nil
}

func parseDataFile(name string) (uint32, bool) {
	return parseFileID(name, ".data")
}

func parseFileID(name, suffix string) (uint32, bool) {
	base, ok := strings.CutSuffix(name, suffix)
	if !ok || base == "" {
		return 0, false
	}
	for _, c := range base {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(base, 10, 32)
	if err != nil || n == 0 {
		return 0, false
	}
	return uint32(n), true
}

func dataFileName(id uint32) string {
	return fmt.Sprintf("%0*d.data", dataFileWidth, id)
}

func acquireLock(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		f.Close()
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return f, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
