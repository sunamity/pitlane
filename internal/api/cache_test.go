package api

import "testing"

func TestValidCacheEntryName(t *testing.T) {
	for _, ok := range []string{"a", "0a1b2c.tar.zst", "abc-meta.json", "ab/cd/abcdef", "A_b+c=d,e@f", "a/b/c/d"} {
		if !ValidCacheEntryName(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	long := make([]byte, 241)
	for i := range long {
		long[i] = 'a'
	}
	for _, bad := range []string{"", ".", "..", "../x", "a/../b", "/abs", "a//b", "a/", ".hidden", "a/.b", "a\\b", "a b", "a\x00b", "a/b/c/d/e", string(long), "é", "-x", "a:b"} {
		if ValidCacheEntryName(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestValidCacheSync(t *testing.T) {
	for _, ok := range []string{"shared", "turbo/shared", "a.b-c_d", "a/b/c"} {
		if !ValidCacheSync(ok) {
			t.Errorf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", ".", "..", "../x", "/x", "a//b", "a/b/c/d", ".git", "A b", "a/"} {
		if ValidCacheSync(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}
