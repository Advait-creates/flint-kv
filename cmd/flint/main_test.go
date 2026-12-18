package main

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flint-kv/internal/server"
	"flint-kv/internal/store"
)

func flint(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestCLIRoundTrip(t *testing.T) {
	dir := t.TempDir()

	code, stdout, stderr := flint(t, "put", "--dir", dir, "b", "2")
	if code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("put b: code %d stdout %q stderr %q", code, stdout, stderr)
	}
	code, stdout, stderr = flint(t, "put", "--dir", dir, "a", "hello world")
	if code != 0 || stderr != "" {
		t.Fatalf("put a: code %d stderr %q", code, stderr)
	}
	code, stdout, stderr = flint(t, "put", "--dir", dir, "empty", "")
	if code != 0 || stderr != "" {
		t.Fatalf("put empty: code %d stderr %q", code, stderr)
	}

	code, stdout, stderr = flint(t, "get", "--dir", dir, "a")
	if code != 0 || stdout != "hello world\n" || stderr != "" {
		t.Fatalf("get: code %d stdout %q stderr %q", code, stdout, stderr)
	}
	code, stdout, stderr = flint(t, "get", "--dir", dir, "empty")
	if code != 0 || stdout != "\n" {
		t.Fatalf("get empty: code %d stdout %q stderr %q", code, stdout, stderr)
	}

	code, stdout, stderr = flint(t, "list", "--dir", dir)
	if code != 0 || stdout != "a\nb\nempty\n" || stderr != "" {
		t.Fatalf("list: code %d stdout %q stderr %q", code, stdout, stderr)
	}

	code, stdout, stderr = flint(t, "del", "--dir", dir, "b")
	if code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("del: code %d stdout %q stderr %q", code, stdout, stderr)
	}
	code, _, stderr = flint(t, "del", "--dir", dir, "missing")
	if code != 0 || stderr != "" {
		t.Fatalf("del missing: code %d stderr %q", code, stderr)
	}

	code, stdout, stderr = flint(t, "get", "--dir", dir, "b")
	if code != 1 || stdout != "" || stderr != "flint: key not found\n" {
		t.Fatalf("missing: code %d stdout %q stderr %q", code, stdout, stderr)
	}
	code, stdout, stderr = flint(t, "list", "--dir", dir)
	if code != 0 || stdout != "a\nempty\n" {
		t.Fatalf("list after del: code %d stdout %q stderr %q", code, stdout, stderr)
	}

	before := hintFiles(t, dir)
	code, stdout, stderr = flint(t, "compact", "--dir", dir)
	if code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("compact: code %d stdout %q stderr %q", code, stdout, stderr)
	}
	if hintFiles(t, dir) <= before {
		t.Fatal("compact wrote no hint file")
	}
	code, stdout, stderr = flint(t, "get", "--dir", dir, "a")
	if code != 0 || stdout != "hello world\n" {
		t.Fatalf("get after compact: code %d stdout %q stderr %q", code, stdout, stderr)
	}
	code, _, stderr = flint(t, "get", "--dir", dir, "b")
	if code != 1 || stderr != "flint: key not found\n" {
		t.Fatalf("deleted after compact: code %d stderr %q", code, stderr)
	}
}

func TestCLIDashKey(t *testing.T) {
	dir := t.TempDir()
	code, _, stderr := flint(t, "put", "--dir", dir, "--", "-name", "ada")
	if code != 0 || stderr != "" {
		t.Fatalf("put: code %d stderr %q", code, stderr)
	}
	code, stdout, stderr := flint(t, "get", "--dir", dir, "--", "-name")
	if code != 0 || stdout != "ada\n" || stderr != "" {
		t.Fatalf("get: code %d stdout %q stderr %q", code, stdout, stderr)
	}
}

func TestCLIUsage(t *testing.T) {
	dir := t.TempDir()

	code, stdout, stderr := flint(t)
	if code != 2 || stdout != "" || !strings.Contains(stderr, "Usage:") {
		t.Fatalf("no args: code %d stdout %q stderr %q", code, stdout, stderr)
	}
	code, stdout, stderr = flint(t, "help")
	if code != 0 || stderr != "" || !strings.Contains(stdout, "not internet-facing") {
		t.Fatalf("help: code %d stdout %q stderr %q", code, stdout, stderr)
	}
	code, stdout, stderr = flint(t, "--help")
	if code != 0 || !strings.Contains(stdout, "flint put") {
		t.Fatalf("--help: code %d stdout %q", code, stdout)
	}
	code, _, stderr = flint(t, "put", "--help")
	if code != 0 || !strings.Contains(stderr, "not internet-facing") {
		t.Fatalf("put --help: code %d stderr %q", code, stderr)
	}

	code, _, stderr = flint(t, "nope")
	if code != 2 || !strings.Contains(stderr, `unknown command "nope"`) {
		t.Fatalf("unknown: code %d stderr %q", code, stderr)
	}
	code, _, stderr = flint(t, "put", "k", "v")
	if code != 2 || !strings.Contains(stderr, "--dir is required") {
		t.Fatalf("no dir: code %d stderr %q", code, stderr)
	}
	code, _, stderr = flint(t, "get", "--dir", dir)
	if code != 2 || !strings.Contains(stderr, "usage: flint get") {
		t.Fatalf("get arity: code %d stderr %q", code, stderr)
	}
	code, _, stderr = flint(t, "put", "--dir", dir, "only-key")
	if code != 2 || !strings.Contains(stderr, "usage: flint put") {
		t.Fatalf("put arity: code %d stderr %q", code, stderr)
	}
	code, _, stderr = flint(t, "list", "--dir", dir, "extra")
	if code != 2 || !strings.Contains(stderr, "usage: flint list") {
		t.Fatalf("list arity: code %d stderr %q", code, stderr)
	}
	code, stdout, stderr = flint(t, "list", "--dir", dir)
	if code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("empty list: code %d stdout %q stderr %q", code, stdout, stderr)
	}
}

func TestServeRejectsPublicAddr(t *testing.T) {
	dir := t.TempDir()
	code, _, stderr := flint(t, "serve", "--dir", dir, "--addr", "0.0.0.0:7379")
	if code != 1 || !strings.Contains(stderr, "loopback") {
		t.Fatalf("code %d stderr %q", code, stderr)
	}
	code, _, stderr = flint(t, "serve", "--dir", dir, "extra")
	if code != 2 || !strings.Contains(stderr, "usage: flint serve") {
		t.Fatalf("arity: code %d stderr %q", code, stderr)
	}
}

func TestServeStopsOnInterrupt(t *testing.T) {
	dir := t.TempDir()
	pr, pw := io.Pipe()
	defer pr.Close()
	code := make(chan int, 1)
	go func() {
		code <- run([]string{"serve", "--dir", dir, "--addr", "127.0.0.1:0"}, io.Discard, pw)
		pw.Close()
	}()

	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(line, "listening on") {
		t.Fatalf("stderr: %q", line)
	}

	proc, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}

	select {
	case c := <-code:
		if c != 0 {
			t.Fatalf("exit %d", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop")
	}
}

func TestServerReadsCLIData(t *testing.T) {
	dir := t.TempDir()
	code, _, stderr := flint(t, "put", "--dir", dir, "name", "ada")
	if code != 0 {
		t.Fatalf("put: %d %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "000001.data")); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := server.Listen(db, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- s.Serve() }()

	conn, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("GET name\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if line != "VALUE ada\n" {
		t.Fatalf("got %q", line)
	}
	conn.Close()
	s.Close()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func hintFiles(t *testing.T, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".hint") {
			n++
		}
	}
	return n
}
