# Benchmarks

`make bench` wrote this file on 2026-12-18 (UTC). The numbers are one sample from the machine below. Run the target again to measure somewhere else.

- Go: go1.22.2
- OS / arch: linux/amd64
- CPU: Intel(R) Xeon(R) Processor, 4 threads, virtual machine
- Temp files: /tmp on ext4 (/dev/vdc, mounted at /)

Put and Get use 16-byte keys and 64-byte values. Each of those benchmarks ran for about one second (`-benchtime=1s`). The ops/sec column is `1e9 / ns/op` from `go test`. Get looks up 10,000 keys written earlier in the same process, in insertion order, so the data file is already in the page cache. `Close` is outside the timed section. With fsync off, a Put returns while the bytes may still be in the operating system cache; `Close` syncs them after the timer stops. With fsync on, every Put syncs the data file before it returns.

Compact and reopen are the mean of three runs (`-benchtime=3x`). Compact copies that many live keys into a new log and writes a hint file. The keys were inserted once: nothing was overwritten or deleted. Reopen is `Open` then `Close` on that compacted log. The hint row reads the hint file and does not decode record values. The full scan row removes the hint first, so open checks every record's checksum. Both include taking the directory lock.

Fsync time depends on the disk. These files were on the temp directory listed above. Another disk will not match the fsync row.

| measurement | result |
| --- | ---: |
| Put, fsync off | 501,505 ops/s |
| Put, fsync on | 11,783 ops/s |
| Get | 1,391,014 ops/s |
| Compact, 1,000 live keys | 4.01 ms |
| Compact, 10,000 live keys | 34.5 ms |
| Compact, 50,000 live keys | 181 ms |
| Reopen, 1,000 live keys, hint | 0.197 ms |
| Reopen, 1,000 live keys, full scan | 1.36 ms |
| Reopen, 10,000 live keys, hint | 1.53 ms |
| Reopen, 10,000 live keys, full scan | 12.8 ms |
| Reopen, 50,000 live keys, hint | 11.0 ms |
| Reopen, 50,000 live keys, full scan | 76.8 ms |

