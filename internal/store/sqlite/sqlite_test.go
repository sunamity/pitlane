package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/sunamity/pitlane/internal/store"
	"github.com/sunamity/pitlane/internal/store/storetest"
)

func TestConformance(t *testing.T) {
	storetest.Run(t, func(t *testing.T, now func() time.Time) store.Store {
		dir := t.TempDir()
		s, err := Open(context.Background(), Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs"), Now: now})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	})
}

func TestReopen(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	opts := Options{Path: filepath.Join(dir, "pitlane.db"), LogDir: filepath.Join(dir, "logs")}
	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateToken(ctx, "default", "admin", []string{"admin"}, "h", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Authenticate(ctx, "default", "h"); err != nil {
		t.Fatal(err)
	}
}
