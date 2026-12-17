package store

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
)

const (
	hintMagic   = "FHNT"
	hintVersion = 1

	// hintHeader is magic, version, covered data-file length, and entry count.
	hintHeader = 20
	hintTail   = 4

	// A hint entry stores the key, not the value. Cap it so a bad count
	// cannot force a huge allocation. A larger hint is treated as unreadable
	// and Open scans the data file instead.
	maxHintBytes = 256 << 20
	maxHintKey   = 1 << 20
	minRecord    = 13
)

// hintEntry is one live key in a compacted data file.
// offset and size locate the record. The value stays in the data file.
type hintEntry struct {
	key    string
	offset int64
	size   int64
}

func hintFileName(id uint32) string {
	return fmt.Sprintf("%0*d.hint", dataFileWidth, id)
}

func parseHintFile(name string) (uint32, bool) {
	return parseFileID(name, ".hint")
}

// writeHintFile writes a checksummed snapshot of entries.
// dataSize is how many bytes of the data file those entries cover.
// Later appends sit past that length and are not listed here.
func writeHintFile(path string, dataSize int64, entries []hintEntry) error {
	if dataSize < 0 {
		return fmt.Errorf("store: hint covers %d bytes", dataSize)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	err = writeHint(f, dataSize, entries)
	if err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func writeHint(w io.Writer, dataSize int64, entries []hintEntry) error {
	h := crc32.NewIEEE()
	mw := io.MultiWriter(w, h)

	var hdr [hintHeader]byte
	copy(hdr[0:4], hintMagic)
	binary.BigEndian.PutUint32(hdr[4:8], hintVersion)
	binary.BigEndian.PutUint64(hdr[8:16], uint64(dataSize))
	if uint64(len(entries)) > math.MaxUint32 {
		return fmt.Errorf("store: hint has %d entries", len(entries))
	}
	binary.BigEndian.PutUint32(hdr[16:20], uint32(len(entries)))
	if _, err := mw.Write(hdr[:]); err != nil {
		return err
	}

	covered := uint64(dataSize)
	var prefix [20]byte
	for _, e := range entries {
		if err := checkHintEntry(e, covered); err != nil {
			return err
		}
		binary.BigEndian.PutUint32(prefix[0:4], uint32(len(e.key)))
		binary.BigEndian.PutUint64(prefix[4:12], uint64(e.offset))
		binary.BigEndian.PutUint64(prefix[12:20], uint64(e.size))
		if _, err := mw.Write(prefix[:]); err != nil {
			return err
		}
		if _, err := io.WriteString(mw, e.key); err != nil {
			return err
		}
	}

	var sum [hintTail]byte
	binary.BigEndian.PutUint32(sum[:], h.Sum32())
	_, err := w.Write(sum[:])
	return err
}

func checkHintEntry(e hintEntry, covered uint64) error {
	if len(e.key) == 0 || len(e.key) > maxHintKey {
		return fmt.Errorf("store: hint key length %d", len(e.key))
	}
	if e.offset < 0 || e.size < minRecord {
		return fmt.Errorf("store: hint entry offset %d size %d", e.offset, e.size)
	}
	off := uint64(e.offset)
	sz := uint64(e.size)
	if off > covered || sz > covered-off {
		return fmt.Errorf("store: hint entry at %d size %d past %d", e.offset, e.size, covered)
	}
	return nil
}

// readHint loads a hint file for a data file of fileSize bytes.
// It returns the live keys and the data-file prefix they cover.
// A missing, short, or corrupt file returns an error so the caller can
// scan the data file instead.
func readHint(path string, fileSize int64) ([]hintEntry, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, err
	}
	if info.Size() < hintHeader+hintTail || info.Size() > maxHintBytes {
		return nil, 0, fmt.Errorf("store: hint file is %d bytes", info.Size())
	}
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	if len(buf) < hintHeader+hintTail {
		return nil, 0, fmt.Errorf("store: hint file is %d bytes", len(buf))
	}

	body := buf[:len(buf)-hintTail]
	want := binary.BigEndian.Uint32(buf[len(buf)-hintTail:])
	if crc32.ChecksumIEEE(body) != want {
		return nil, 0, fmt.Errorf("store: hint checksum mismatch")
	}
	if string(body[0:4]) != hintMagic {
		return nil, 0, fmt.Errorf("store: bad hint magic")
	}
	version := binary.BigEndian.Uint32(body[4:8])
	if version != hintVersion {
		return nil, 0, fmt.Errorf("store: hint version %d", version)
	}
	covered := binary.BigEndian.Uint64(body[8:16])
	if fileSize < 0 || covered > uint64(fileSize) {
		return nil, 0, fmt.Errorf("store: hint covers %d bytes, file is %d", covered, fileSize)
	}
	count := binary.BigEndian.Uint32(body[16:20])
	remain := len(body) - hintHeader
	// 21 bytes is the smallest entry: 20 bytes of lengths plus a one-byte key.
	if int(count) > remain/21 {
		return nil, 0, fmt.Errorf("store: hint count %d does not fit", count)
	}

	entries := make([]hintEntry, 0, count)
	p := hintHeader
	for i := uint32(0); i < count; i++ {
		if len(body)-p < 20 {
			return nil, 0, fmt.Errorf("store: hint entry truncated")
		}
		keyLen := binary.BigEndian.Uint32(body[p : p+4])
		off := binary.BigEndian.Uint64(body[p+4 : p+12])
		sz := binary.BigEndian.Uint64(body[p+12 : p+20])
		p += 20
		if keyLen == 0 || keyLen > maxHintKey || int(keyLen) > len(body)-p {
			return nil, 0, fmt.Errorf("store: hint key length %d", keyLen)
		}
		key := string(body[p : p+int(keyLen)])
		p += int(keyLen)
		if sz < minRecord || off > covered || sz > covered-off {
			return nil, 0, fmt.Errorf("store: hint entry at %d size %d past %d", off, sz, covered)
		}
		entries = append(entries, hintEntry{key: key, offset: int64(off), size: int64(sz)})
	}
	if p != len(body) {
		return nil, 0, fmt.Errorf("store: hint has trailing bytes")
	}
	return entries, int64(covered), nil
}
