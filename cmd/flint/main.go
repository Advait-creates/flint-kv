// Command flint is the command-line tool for the flint-kv store.
// The store is not built yet, so this binary only prints help.
package main

import (
	"fmt"
	"os"
)

const usage = `flint is a small crash-safe key-value store.

Usage:
  flint --help

The database is not implemented yet.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}

	switch os.Args[1] {
	case "-h", "-help", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}
