// Command tritonctl is the administrative CLI.
//
// Intended scope: inspect and validate configuration, list backends and their
// health, report durability status per profile, and trigger scrub and repair.
package main

import (
	"fmt"
	"os"
)

// version is set at build time via -ldflags.
var version = "dev"

func main() {
	fmt.Printf("tritonctl %s\n", version)
	fmt.Fprintln(os.Stderr, "not implemented")
	os.Exit(1)
}
