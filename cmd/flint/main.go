// Command flint reads and writes a flint-kv database from the command line.
// flint serve answers a small line protocol on a loopback address.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"flint-kv/internal/server"
	"flint-kv/internal/store"
)

const usage = `flint is a small crash-safe key-value store.

Usage:
  flint put --dir DIR KEY VALUE
  flint get --dir DIR KEY
  flint del --dir DIR KEY
  flint list --dir DIR
  flint compact --dir DIR
  flint serve --dir DIR [--addr ADDR]

DIR is the database directory. It is created if it does not exist.
serve listens on 127.0.0.1:7379 unless --addr is set. The host must be
a loopback address.

get prints the value and a newline. list prints live keys in sorted
order, one per line. del of a missing key succeeds. get of a missing
key prints "key not found" and exits 1.

A key that starts with a dash needs -- before it, so the flag parser
leaves it alone.

serve is a local dev server, not internet-facing.
It has no auth and no TLS. Each command is one line:
SET, GET, DEL, LIST, COMPACT, and PING.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "-h", "-help", "--help", "help":
		fmt.Fprint(stdout, usage)
		return 0
	case "put", "get", "del", "list", "compact":
		return cmdStore(args[0], args[1:], stdout, stderr)
	case "serve":
		return cmdServe(args[1:], stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", args[0])
		fmt.Fprint(stderr, usage)
		return 2
	}
}

func cmdStore(name string, argv []string, stdout, stderr io.Writer) int {
	dir, rest, code, ok := parseDir(name, argv, stderr)
	if !ok {
		return code
	}
	want, line := arity(name)
	if len(rest) != want {
		fmt.Fprintln(stderr, line)
		return 2
	}

	db, err := store.Open(dir)
	if err != nil {
		fmt.Fprintf(stderr, "flint: %v\n", err)
		return 1
	}

	var opErr error
	switch name {
	case "put":
		opErr = db.Put([]byte(rest[0]), []byte(rest[1]))
	case "get":
		var val []byte
		val, opErr = db.Get([]byte(rest[0]))
		if opErr == nil {
			fmt.Fprintf(stdout, "%s\n", val)
		}
	case "del":
		opErr = db.Delete([]byte(rest[0]))
	case "list":
		var keys [][]byte
		keys, opErr = db.Keys()
		if opErr == nil {
			for _, k := range keys {
				fmt.Fprintf(stdout, "%s\n", k)
			}
		}
	case "compact":
		opErr = db.Compact()
	default:
		db.Close()
		fmt.Fprintf(stderr, "unknown command %q\n\n", name)
		fmt.Fprint(stderr, usage)
		return 2
	}

	closeErr := db.Close()
	if opErr != nil {
		return report(stderr, opErr)
	}
	return report(stderr, closeErr)
}

func arity(name string) (int, string) {
	switch name {
	case "put":
		return 2, "usage: flint put --dir DIR KEY VALUE"
	case "get":
		return 1, "usage: flint get --dir DIR KEY"
	case "del":
		return 1, "usage: flint del --dir DIR KEY"
	case "list":
		return 0, "usage: flint list --dir DIR"
	case "compact":
		return 0, "usage: flint compact --dir DIR"
	default:
		return 0, usage
	}
}

func cmdServe(argv []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	dir := fs.String("dir", "", "database directory")
	addr := fs.String("addr", server.DefaultAddr, "loopback listen address")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "usage: flint serve --dir DIR [--addr ADDR]")
		return 2
	}
	if *dir == "" {
		fmt.Fprintln(stderr, "flint: --dir is required")
		return 2
	}
	if err := serve(*dir, *addr, stderr); err != nil {
		fmt.Fprintf(stderr, "flint: %v\n", err)
		return 1
	}
	return 0
}

func serve(dir, addr string, stderr io.Writer) error {
	// Register before the listen line is printed, so a signal that arrives
	// during startup is still delivered here instead of killing the process.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)

	db, err := store.Open(dir)
	if err != nil {
		return err
	}
	defer db.Close()

	s, err := server.Listen(db, addr)
	if err != nil {
		return err
	}
	defer s.Close()

	fmt.Fprintf(stderr, "flint: listening on %s\n", s.Addr())

	errc := make(chan error, 1)
	go func() {
		errc <- s.Serve()
	}()

	select {
	case err := <-errc:
		return err
	case <-sig:
		// Close unblocks Accept and any client stuck in a read.
		// Wait until those handlers finish before closing the database.
		cerr := s.Close()
		serr := <-errc
		if cerr != nil {
			return cerr
		}
		return serr
	}
}

func parseDir(name string, argv []string, stderr io.Writer) (string, []string, int, bool) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	dir := fs.String("dir", "", "database directory")
	if err := fs.Parse(argv); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return "", nil, 0, false
		}
		return "", nil, 2, false
	}
	if *dir == "" {
		fmt.Fprintln(stderr, "flint: --dir is required")
		return "", nil, 2, false
	}
	return *dir, fs.Args(), 0, true
}

func report(stderr io.Writer, err error) int {
	if err == nil {
		return 0
	}
	if errors.Is(err, store.ErrNotFound) {
		fmt.Fprintln(stderr, "flint: key not found")
		return 1
	}
	fmt.Fprintf(stderr, "flint: %v\n", err)
	return 1
}
