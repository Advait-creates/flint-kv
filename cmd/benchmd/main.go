// Command benchmd reads `go test -bench` output and writes a short
// markdown table. make bench runs the store benchmarks, then this.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

func main() {
	inPath := flag.String("in", "", "go test -bench output (stdin if empty)")
	outPath := flag.String("out", "", "markdown file to write (stdout if empty)")
	flag.Parse()

	var in io.Reader = os.Stdin
	if *inPath != "" {
		f, err := os.Open(*inPath)
		if err != nil {
			die(err)
		}
		defer f.Close()
		in = f
	}

	rep, err := parse(in)
	if err != nil {
		die(err)
	}
	md, err := render(rep, localMachine(rep))
	if err != nil {
		die(err)
	}
	if *outPath == "" {
		fmt.Print(md)
		return
	}
	if err := writeFile(*outPath, md); err != nil {
		die(err)
	}
	fmt.Fprintf(os.Stderr, "wrote %s\n", *outPath)
}

func die(err error) {
	fmt.Fprintf(os.Stderr, "benchmd: %v\n", err)
	os.Exit(1)
}

type sample struct {
	nsPerOp float64
}

type workload struct {
	key  int
	val  int
	getN int
}

// report is the part of a go test -bench run this program understands.
type report struct {
	goos   string
	goarch string
	cpu    string
	work   workload
	// samples are keyed by benchmark name with the GOMAXPROCS suffix removed.
	samples map[string][]sample
}

type machine struct {
	when      string
	goVersion string
	cpu       string
	threads   int
	virtual   bool
	tempDir   string
	fstype    string
	device    string
	mount     string
}

func parse(r io.Reader) (*report, error) {
	rep := &report{samples: make(map[string][]sample)}
	sc := bufio.NewScanner(r)
	// A benchmark line is short. The default token limit is enough.
	var sawWork bool
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if line == "FAIL" || strings.HasPrefix(line, "--- FAIL") {
			return nil, errors.New("benchmark output reports a failure")
		}
		if w, ok := parseWorkload(line); ok {
			if sawWork && w != rep.work {
				return nil, fmt.Errorf("workload line changed from key=%d value=%d get=%d to key=%d value=%d get=%d",
					rep.work.key, rep.work.val, rep.work.getN, w.key, w.val, w.getN)
			}
			rep.work = w
			sawWork = true
			continue
		}
		if key, val, ok := parseHeader(line); ok {
			switch key {
			case "goos":
				if rep.goos == "" {
					rep.goos = val
				}
			case "goarch":
				if rep.goarch == "" {
					rep.goarch = val
				}
			case "cpu":
				if rep.cpu == "" {
					rep.cpu = val
				}
			}
			continue
		}
		name, s, ok := parseBenchLine(line)
		if !ok {
			continue
		}
		rep.samples[name] = append(rep.samples[name], s)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if !sawWork {
		return nil, errors.New("missing flint-workload line")
	}
	if len(rep.samples) == 0 {
		return nil, errors.New("no benchmark results")
	}
	return rep, nil
}

func parseWorkload(line string) (workload, bool) {
	fields := strings.Fields(line)
	if len(fields) != 4 || fields[0] != "flint-workload:" {
		return workload{}, false
	}
	var w workload
	for _, f := range fields[1:] {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			return workload{}, false
		}
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return workload{}, false
		}
		switch k {
		case "key":
			w.key = n
		case "value":
			w.val = n
		case "get":
			w.getN = n
		default:
			return workload{}, false
		}
	}
	if w.key == 0 || w.val == 0 || w.getN == 0 {
		return workload{}, false
	}
	return w, true
}

func parseHeader(line string) (string, string, bool) {
	key, val, ok := strings.Cut(line, ":")
	if !ok {
		return "", "", false
	}
	key = strings.TrimSpace(key)
	val = strings.TrimSpace(val)
	switch key {
	case "goos", "goarch", "pkg", "cpu":
		return key, val, true
	default:
		return "", "", false
	}
}

// parseBenchLine reads one result from go test -bench.
// "BenchmarkGet-4  500  2000 ns/op" and the -benchmem columns are both fine.
// The trailing -N is GOMAXPROCS, not part of the name.
func parseBenchLine(line string) (string, sample, bool) {
	fields := strings.Fields(line)
	if len(fields) < 4 || !strings.HasPrefix(fields[0], "Benchmark") {
		return "", sample{}, false
	}
	iters, err := strconv.Atoi(fields[1])
	if err != nil || iters <= 0 {
		return "", sample{}, false
	}
	if fields[3] != "ns/op" {
		return "", sample{}, false
	}
	ns, err := strconv.ParseFloat(fields[2], 64)
	if err != nil || ns <= 0 || math.IsNaN(ns) || math.IsInf(ns, 0) {
		return "", sample{}, false
	}
	return stripProcs(fields[0]), sample{nsPerOp: ns}, true
}

func stripProcs(name string) string {
	i := strings.LastIndex(name, "-")
	if i <= 0 || i == len(name)-1 {
		return name
	}
	for _, c := range name[i+1:] {
		if c < '0' || c > '9' {
			return name
		}
	}
	return name[:i]
}

