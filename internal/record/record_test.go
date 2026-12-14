package record

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestRoundTripSet(t *testing.T) {
	cases := []Record{
		{Kind: Set, Key: []byte("name"), Value: []byte("ada")},
		{Kind: Set, Key: []byte("empty"), Value: nil},
		{Kind: Set, Key: []byte{0x00, 0xff}, Value: []byte("bin\x00ary")},
	}
	for _, rec := range cases {
		buf, err := Encode(rec)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Decode(bytes.NewReader(buf))
		if err != nil {
			t.Fatal(err)
		}
		if got.Kind != Set || !bytes.Equal(got.Key, rec.Key) || !bytes.Equal(got.Value, rec.Value) {
			t.Fatalf("got kind=%d key=%q value=%q", got.Kind, got.Key, got.Value)
		}
	}
}

func TestRoundTripDel(t *testing.T) {
	// Value is ignored on a delete. The record stores the key and nothing else.
	rec := Record{Kind: Del, Key: []byte("name"), Value: []byte("leftover")}
	buf, err := Encode(rec)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(bytes.NewReader(buf))
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != Del || !bytes.Equal(got.Key, rec.Key) || len(got.Value) != 0 {
		t.Fatalf("got kind=%d key=%q value=%q", got.Kind, got.Key, got.Value)
	}
}

func TestCleanEOF(t *testing.T) {
	_, err := Decode(bytes.NewReader(nil))
	if !errors.Is(err, io.EOF) {
		t.Fatalf("empty reader: got %v", err)
	}

	buf, err := Encode(Record{Kind: Set, Key: []byte("k"), Value: []byte("v")})
	if err != nil {
		t.Fatal(err)
	}
	r := bytes.NewReader(buf)
	if _, err := Decode(r); err != nil {
		t.Fatal(err)
	}
	_, err = Decode(r)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("after last record: got %v", err)
	}
}

func TestTornTail(t *testing.T) {
	buf, err := Encode(Record{Kind: Set, Key: []byte("name"), Value: []byte("ada")})
	if err != nil {
		t.Fatal(err)
	}

	// A prefix of a record is not a clean EOF, at every cut that is short of a full record.
	cuts := []int{1, 4, headerSize, headerSize + 1, len(buf) - 1}
	for _, n := range cuts {
		_, err := Decode(bytes.NewReader(buf[:n]))
		if !errors.Is(err, ErrTornRecord) {
			t.Fatalf("cut %d: got %v", n, err)
		}
		if errors.Is(err, io.EOF) {
			t.Fatalf("cut %d: torn record looked like EOF", n)
		}
	}

	// A finished record, then a partial one, then nothing.
	torn := append(append([]byte{}, buf...), buf[:5]...)
	r := bytes.NewReader(torn)
	if _, err := Decode(r); err != nil {
		t.Fatal(err)
	}
	_, err = Decode(r)
	if !errors.Is(err, ErrTornRecord) {
		t.Fatalf("tail: got %v", err)
	}
	if errors.Is(err, io.EOF) {
		t.Fatal("tail looked like EOF")
	}
}

func TestChecksumBitFlip(t *testing.T) {
	buf, err := Encode(Record{Kind: Set, Key: []byte("name"), Value: []byte("ada")})
	if err != nil {
		t.Fatal(err)
	}
	// Flip a value byte. The CRC field itself is left alone.
	buf[len(buf)-1] ^= 0x01

	_, err = Decode(bytes.NewReader(buf))
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("got %v", err)
	}
}

func TestEmptyKey(t *testing.T) {
	_, err := Encode(Record{Kind: Set, Key: nil, Value: []byte("x")})
	if !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("encode set: got %v", err)
	}
	_, err = Encode(Record{Kind: Del, Key: []byte{}})
	if !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("encode del: got %v", err)
	}

	// A checksum-valid record with key length 0 is still rejected.
	var hdr [headerSize]byte
	hdr[4] = byte(Set)
	binary.BigEndian.PutUint32(hdr[0:4], checksum(hdr[4:]))
	_, err = Decode(bytes.NewReader(hdr[:]))
	if !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("decode: got %v", err)
	}
}

func TestAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	off1, err := Append(f, Record{Kind: Set, Key: []byte("k"), Value: []byte("v")}, true)
	if err != nil {
		t.Fatal(err)
	}
	if off1 != 0 {
		t.Fatalf("first offset %d", off1)
	}
	off2, err := Append(f, Record{Kind: Del, Key: []byte("k")}, false)
	if err != nil {
		t.Fatal(err)
	}
	if off2 <= off1 {
		t.Fatalf("second offset %d", off2)
	}

	if _, err := Append(f, Record{Kind: Set, Key: nil, Value: []byte("nope")}, false); !errors.Is(err, ErrEmptyKey) {
		t.Fatalf("append empty key: got %v", err)
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	got, err := Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != Set || string(got.Key) != "k" || string(got.Value) != "v" {
		t.Fatalf("first: %+v", got)
	}
	got, err = Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != Del || string(got.Key) != "k" || len(got.Value) != 0 {
		t.Fatalf("second: %+v", got)
	}
	if _, err := Decode(f); !errors.Is(err, io.EOF) {
		t.Fatalf("eof: got %v", err)
	}
}

func TestTooLarge(t *testing.T) {
	var hdr [headerSize]byte
	binary.BigEndian.PutUint32(hdr[5:9], maxKeyLen+1)
	_, err := Decode(bytes.NewReader(hdr[:]))
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v", err)
	}
}
