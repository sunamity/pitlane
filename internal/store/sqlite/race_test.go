//go:build race

package sqlite

// race is true when the tests run under the race detector, which makes SQLite many times slower.
const race = true
