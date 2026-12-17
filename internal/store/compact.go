package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"flint-kv/internal/record"
)

func dataTempName(id uint32) string {
	return dataFileName(id) + ".tmp"
}

func hintTempName(id uint32) string {
	return hintFileName(id) + ".tmp"
}

// Compact rewrites every live key into a new data file.
//
// Deleted keys and overwritten values are left out, so the log shrinks.
// The new file is written under a temporary name, synced, and renamed into
// place. The directory is synced after the rename. Older data files are
// removed only once that new file is visible.
//
// A crash before the rename leaves the old log. Open ignores the temporary
// file. A crash after the rename leaves a finished data file. If an older
// file is still there too, replay still agrees: the old log has the deletes,
// and the new file has the live values.
//
// Compact also writes a hint file beside the new log. Open rebuilds the
// index from it, and scans the data file if the hint is missing or bad.
// Reads and writes work after Compact returns.
func (db *DB) Compact() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return ErrClosed
	}
	if err := removeCompactTemps(db.dir); err != nil {
		return err
	}

	newID := db.nextFileID()
	dataTmp := filepath.Join(db.dir, dataTempName(newID))
	hintTmp := filepath.Join(db.dir, hintTempName(newID))
	dataPath := filepath.Join(db.dir, dataFileName(newID))
	hintPath := filepath.Join(db.dir, hintFileName(newID))

	tmp, err := os.OpenFile(dataTmp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	index, entries, dataSize, err := db.writeCompacted(tmp, newID)
	if err != nil {
		tmp.Close()
		os.Remove(dataTmp)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(dataTmp)
		return err
	}
	if err := writeHintFile(hintTmp, dataSize, entries); err != nil {
		tmp.Close()
		os.Remove(dataTmp)
		os.Remove(hintTmp)
		return err
	}

	// Renaming publishes a complete file. After this, append to that file
	// even if the hint or the old-file cleanup fails.
	if err := os.Rename(dataTmp, dataPath); err != nil {
		tmp.Close()
		os.Remove(dataTmp)
		os.Remove(hintTmp)
		return err
	}
	hintErr := os.Rename(hintTmp, hintPath)
	if hintErr != nil {
		os.Remove(hintTmp)
	}
	// Make the new name durable before unlinking the log it replaces.
	dirErr := syncDir(db.dir)
	adoptErr := db.adoptCompacted(tmp, newID, index)
	if dirErr != nil {
		return errors.Join(hintErr, dirErr, adoptErr)
	}
	return errors.Join(hintErr, adoptErr, db.removeReplacedFiles(newID))
}

func (db *DB) nextFileID() uint32 {
	id := db.activeID
	for rid := range db.readers {
		if rid > id {
			id = rid
		}
	}
	return id + 1
}

// writeCompacted copies the newest value of each live key to f.
// Keys are written in sorted order so the file layout is stable.
func (db *DB) writeCompacted(f *os.File, newID uint32) (map[string]indexEntry, []hintEntry, int64, error) {
	keys := make([]string, 0, len(db.index))
	for k := range db.index {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	index := make(map[string]indexEntry, len(keys))
	entries := make([]hintEntry, 0, len(keys))
	var end int64
	for _, k := range keys {
		ent := db.index[k]
		src, err := db.dataFile(ent.file)
		if err != nil {
			return nil, nil, 0, err
		}
		rec, err := readRecord(src, ent.offset, ent.size)
		if err != nil {
			return nil, nil, 0, err
		}
		if rec.Kind != record.Set || string(rec.Key) != k {
			return nil, nil, 0, errors.New("store: index does not match record")
		}
		offset, err := record.Append(f, rec, false)
		if err != nil {
			return nil, nil, 0, err
		}
		pos, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, nil, 0, err
		}
		size := pos - offset
		if size < minRecord {
			return nil, nil, 0, fmt.Errorf("store: compacted record size %d", size)
		}
		index[k] = indexEntry{file: newID, offset: offset, size: size}
		entries = append(entries, hintEntry{key: k, offset: offset, size: size})
		end = pos
	}
	return index, entries, end, nil
}

// adoptCompacted makes tmp the active log and closes the files it replaces.
// The old directory entries are removed separately, after the new name is synced.
func (db *DB) adoptCompacted(tmp *os.File, newID uint32, index map[string]indexEntry) error {
	oldActive := db.active
	oldReaders := db.readers
	db.active = tmp
	db.activeID = newID
	db.index = index
	db.readers = make(map[uint32]*os.File)

	var first error
	keep := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	if oldActive != nil {
		keep(oldActive.Close())
	}
	for _, f := range oldReaders {
		keep(f.Close())
	}
	return first
}

// removeReplacedFiles unlinks every data file and hint except id.
func (db *DB) removeReplacedFiles(id uint32) error {
	entries, err := os.ReadDir(db.dir)
	if err != nil {
		return err
	}
	var first error
	keep := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if fid, ok := parseDataFile(name); ok && fid != id {
			keep(os.Remove(filepath.Join(db.dir, name)))
			continue
		}
		if hid, ok := parseHintFile(name); ok && hid != id {
			keep(os.Remove(filepath.Join(db.dir, name)))
		}
	}
	keep(syncDir(db.dir))
	return first
}

// removeCompactTemps drops leftover files from a crash mid-compaction.
// Those names are not data files. Open removes them so they do not pile up.
func removeCompactTemps(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".data.tmp") || strings.HasSuffix(name, ".hint.tmp") {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
