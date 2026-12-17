# flint-kv

A small crash-safe key-value store in Go. The design follows Bitcask: an append-only log on disk, an in-memory hash index, and compaction when the log gets stale.

The `flint` command still only prints help. The record format lives in `internal/record`. The store API lives in `internal/store`.

## Bitcask

A write never edits an old record in place. `Put` appends one record to the end of a data file and updates a hash map in memory. The map stores the file, offset, and size of the latest record for that key. `Get` looks up that location and reads that one record. Old copies of a key stay in the file until compaction.

Opening a directory replays the log into a new map. Later sets override earlier ones, and a delete removes the key, so the map matches the log. A torn tail left by a crash is truncated. A bad checksum fails the open. See Durability for when a finished record is on disk.

A delete is also an append: a tombstone record. The index drops the key, and later reads miss.

Each record starts with a CRC32 over the rest of the bytes. If the process dies mid-write, the tail is short of a full record and is rejected; that is not a clean end of file. A bit flip in a finished record fails the checksum. Earlier records are still intact because nothing rewrote them.

Compaction copies the newest live value of each key into a new data file and skips tombstones and overwritten values. The new file is synced and renamed into place, then the old log is removed. A hint file next to it lets the next open skip a full scan. See Compaction.

```
                 +---------------------------+
  Put(k, v) ---> | append-only data log      |
                 +---------------------------+
                        ^                 |
                        |                 | offset of the latest record
                        |                 v
                 +---------------------------+
  Get(k) ------> | in-memory hash index      |
                 +---------------------------+

Compaction rewrites the log with only the newest live value
for each key, then rebuilds the index.
```

## Record layout

A record is a small length-prefixed blob. Multi-byte integers are big-endian. The CRC32 uses the IEEE polynomial (`hash/crc32`) and covers every byte after the checksum field. Type 1 is a set and stores the value. Type 2 is a delete: a tombstone with a value length of 0. An empty key is rejected. Keys are at most 1 MiB and values at most 64 MiB, so a corrupt length cannot force a huge allocation.

| offset | bytes | field |
| --- | --- | --- |
| 0 | 4 | crc32 of the following bytes |
| 4 | 1 | type (1 = set, 2 = delete) |
| 5 | 4 | key length |
| 9 | 4 | value length |
| 13 | key length | key |
| 13 + key length | value length | value |

## Durability

`Open` syncs the data file after every `Put` and `Delete`. When the call returns, that record is on stable storage. `Close` syncs again.

`OpenOptions` with `FsyncOnWrite` set to false skips the per-write sync. The bytes stay in the operating system cache until `Close`, which still syncs. That batches many writes into one flush at shutdown. A crash before `Close` can lose that unsynced tail, including records that were written in full. A zero `Options` value selects this mode. `Open` sets `FsyncOnWrite`.

```go
db, err := store.OpenOptions("/tmp/flint-db", store.Options{FsyncOnWrite: false})
```

A crash can also stop halfway through a record. The file then ends in a short tail. The next `Open` gets `record.ErrTornRecord` for that tail, truncates it, and replays every complete record in front of it. Those truncated bytes are dropped. A `Put` after recovery appends at the new end, and that write is still there after another close and open.

A full record with a bad checksum is a different failure. `Open` returns the checksum error and leaves the file as it is.

## Compaction

`Compact` copies the latest value of each live key into a new data file and leaves overwritten values and delete records behind. `Get`, `Put`, and `Delete` still work after it returns.

The new file is written under a temporary name, synced, and renamed to the next id (`000002.data` after `000001.data`). The directory is synced, and only then are the older data files removed. This happens even when `FsyncOnWrite` is off. A crash before the rename leaves the original log. `Open` ignores the temporary file. A crash after the rename leaves a complete data file. If an old file is still beside it, replaying both agrees: the old log still has the deletes, and the new file has the live values.

A hint file (`000002.hint`) is written next to the compacted log. It lists each live key with the offset and size of its record, and a CRC32 over those bytes. It does not store values. The next `Open` rebuilds the index from the hint and scans only records appended after compaction. A missing, short, or checksum-failed hint is ignored and the data file is scanned instead.

| offset | bytes | field |
| --- | --- | --- |
| 0 | 4 | magic `FHNT` |
| 4 | 4 | version (1) |
| 8 | 8 | data-file bytes this hint covers |
| 16 | 4 | entry count |
| 20 |  | entries (key length, offset, record size, key bytes) |
| end | 4 | crc32 of the preceding bytes |

Integers are big-endian. Calling `Compact` again writes the next data file and a matching hint.

```go
if err := db.Compact(); err != nil {
	log.Fatal(err)
}
```

## Usage

`Open` replays the log and rebuilds the index. `Get` returns `store.ErrNotFound` when the key is absent. An empty key is rejected.

```go
package main

import (
	"fmt"
	"log"

	"flint-kv/internal/store"
)

func main() {
	db, err := store.Open("/tmp/flint-db")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	if err := db.Put([]byte("name"), []byte("ada")); err != nil {
		log.Fatal(err)
	}
	val, err := db.Get([]byte("name"))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(string(val))

	if err := db.Delete([]byte("name")); err != nil {
		log.Fatal(err)
	}
}
```

## Build locally

Install Go 1.22 or newer. From the repo root:

```
go build -o flint ./cmd/flint
./flint --help
```

Other checks:

```
make test
make vet
make fmt
```

`make fmt` rewrites Go files in place. CI fails if `gofmt -l .` is not empty, and it also runs `go vet` and `go test ./...`.
