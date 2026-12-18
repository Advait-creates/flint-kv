package server

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"flint-kv/internal/store"
)

func openDB(t *testing.T) (*store.DB, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, dir
}

func start(t *testing.T, db *store.DB) *Server {
	t.Helper()
	s, err := Listen(db, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() {
		errc <- s.Serve()
	}()
	t.Cleanup(func() {
		s.Close()
		select {
		case err := <-errc:
			if err != nil {
				t.Errorf("serve: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("serve did not stop")
		}
	})
	return s
}

func exchange(t *testing.T, addr string, cmds []string) []string {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	for _, cmd := range cmds {
		if _, err := fmt.Fprintf(conn, "%s\n", cmd); err != nil {
			t.Fatal(err)
		}
	}
	rd := bufio.NewReader(conn)
	var got []string
	for range cmds {
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, strings.TrimRight(line, "\r\n"))
	}
	return got
}

func TestSession(t *testing.T) {
	db, _ := openDB(t)
	s := start(t, db)
	cmds := []string{
		"PING",
		"ping",
		"SET b 2",
		"SET a hello world",
		"GET a",
		"GET missing",
		"LIST",
		"DEL b",
		"DEL missing",
		"LIST",
		"COMPACT",
		"GET a",
		"SET empty",
		"GET empty",
		"NOPE",
		"GET",
		"GET a extra",
		"LIST now",
	}
	got := exchange(t, s.Addr(), cmds)
	want := []string{
		"PONG",
		"PONG",
		"OK",
		"OK",
		"VALUE hello world",
		"NOT_FOUND",
		"KEYS a b",
		"OK",
		"OK",
		"KEYS a",
		"OK",
		"VALUE hello world",
		"OK",
		"VALUE ",
		"ERR unknown command",
		"ERR usage: GET key",
		"ERR usage: GET key",
		"ERR usage: LIST",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d lines, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("cmd %q: got %q, want %q", cmds[i], got[i], want[i])
		}
	}
}

func TestBlankLineIsIgnored(t *testing.T) {
	db, _ := openDB(t)
	s := start(t, db)
	conn, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(conn, "\nPING\n"); err != nil {
		t.Fatal(err)
	}
	rd := bufio.NewReader(conn)
	line, err := rd.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimRight(line, "\r\n") != "PONG" {
		t.Fatalf("got %q", line)
	}
}

func TestPipeline(t *testing.T) {
	db, _ := openDB(t)
	s := start(t, db)
	got := exchange(t, s.Addr(), []string{"PING", "SET p v", "GET p"})
	want := []string{"PONG", "OK", "VALUE v"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestTwoClients(t *testing.T) {
	db, _ := openDB(t)
	s := start(t, db)
	const n = 10
	var wg sync.WaitGroup
	errc := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			conn, err := net.Dial("tcp", s.Addr())
			if err != nil {
				errc <- err
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := fmt.Fprintf(conn, "SET k%d v%d\n", i, i); err != nil {
				errc <- err
				return
			}
			rd := bufio.NewReader(conn)
			line, err := rd.ReadString('\n')
			if err != nil {
				errc <- err
				return
			}
			if strings.TrimRight(line, "\r\n") != "OK" {
				errc <- fmt.Errorf("client %d: %q", i, line)
			}
		}(i)
	}
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Error(err)
	}

	got := exchange(t, s.Addr(), []string{"LIST"})
	fields := strings.Fields(got[0])
	if len(fields) != n+1 || fields[0] != "KEYS" {
		t.Fatalf("list: %q", got[0])
	}
	seen := map[string]bool{}
	for _, f := range fields[1:] {
		seen[f] = true
	}
	for i := 0; i < n; i++ {
		if !seen[fmt.Sprintf("k%d", i)] {
			t.Errorf("missing k%d in %q", i, got[0])
		}
	}
}

func TestNewlineValue(t *testing.T) {
	db, _ := openDB(t)
	if err := db.Put([]byte("k"), []byte("a\nb")); err != nil {
		t.Fatal(err)
	}
	s := start(t, db)
	got := exchange(t, s.Addr(), []string{"GET k"})
	if got[0] != "ERR value contains a newline" {
		t.Fatalf("got %q", got[0])
	}
}

func TestWhitespaceKey(t *testing.T) {
	db, _ := openDB(t)
	if err := db.Put([]byte("a b"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	s := start(t, db)
	got := exchange(t, s.Addr(), []string{"LIST"})
	if got[0] != "ERR key contains whitespace" {
		t.Fatalf("got %q", got[0])
	}
}

func TestLineTooLong(t *testing.T) {
	db, _ := openDB(t)
	s := start(t, db)
	conn, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	errc := make(chan error, 1)
	go func() {
		payload := "SET k " + strings.Repeat("a", maxLine) + "\n"
		_, werr := conn.Write([]byte(payload))
		errc <- werr
	}()

	rd := bufio.NewReader(conn)
	line, rerr := rd.ReadString('\n')
	if rerr != nil {
		t.Fatal(rerr)
	}
	if strings.TrimRight(line, "\r\n") != "ERR line too long" {
		t.Fatalf("got %q", line)
	}
	<-errc
}

func TestLoopbackOnly(t *testing.T) {
	db, _ := openDB(t)
	for _, addr := range []string{"127.0.0.1:0", "localhost:0", "[::1]:0"} {
		s, err := Listen(db, addr)
		if err != nil {
			t.Fatalf("listen %s: %v", addr, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Listen(db, "0.0.0.0:0"); err == nil {
		t.Fatal("accepted a non-loopback address")
	}
	if _, err := Listen(db, "127.0.0.1"); err == nil {
		t.Fatal("accepted an address with no port")
	}
	if _, err := Listen(nil, "127.0.0.1:0"); err == nil {
		t.Fatal("accepted a nil database")
	}
}

func TestPersists(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := Listen(db, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	go func() { errc <- s.Serve() }()

	got := exchange(t, s.Addr(), []string{"SET name ada", "COMPACT", "GET name"})
	if got[0] != "OK" || got[1] != "OK" || got[2] != "VALUE ada" {
		t.Fatalf("session: %q", got)
	}
	s.Close()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	val, err := db.Get([]byte("name"))
	if err != nil {
		t.Fatal(err)
	}
	if string(val) != "ada" {
		t.Fatalf("reopen: %q", val)
	}
}
