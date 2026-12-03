//go:build !darwin

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "iosmem-tund: macOS only")
	os.Exit(1)
}
