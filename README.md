# flint-kv

A small crash-safe key-value store in Go. The design follows Bitcask: an append-only log on disk, an in-memory hash index, and compaction when the log gets stale.

The store itself is not written yet. This milestone only builds a `flint` command that prints help.

## Bitcask

A write never edits an old record in place. `Put` appends one record to the end of a data file and updates a hash map in memory. The map stores the key and the file offset of the latest record for that key. `Get` looks up the offset and reads that one record. Old copies of a key stay in the file until compaction.

A delete is also an append: a tombstone record. The index drops the key, and later reads miss.

Each record starts with a checksum over the rest of the bytes. If the process dies mid-write, the torn tail fails the checksum and is ignored on the next open. Earlier records are still intact because nothing rewrote them.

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

A record on disk is a checksum, the key and value lengths, then the key and value bytes. A tombstone is a record that marks the key deleted.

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
