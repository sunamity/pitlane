package server

import (
	"testing"
	"time"
)

func TestBucketsCapAndKey(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	bs := newBuckets(1, time.Minute, 2)
	if !bs.take("a", now) || !bs.take("b", now) {
		t.Fatal("first tokens")
	}
	// Full, and neither bucket has refilled: a new address is refused rather than grow the map.
	if bs.take("c", now) {
		t.Fatal("a third address while the map is full")
	}
	// Once they refill, they are forgotten to make room.
	if !bs.take("c", now.Add(time.Minute)) || len(bs.m) != 1 {
		t.Fatalf("after a refill: %d buckets", len(bs.m))
	}

	if k1, k2 := bucketKey("2001:db8:1:2::1"), bucketKey("2001:db8:1:2:ffff::9"); k1 != k2 || k1 != "2001:db8:1:2::/64" {
		t.Fatalf("IPv6 keys %q %q", k1, k2)
	}
	if k := bucketKey("100.64.0.7"); k != "100.64.0.7" {
		t.Fatalf("IPv4 key %q", k)
	}
}
