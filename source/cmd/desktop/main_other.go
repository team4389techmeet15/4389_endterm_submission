//go:build !darwin && !linux

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "accesslayer desktop shell currently targets macOS and Linux; the Windows shell is planned for a later slice.")
	os.Exit(1)
}
