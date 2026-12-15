// Command flint is the command-line tool for the flint-kv store.
// It only prints help. Programs open a database with internal/store.
package main

import (
	"fmt"
	"os"
)

const usage = `flint is a small crash-safe key-value store.

Usage:
  flint --help

This command does not open a database yet.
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
