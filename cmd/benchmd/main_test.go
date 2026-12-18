package main

import (
	"strings"
	"testing"
)

func TestParseAndRender(t *testing.T) {
	rep, err := parse(strings.NewReader(sampleBench))
	if err != nil {
		t.Fatal(err)
	}
	if rep.goos != "linux" || rep.goarch != "amd64" {
		t.Fatalf("header: %s/%s", rep.goos, rep.goarch)
	}
	if rep.cpu != "Test CPU" {
		t.Fatalf("cpu %q", rep.cpu)
	}
	if rep.work.key != 16 || rep.work.val != 64 || rep.work.getN != 10000 {
		t.Fatalf("workload %+v", rep.work)
	}
	// Two Get lines average to 3000 ns/op, which is 333,333 ops/s.
	get, err := rep.one("BenchmarkGet")
	if err != nil {
		t.Fatal(err)
	}
	if get.nsPerOp != 3000 {
		t.Fatalf("get ns/op %v", get.nsPerOp)
	}

	md, err := render(rep, machine{
		when:      "2026-12-18",
		goVersion: "go1.22.2",
		cpu:       "Test CPU",
		threads:   4,
		virtual:   true,
		tempDir:   "/tmp",
		fstype:    "ext4",
		device:    "/dev/vdc",
		mount:     "/",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []string{
		"| Put, fsync off | 200,000 ops/s |",
		"| Put, fsync on | 1,000 ops/s |",
		"| Get | 333,333 ops/s |",
		"| Compact, 1,000 live keys | 8.20 ms |",
		"| Compact, 10,000 live keys | 72.0 ms |",
		"| Compact, 50,000 live keys | 410 ms |",
		"| Reopen, 1,000 live keys, hint | 0.350 ms |",
		"| Reopen, 1,000 live keys, full scan | 1.20 ms |",
		"| Reopen, 10,000 live keys, hint | 2.50 ms |",
		"| Reopen, 10,000 live keys, full scan | 9.00 ms |",
		"| Reopen, 50,000 live keys, hint | 12.0 ms |",
		"| Reopen, 50,000 live keys, full scan | 48.0 ms |",
	} {
		if !strings.Contains(md, row) {
			t.Errorf("missing row %s\n%s", row, md)
		}
	}
	if !strings.Contains(md, "16-byte keys and 64-byte values") {
		t.Errorf("workload prose missing:\n%s", md)
	}
	if !strings.Contains(md, "10,000 keys") {
		t.Errorf("get count missing:\n%s", md)
	}
	if !strings.Contains(md, "virtual machine") {
		t.Errorf("cpu line missing:\n%s", md)
	}
	if !strings.HasSuffix(md, "\n") {
		t.Error("missing trailing newline")
	}
}

func TestParseRejectsFailure(t *testing.T) {
	text := sampleBench + "\n--- FAIL: BenchmarkPut/fsync-on\nFAIL\n"
	if _, err := parse(strings.NewReader(text)); err == nil {
		t.Fatal("expected an error")
	}
}

func TestRenderRequiresReopen(t *testing.T) {
	// Drop the 50,000-key scan so render has to report the hole.
	text := strings.ReplaceAll(sampleBench, "BenchmarkReopen/scan/50000-", "BenchmarkIgnored/scan/50000-")
	rep, err := parse(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := render(rep, machine{when: "2026-12-18", goVersion: "go1.22.2", threads: 4}); err == nil {
		t.Fatal("expected a missing scan error")
	}
}

func TestLookupMount(t *testing.T) {
	text := "" +
		"/dev/sda1 / ext4 rw 0 0\n" +
		"/dev/sdb1 /tmp ext4 rw 0 0\n" +
		"/dev/sdc1 /mnt/my\\040disk ext4 rw 0 0\n"
	dev, fs, mp := lookupMount(text, "/tmp/foo")
	if dev != "/dev/sdb1" || fs != "ext4" || mp != "/tmp" {
		t.Fatalf("tmp: %s %s %s", dev, fs, mp)
	}
	dev, fs, mp = lookupMount(text, "/var/log")
	if dev != "/dev/sda1" || mp != "/" {
		t.Fatalf("root: %s %s %s", dev, fs, mp)
	}
	dev, fs, mp = lookupMount(text, "/mnt/my disk/x")
	if dev != "/dev/sdc1" || mp != "/mnt/my disk" {
		t.Fatalf("space: %s %s %s", dev, fs, mp)
	}
}

func TestCPUInfo(t *testing.T) {
	text := "processor\t: 0\nmodel name\t: Test CPU\nflags\t\t: fpu hypervisor\n"
	if cpuModel(text) != "Test CPU" {
		t.Fatalf("model %q", cpuModel(text))
	}
	if !cpuVirtual(text) {
		t.Fatal("expected hypervisor")
	}
	if cpuVirtual("flags\t\t: fpu sse\n") {
		t.Fatal("did not expect hypervisor")
	}
}

const sampleBench = `
goos: linux
goarch: amd64
pkg: flint-kv/internal/store
cpu: Test CPU
flint-workload: key=16 value=64 get=10000
BenchmarkPut/fsync-off-4         200000        5000 ns/op      200 B/op      4 allocs/op
BenchmarkPut/fsync-on-4            1000     1000000 ns/op      200 B/op      4 allocs/op
BenchmarkGet-4                    400000        2000 ns/op       80 B/op      2 allocs/op
BenchmarkGet-4                    400000        4000 ns/op       80 B/op      2 allocs/op
BenchmarkCompact/1000-4               3     8200000 ns/op
BenchmarkCompact/10000-4              3    72000000 ns/op
BenchmarkCompact/50000-4              3   410000000 ns/op
BenchmarkReopen/hint/1000-4           3      350000 ns/op
BenchmarkReopen/scan/1000-4           3     1200000 ns/op
BenchmarkReopen/hint/10000-4          3     2500000 ns/op
BenchmarkReopen/scan/10000-4          3     9000000 ns/op
BenchmarkReopen/hint/50000-4          3    12000000 ns/op
BenchmarkReopen/scan/50000-4          3    48000000 ns/op
PASS
ok  	flint-kv/internal/store	4.000s
`
