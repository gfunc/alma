//go:build race

package wecom

// raceOn says the test binary carries the race detector, whose overhead
// is not the package's.
const raceOn = true
