# flint-kv

A small crash-safe key-value store in Go. The design follows Bitcask: an append-only log on disk, an in-memory hash index, and compaction when the log gets stale.

The `flint` command still only prints help. The on-disk record format lives in `internal/record`.

## Bitcask

A write never edits an old record in place. `Put` appends one record to the end of a data file and updates a hash map in memory. The map stores the key and the file offset of the latest record for that key. `Get` looks up the offset and reads that one record. Old copies of a key stay in the file until compaction.

A delete is also an append: a tombstone record. The index drops the key, and later reads miss.

Each record starts with a CRC32 over the rest of the bytes. If the process dies mid-write, the tail is short of a full record and is rejected; that is not a clean end of file. A bit flip in a finished record fails the checksum. Earlier records are still intact because nothing rewrote them.

Compaction copies the newest live value of each key into a new data file, skips tombstones and overwritten values, then swaps the new file in and rebuilds the index. That keeps the log from growing forever.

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
