//go:build darwin

// Local rebuild-only helper. RenamexNp(RENAME_EXCL) atomically refuses an
// occupied destination and never falls back to copying across filesystems.
package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: rename-excl <source> <destination>")
		os.Exit(2)
	}
	if err := unix.RenamexNp(os.Args[1], os.Args[2], unix.RENAME_EXCL); err != nil {
		fmt.Fprintf(os.Stderr, "exclusive rename failed: %v\n", err)
		os.Exit(1)
	}
}
