// Package record reads and writes one flint-kv record.
//
// On disk, big-endian:
//
//	offset  size  field
//	0       4     CRC-32/IEEE of every following byte
//	4       1     type: 1 = set, 2 = delete
//	5       4     key length
//	9       4     value length (0 for a delete)
//	13      n     key bytes, then value bytes
//
// A clean end of file is io.EOF. A record that stops early is ErrTornRecord.
package record

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
)

const (
	headerSize = 13

	// A corrupt length should not make Decode allocate a giant buffer.
	maxKeyLen = 1 << 20  // 1 MiB
	maxValLen = 64 << 20 // 64 MiB
)

// Kind is the record type stored in the header.
type Kind byte

const (
	Set Kind = 1
	Del Kind = 2
)

// Record is one set or delete.
// A delete does not store a value.
type Record struct {
	Kind  Kind
	Key   []byte
	Value []byte
}

var (
	ErrEmptyKey   = errors.New("record: empty key")
	ErrTornRecord = errors.New("record: torn record")
	ErrChecksum   = errors.New("record: checksum mismatch")
	ErrBadKind    = errors.New("record: bad record type")
	ErrTooLarge   = errors.New("record: record too large")
)

// Encode serializes rec. The key must be non-empty.
// For a delete, Value is ignored and the value length is 0.
func Encode(rec Record) ([]byte, error) {
	if len(rec.Key) == 0 {
		return nil, ErrEmptyKey
	}
	if rec.Kind != Set && rec.Kind != Del {
		return nil, ErrBadKind
	}

	value := rec.Value
	if rec.Kind == Del {
		value = nil
	}
	if len(rec.Key) > maxKeyLen || len(value) > maxValLen {
		return nil, ErrTooLarge
	}

	buf := make([]byte, headerSize+len(rec.Key)+len(value))
	buf[4] = byte(rec.Kind)
	binary.BigEndian.PutUint32(buf[5:9], uint32(len(rec.Key)))
	binary.BigEndian.PutUint32(buf[9:13], uint32(len(value)))
	copy(buf[headerSize:], rec.Key)
	copy(buf[headerSize+len(rec.Key):], value)
	binary.BigEndian.PutUint32(buf[0:4], checksum(buf[4:]))
	return buf, nil
}

// Decode reads one record from r.
// It returns io.EOF when r has no more bytes. If some of the next record
// is present but not all of it, Decode returns ErrTornRecord.
func Decode(r io.Reader) (Record, error) {
	var hdr [headerSize]byte
	// ReadFull returns io.EOF only when it reads nothing. That is a clean
	// end of file. A short header is io.ErrUnexpectedEOF.
	_, err := io.ReadFull(r, hdr[:])
	if err == io.EOF {
		return Record{}, io.EOF
	}
	if err == io.ErrUnexpectedEOF {
		return Record{}, ErrTornRecord
	}
	if err != nil {
		return Record{}, err
	}

	keyLen := binary.BigEndian.Uint32(hdr[5:9])
	valLen := binary.BigEndian.Uint32(hdr[9:13])
	if keyLen > maxKeyLen || valLen > maxValLen {
		return Record{}, ErrTooLarge
	}

	body := make([]byte, int(keyLen)+int(valLen))
	_, err = io.ReadFull(r, body)
	// The header is already consumed, so EOF here is a torn tail.
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return Record{}, ErrTornRecord
	}
	if err != nil {
		return Record{}, err
	}

	want := binary.BigEndian.Uint32(hdr[0:4])
	if checksum(hdr[4:], body) != want {
		return Record{}, ErrChecksum
	}

	kind := Kind(hdr[4])
	if kind != Set && kind != Del {
		return Record{}, ErrBadKind
	}
	if keyLen == 0 {
		return Record{}, ErrEmptyKey
	}

	rec := Record{
		Kind: kind,
		Key:  append([]byte(nil), body[:keyLen]...),
	}
	if valLen > 0 {
		rec.Value = append([]byte(nil), body[keyLen:]...)
	}
	return rec, nil
}

// Append encodes rec and writes it at the end of f.
// It returns the offset of the record's first byte.
// When sync is true, Append fsyncs the file before returning.
//
// One writer at a time. A crash mid-write can leave a torn tail;
// the next Decode of that tail returns ErrTornRecord.
func Append(f *os.File, rec Record, sync bool) (int64, error) {
	buf, err := Encode(rec)
	if err != nil {
		return 0, err
	}

	offset, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	n, err := f.Write(buf)
	if err != nil {
		return 0, err
	}
	if n != len(buf) {
		return 0, io.ErrShortWrite
	}
	if sync {
		if err := f.Sync(); err != nil {
			return 0, err
		}
	}
	return offset, nil
}

func checksum(chunks ...[]byte) uint32 {
	h := crc32.NewIEEE()
	for _, c := range chunks {
		// hash.Hash.Write never returns an error.
		h.Write(c)
	}
	return h.Sum32()
}
