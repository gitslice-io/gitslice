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

func TestDriverRegistryOpenWithOptions(t *testing.T) {
	const testDriver = "test_fake_opts_driver"
	var gotDSN string
	var gotOpts OpenOptions
	RegisterDriverWithOptions(testDriver, func(ctx context.Context, dsn string, opts OpenOptions) (Backend, error) {
		gotDSN = dsn
		gotOpts = opts
		return nil, nil
	})
	t.Cleanup(func() {
		driversMu.Lock()
		delete(drivers, testDriver)
		driversMu.Unlock()
	})

	wantOpts := OpenOptions{
		ReadDatabaseURL:  "fake://replica",
		ReadMaxOpenConns: 12,
	}
	if _, err := OpenWithOptions(context.Background(), testDriver, "fake://primary", wantOpts); err != nil {
		t.Fatalf("OpenWithOptions(%q): %v", testDriver, err)
	}
	if gotDSN != "fake://primary" {
		t.Fatalf("dsn = %q, want fake://primary", gotDSN)
	}
	if gotOpts != wantOpts {
		t.Fatalf("opts = %+v, want %+v", gotOpts, wantOpts)
	}
	// Plain Open passes empty options.
	if _, err := Open(context.Background(), testDriver, "fake://primary2"); err != nil {
		t.Fatalf("Open(%q): %v", testDriver, err)
	}
	if gotOpts != (OpenOptions{}) {
		t.Fatalf("Open() opts = %+v, want zero OpenOptions", gotOpts)
	}
}