func average(ss []sample) sample {
	var sum float64
	for _, s := range ss {
		sum += s.nsPerOp
	}
	return sample{nsPerOp: sum / float64(len(ss))}
}

func (rep *report) one(name string) (sample, error) {
	ss := rep.samples[name]
	if len(ss) == 0 {
		return sample{}, fmt.Errorf("missing %s", name)
	}
	return average(ss), nil
}

func (rep *report) sizes() ([]int, error) {
	compact := map[int]struct{}{}
	hint := map[int]struct{}{}
	scan := map[int]struct{}{}
	for name := range rep.samples {
		switch {
		case strings.HasPrefix(name, "BenchmarkCompact/"):
			n, err := strconv.Atoi(strings.TrimPrefix(name, "BenchmarkCompact/"))
			if err != nil {
				return nil, fmt.Errorf("bad benchmark name %s", name)
			}
			compact[n] = struct{}{}
		case strings.HasPrefix(name, "BenchmarkReopen/hint/"):
			n, err := strconv.Atoi(strings.TrimPrefix(name, "BenchmarkReopen/hint/"))
			if err != nil {
				return nil, fmt.Errorf("bad benchmark name %s", name)
			}
			hint[n] = struct{}{}
		case strings.HasPrefix(name, "BenchmarkReopen/scan/"):
			n, err := strconv.Atoi(strings.TrimPrefix(name, "BenchmarkReopen/scan/"))
			if err != nil {
				return nil, fmt.Errorf("bad benchmark name %s", name)
			}
			scan[n] = struct{}{}
		}
	}
	if len(compact) == 0 {
		return nil, errors.New("no compact benchmarks")
	}
	sizes := make([]int, 0, len(compact))
	for n := range compact {
		sizes = append(sizes, n)
	}
	sort.Ints(sizes)
	for _, n := range sizes {
		if _, ok := hint[n]; !ok {
			return nil, fmt.Errorf("missing hint reopen for %d keys", n)
		}
		if _, ok := scan[n]; !ok {
			return nil, fmt.Errorf("missing full-scan reopen for %d keys", n)
		}
	}
	for n := range hint {
		if _, ok := compact[n]; !ok {
			return nil, fmt.Errorf("hint reopen has %d keys but compact does not", n)
		}
	}
	for n := range scan {
		if _, ok := compact[n]; !ok {
			return nil, fmt.Errorf("full-scan reopen has %d keys but compact does not", n)
		}
	}
	return sizes, nil
}

func render(rep *report, m machine) (string, error) {
	if rep.goos == "" || rep.goarch == "" {
		return "", errors.New("missing goos or goarch line")
	}
	putOff, err := rep.one("BenchmarkPut/fsync-off")
	if err != nil {
		return "", err
	}
	putOn, err := rep.one("BenchmarkPut/fsync-on")
	if err != nil {
		return "", err
	}
	get, err := rep.one("BenchmarkGet")
	if err != nil {
		return "", err
	}
	sizes, err := rep.sizes()
	if err != nil {
		return "", err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Benchmarks\n\n")
	fmt.Fprintf(&b, "`make bench` wrote this file on %s (UTC). The numbers are one sample from the machine below. Run the target again to measure somewhere else.\n\n", m.when)
	fmt.Fprintf(&b, "- Go: %s\n", m.goVersion)
	fmt.Fprintf(&b, "- OS / arch: %s/%s\n", rep.goos, rep.goarch)
	fmt.Fprintf(&b, "- CPU: %s\n", m.cpuLine())
	fmt.Fprintf(&b, "- Temp files: %s\n\n", m.tempLine())

	fmt.Fprintf(&b, "Put and Get use %d-byte keys and %d-byte values. Each of those benchmarks ran for about one second (`-benchtime=1s`). The ops/sec column is `1e9 / ns/op` from `go test`. Get looks up %s keys written earlier in the same process, in insertion order, so the data file is already in the page cache. `Close` is outside the timed section. With fsync off, a Put returns while the bytes may still be in the operating system cache; `Close` syncs them after the timer stops. With fsync on, every Put syncs the data file before it returns.\n\n",
		rep.work.key, rep.work.val, formatInt(int64(rep.work.getN)))

	b.WriteString("Compact and reopen are the mean of three runs (`-benchtime=3x`). Compact copies that many live keys into a new log and writes a hint file. The keys were inserted once: nothing was overwritten or deleted. Reopen is `Open` then `Close` on that compacted log. The hint row reads the hint file and does not decode record values. The full scan row removes the hint first, so open checks every record's checksum. Both include taking the directory lock.\n\n")
	b.WriteString("Fsync time depends on the disk. These files were on the temp directory listed above. Another disk will not match the fsync row.\n\n")

	b.WriteString("| measurement | result |\n")
	b.WriteString("| --- | ---: |\n")
	fmt.Fprintf(&b, "| Put, fsync off | %s |\n", formatOps(putOff.nsPerOp))
	fmt.Fprintf(&b, "| Put, fsync on | %s |\n", formatOps(putOn.nsPerOp))
	fmt.Fprintf(&b, "| Get | %s |\n", formatOps(get.nsPerOp))
	for _, n := range sizes {
		s, err := rep.one(fmt.Sprintf("BenchmarkCompact/%d", n))
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "| Compact, %s live keys | %s |\n", formatInt(int64(n)), formatMS(s.nsPerOp))
	}
	for _, n := range sizes {
		hint, err := rep.one(fmt.Sprintf("BenchmarkReopen/hint/%d", n))
		if err != nil {
			return "", err
		}
		scan, err := rep.one(fmt.Sprintf("BenchmarkReopen/scan/%d", n))
		if err != nil {
			return "", err
		}
		label := formatInt(int64(n))
		fmt.Fprintf(&b, "| Reopen, %s live keys, hint | %s |\n", label, formatMS(hint.nsPerOp))
		fmt.Fprintf(&b, "| Reopen, %s live keys, full scan | %s |\n", label, formatMS(scan.nsPerOp))
	}
	b.WriteString("\n")
	return b.String(), nil
}

