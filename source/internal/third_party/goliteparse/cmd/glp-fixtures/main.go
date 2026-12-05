package main

import (
	"os"

	"github.com/no-one9999/goliteparse/fixture"
)

func main() {
	for _, inv := range fixture.Northline() {
		os.WriteFile(os.Args[1]+"/"+inv.Name+".pdf", inv.PDF, 0o644)
	}
}
