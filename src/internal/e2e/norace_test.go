//go:build !race

package e2e

// raceEnabled reports whether the race detector is on. It slows the CPU
// work of a read several times over, so timings say little.
const raceEnabled = false
