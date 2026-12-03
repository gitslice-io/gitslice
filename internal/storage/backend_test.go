package storage

import (
	"context"
	"strings"
	"testing"
)

func TestDriverRegistry(t *testing.T) {
	if NormalizeDriver("") != DefaultDriver {
		t.Fatalf("empty driver normalized to %q, want %q", NormalizeDriver(""), DefaultDriver)
	}
	if NormalizeDriver("  TiDB ") != "tidb" {
		t.Fatalf("unexpected normalized driver %q", NormalizeDriver("  TiDB "))
	}

	const testDriver = "test_fake_driver"
	called := false
	RegisterDriver(testDriver, func(ctx context.Context, dsn string) (Backend, error) {
		called = true
		if dsn != "fake://dsn" {
			t.Fatalf("unexpected dsn %q", dsn)
		}
		return nil, nil
	})
	t.Cleanup(func() {
		driversMu.Lock()
		delete(drivers, testDriver)
		driversMu.Unlock()
	})

	if !HasDriver(testDriver) {
		t.Fatalf("expected HasDriver(%q) to be true", testDriver)
	}
	if _, err := Open(context.Background(), testDriver, "fake://dsn"); err != nil {
		t.Fatalf("Open(%q): %v", testDriver, err)
	}
	if !called {
		t.Fatal("expected registered opener to be called")
	}
	if _, err := Open(context.Background(), "no_such_driver", "x"); err == nil || !strings.Contains(err.Error(), "unknown database driver") {
		t.Fatalf("expected unknown driver error, got %v", err)
	}
}