func (m machine) cpuLine() string {
	cpu := m.cpu
	if cpu == "" {
		cpu = "not recorded"
	}
	line := fmt.Sprintf("%s, %d threads", cpu, m.threads)
	if m.virtual {
		line += ", virtual machine"
	}
	return line
}

func (m machine) tempLine() string {
	dir := m.tempDir
	if dir == "" {
		dir = "default temp directory"
	}
	switch {
	case m.fstype != "" && m.device != "" && m.mount != "":
		return fmt.Sprintf("%s on %s (%s, mounted at %s)", dir, m.fstype, m.device, m.mount)
	case m.fstype != "" && m.device != "":
		return fmt.Sprintf("%s on %s (%s)", dir, m.fstype, m.device)
	case m.fstype != "":
		return fmt.Sprintf("%s on %s", dir, m.fstype)
	default:
		return dir
	}
}

func formatOps(nsPerOp float64) string {
	ops := 1e9 / nsPerOp
	if ops < 10 {
		return fmt.Sprintf("%.2f ops/s", ops)
	}
	if ops < 100 {
		return fmt.Sprintf("%.1f ops/s", ops)
	}
	return formatInt(int64(math.Round(ops))) + " ops/s"
}

func formatMS(ns float64) string {
	ms := ns / 1e6
	switch {
	case ms >= 100:
		return fmt.Sprintf("%.0f ms", ms)
	case ms >= 10:
		return fmt.Sprintf("%.1f ms", ms)
	case ms >= 1:
		return fmt.Sprintf("%.2f ms", ms)
	default:
		return fmt.Sprintf("%.3f ms", ms)
	}
}

func formatInt(n int64) string {
	sign := ""
	if n < 0 {
		sign = "-"
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	lead := len(s) % 3
	if lead == 0 {
		lead = 3
	}
	var b strings.Builder
	b.WriteString(sign)
	b.WriteString(s[:lead])
	for i := lead; i < len(s); i += 3 {
		b.WriteByte(',')
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func localMachine(rep *report) machine {
	m := machine{
		when:      time.Now().UTC().Format("2006-01-02"),
		goVersion: runtime.Version(),
		cpu:       rep.cpu,
		threads:   runtime.NumCPU(),
		tempDir:   os.TempDir(),
	}
	if m.cpu == "" {
		m.cpu = cpuModel(readText("/proc/cpuinfo"))
	}
	m.virtual = cpuVirtual(readText("/proc/cpuinfo"))
	dev, fs, mount := lookupMount(readText("/proc/mounts"), m.tempDir)
	m.device = dev
	m.fstype = fs
	m.mount = mount
	return m
}

func readText(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func cpuModel(cpuinfo string) string {
	for _, line := range strings.Split(cpuinfo, "\n") {
		if !strings.HasPrefix(line, "model name") {
			continue
		}
		_, val, ok := strings.Cut(line, ":")
		if !ok {
			return ""
		}
		return strings.TrimSpace(val)
	}
	return ""
}

func cpuVirtual(cpuinfo string) bool {
	for _, line := range strings.Split(cpuinfo, "\n") {
		if !strings.HasPrefix(line, "flags") && !strings.HasPrefix(line, "Features") {
			continue
		}
		return strings.Contains(line, "hypervisor")
	}
	return false
}

func lookupMount(mounts, path string) (device, fstype, mountpoint string) {
	path = strings.TrimRight(path, "/")
	if path == "" {
		path = "/"
	}
	best := -1
	for _, line := range strings.Split(mounts, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		dev := unescapeMount(fields[0])
		mp := unescapeMount(fields[1])
		if mp != "/" {
			mp = strings.TrimRight(mp, "/")
		}
		fs := fields[2]
		if mp != path && mp != "/" && !strings.HasPrefix(path, mp+"/") {
			continue
		}
		if len(mp) > best {
			best = len(mp)
			device = dev
			fstype = fs
			mountpoint = mp
		}
	}
	return device, fstype, mountpoint
}

func unescapeMount(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			n, err := strconv.ParseInt(s[i+1:i+4], 8, 8)
			if err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func writeFile(path, content string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".benchmd-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := io.WriteString(tmp, content); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}
