package packed

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"
)

func TestPutPackParallelCompressionRoundTrip(t *testing.T) {
	ctx := context.Background()
	base := newMemObjectStore()
	idx := newMemIndex()
	store := New(base, idx).(*Store)

	objects := make(map[string][]byte, 64)
	for i := 0; i < 64; i++ {
		key := fmt.Sprintf("trees/sha256/aa/bb/%060x.json", i)
		payload := bytes.Repeat([]byte(fmt.Sprintf(`{"name":"file-%04d.go","size":%d},`, i, i*100)), 256)
		objects[key] = payload
	}

	if err := store.PutPack(ctx, "packs/trees/parallel_test.pack", objects); err != nil {
		t.Fatalf("PutPack: %v", err)
	}
	for key, want := range objects {
		rc, err := store.Get(ctx, key, 0, 0)
		if err != nil {
			t.Fatalf("Get(%s): %v", key, err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("ReadAll(%s): %v", key, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("Get(%s) mismatch: got %d bytes, want %d bytes", key, len(got), len(want))
		}
	}
}
