//go:build !darwin

// Command helperhost is the macOS helper host. On other systems it only
// reports that it does not run there, so the module still builds.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "helperhost: runs only on macOS")
	os.Exit(1)
}
