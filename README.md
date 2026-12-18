# flint-kv

A small crash-safe key-value store in Go. The design follows Bitcask: an append-only log on disk, an in-memory hash index, and compaction when the log gets stale.

`flint` reads and writes a database directory. `flint serve` speaks a small line protocol on localhost. The record format lives in `internal/record`. The store API lives in `internal/store`.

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
for each key, writes a hint file, and rebuilds the index.
The next open reads the hint. If the hint is missing or bad,
open scans the log instead.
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

`Open` replays the log and rebuilds the index. `Get` returns `store.ErrNotFound` when the key is absent. An empty key is rejected. `Keys` returns the live keys in sorted order.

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

## Command line

`flint` opens a database directory, runs one command, and closes it. The directory is created if it is missing. `--dir` is required. A second process cannot open the same directory until the first one exits.

```
$ flint put --dir ./data name ada
$ flint put --dir ./data city london
$ flint get --dir ./data name
ada
$ flint list --dir ./data
city
name
$ flint del --dir ./data city
$ flint get --dir ./data city
flint: key not found
$ flint compact --dir ./data
```

`put` stores the value. `get` prints the value and a newline. `list` prints live keys, one per line, in sorted order. `del` removes a key. Deleting a key that is already absent is not an error. `compact` rewrites the log the same way `DB.Compact` does.

A missing key makes `get` print `flint: key not found` and exit 1. A bad invocation, such as an unknown command or a missing `--dir`, exits 2. Other failures exit 1.

A key that starts with a dash needs `--` before it (`flint get --dir ./data -- -name`), so the flag parser leaves it alone.

[docs/cli-demo.txt](docs/cli-demo.txt) is a transcript of a short session. A screenshot or GIF is not in the repo.

## Local server

`flint serve` keeps the directory open and answers a line protocol on TCP. The server is a local dev server, not internet-facing. It has no auth and no TLS. It binds to `127.0.0.1:7379` unless `--addr` is set, and it refuses a listen address that is not a loopback host.

```
$ flint serve --dir ./data --addr 127.0.0.1:7379
flint: listening on 127.0.0.1:7379
```

Each command is one line. Each response is one line. The key is a single word. A value is the rest of the `SET` line and may contain spaces. Blank lines are ignored. Command names are not case-sensitive. A command line longer than 1 MiB is rejected.

| command | response |
| --- | --- |
| `SET key value` | `OK` |
| `GET key` | `VALUE value`, or `NOT_FOUND` |
| `DEL key` | `OK` |
| `LIST` | `KEYS key1 key2` in sorted order, or `KEYS` when empty |
| `COMPACT` | `OK` |
| `PING` | `PONG` |

A bad command returns `ERR` and a short reason. An empty value comes back as `VALUE` followed by a space. A value that contains a newline cannot fit on one response line, so `GET` returns `ERR` for that key. `DEL` of a missing key is `OK`.

Several clients can be connected at once. The store serializes their commands, so two writes cannot tear a record.

```
$ nc 127.0.0.1 7379
SET name ada
OK
GET name
VALUE ada
GET missing
NOT_FOUND
LIST
KEYS name
PING
PONG
DEL name
OK
COMPACT
OK
```

## Non-goals

flint-kv is one process and one directory. It does not do replication, Raft, or SQL. It does not encrypt data at rest. `flint serve` is a local development server: it has no authentication and no TLS, and it refuses any listen address that is not loopback.

## Benchmarks

`make bench` measures Put with fsync off and with fsync on, Get, Compact, and the time to open a compacted log again. Open is timed with the hint file and with a full scan, at a few log sizes. The command rewrites [docs/bench.md](docs/bench.md). The copy in the repo is one run on one machine. Run the target again for numbers from the machine you have. The benchmark code is `internal/store/bench_test.go`.

## Build locally

Install Go 1.22 or newer. From the repo root:

```
go build -o flint ./cmd/flint
./flint --help
```

Checks:

```
make test
make vet
make fmt
make bench
```

`make test` runs `go test ./...`. `make fmt` rewrites Go files in place. `make bench` runs the store benchmarks and rewrites [docs/bench.md](docs/bench.md).

The module has no dependencies outside the standard library. Tests and benchmarks do not open network connections. To keep the toolchain from dialing out:

```
GOPROXY=off make test
GOPROXY=off make bench
```

CI runs `gofmt -l`, `go vet`, `go test ./...`, and `go test -race ./...` on Ubuntu with Go 1.22. It does not run the benchmarks. Those checks do not download modules.
