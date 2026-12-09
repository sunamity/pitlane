//go:build !race

package markimg

// race is true when the tests run under the race detector, which makes them many times slower.
const race = false
