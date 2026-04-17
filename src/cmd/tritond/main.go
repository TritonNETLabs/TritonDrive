// Command tritond is the TritonDrive storage daemon.
//
// It assembles the layer stack from configuration -- backends, redundancy,
// cache, crypto, VFS -- and starts the configured protocol adapters.
package main

import (
	"fmt"
	"os"
)

// version is set at build time via -ldflags.
var version = "dev"

func main() {
	fmt.Printf("tritond %s\n", version)
	fmt.Fprintln(os.Stderr, "not implemented: no layers are wired up yet")
	os.Exit(1)
}
