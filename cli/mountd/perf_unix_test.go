//go:build linux || darwin

package mountd

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clientcache "gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

func TestSupervisorAsyncPruneDoesNotBlockShutdownAndSerializes(t *testing.T) {
	origInterval := defaultPruneInterval
	defaultPruneInterval = 15 * time.Millisecond
	t.Cleanup(func() { defaultPruneInterval = origInterval })

	mountsRoot := t.TempDir()
	runDir := shortTempDir(t, "gsrun-")

	pruneStarted := make(chan struct{})
	pruneRelease := make(chan struct{})
	var startOnce sync.Once
	var cur, peak atomic.Int32

	env := Env{
		MountsRoot: mountsRoot,
		RuntimeDir: runDir,
		PruneObjectCache: func() {
			n := cur.Add(1)
			for {
				prev := peak.Load()
				if n <= prev || peak.CompareAndSwap(prev, n) {
					break
				}
			}
			startOnce.Do(func() { close(pruneStarted) })
			<-pruneRelease
			cur.Add(-1)
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- env.RunSupervisor(ctx)
	}()

	select {
	case <-pruneStarted:
	case <-time.After(2 * time.Second):
		cancel()
		close(pruneRelease)
		t.Fatal("async prune loop did not invoke PruneObjectCache")
	}

	// Allow several ticks to fire while prune is still running; at most one
	// prune invocation may be active at a time.
	time.Sleep(60 * time.Millisecond)
	if got := peak.Load(); got != 1 {
		cancel()
		close(pruneRelease)
		t.Fatalf("peak concurrent PruneObjectCache calls = %d, want 1", got)
	}

	// Cancel RunSupervisor while PruneObjectCache is still blocked: shutdown
	// must NOT wait for PruneObjectCache.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			close(pruneRelease)
			t.Fatalf("RunSupervisor returned error on cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(pruneRelease)
		t.Fatal("RunSupervisor blocked on slow PruneObjectCache during shutdown")
	}
	close(pruneRelease)
}

func TestSupervisorConnPoolSharesAndRefcounts(t *testing.T) {
	var dials atomic.Int32
	baseDial := func(serverAddr string, isInsecure bool) (*grpc.ClientConn, error) {
		dials.Add(1)
		return grpc.NewClient("passthrough:///127.0.0.1:0", grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	sup := NewSupervisor(context.Background(), Env{DialLazy: baseDial}, io.Discard)
	pEnv := sup.pooledEnv()

	c1, err := pEnv.DialLazy("addr-a:443", false)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := pEnv.DialLazy("addr-a:443", false)
	if err != nil {
		t.Fatal(err)
	}
	if c1 != c2 {
		t.Fatal("expected pooled DialLazy to share one ClientConn for identical (serverAddr, insecure)")
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("dials = %d, want 1", got)
	}

	// Different insecure flag or serverAddr must get distinct connections.
	c3, err := pEnv.DialLazy("addr-a:443", true)
	if err != nil {
		t.Fatal(err)
	}
	if c3 == c1 {
		t.Fatal("different insecure flag should not share ClientConn")
	}
	c4, err := pEnv.DialLazy("addr-b:443", false)
	if err != nil {
		t.Fatal(err)
	}
	if c4 == c1 || c4 == c3 {
		t.Fatal("different serverAddr should not share ClientConn")
	}
	if got := dials.Load(); got != 3 {
		t.Fatalf("dials = %d, want 3", got)
	}

	// Releasing 1 of 2 refs for (addr-a:443, false) keeps connection open.
	pEnv.releaseConn("addr-a:443", false, c1)
	if c1.GetState() == connectivity.Shutdown {
		t.Fatal("ClientConn closed prematurely while second ref was still held")
	}

	// Releasing the last ref closes it and removes it from the pool.
	pEnv.releaseConn("addr-a:443", false, c2)
	if c1.GetState() != connectivity.Shutdown {
		t.Fatalf("ClientConn state after final release = %v, want Shutdown", c1.GetState())
	}

	// Subsequent acquire dials a fresh connection.
	c5, err := pEnv.DialLazy("addr-a:443", false)
	if err != nil {
		t.Fatal(err)
	}
	if c5 == c1 {
		t.Fatal("expected fresh ClientConn after pool entry was released")
	}
	pEnv.releaseConn("addr-a:443", false, c5)
	pEnv.releaseConn("addr-a:443", true, c3)
	pEnv.releaseConn("addr-b:443", false, c4)

	// Concurrent acquires under -race must share one connection cleanly.
	var wg sync.WaitGroup
	conns := make([]*grpc.ClientConn, 8)
	for i := range conns {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c, err := pEnv.DialLazy("addr-race:443", false)
			if err != nil {
				t.Errorf("concurrent DialLazy: %v", err)
				return
			}
			conns[i] = c
		}(i)
	}
	wg.Wait()
	for i := 1; i < len(conns); i++ {
		if conns[i] != conns[0] {
			t.Fatalf("concurrent pooled DialLazy returned mismatched conns[%d] != conns[0]", i)
		}
	}
	for _, c := range conns {
		pEnv.releaseConn("addr-race:443", false, c)
	}
	if conns[0].GetState() != connectivity.Shutdown {
		t.Fatalf("concurrent pooled conn not shut down after all releases: %v", conns[0].GetState())
	}
}

func TestAttachedWorkspaceStatusAndUnmountDoNotBlockOnMoveMu(t *testing.T) {
	cache, err := clientcache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	obj, err := cache.PutBytes([]byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := lazyfs.NewManifest("commit-status", []lazyfs.BaseEntry{
		{Path: "/a.txt", Kind: lazyfs.KindFile, Mode: lazyfs.ModeFile, Size: 5, ContentHash: obj.ContentHash},
	})
	if err != nil {
		t.Fatal(err)
	}
	layer, err := lazyfs.Open(t.TempDir(), m, CacheContent{Cache: cache}, lazyfs.Options{NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer layer.Close()

	unmountCalled := make(chan struct{})
	w := &AttachedWorkspace{
		rec:   Record{ID: "0123456789abcdef", BaseCommit: "commit-status"},
		layer: layer,
		onUnmount: func() {
			close(unmountCalled)
		},
	}

	// Simulate an in-progress rebase/switch holding moveMu.
	w.moveMu.Lock()
	defer w.moveMu.Unlock()

	statusDone := make(chan ControlReply, 1)
	go func() {
		statusDone <- w.Handle(ControlRequest{Op: "status"})
	}()
	select {
	case rep := <-statusDone:
		if rep.BaseCommit != "commit-status" || rep.Error != "" {
			t.Fatalf("status reply while moveMu held = %+v, want BaseCommit=commit-status", rep)
		}
	case <-time.After(time.Second):
		t.Fatal("status blocked behind moveMu")
	}

	unmountDone := make(chan ControlReply, 1)
	go func() {
		unmountDone <- w.Handle(ControlRequest{Op: "unmount"})
	}()
	select {
	case rep := <-unmountDone:
		if rep.Error != "" {
			t.Fatalf("unmount reply while moveMu held = %+v", rep)
		}
	case <-time.After(time.Second):
		t.Fatal("unmount blocked behind moveMu")
	}
	select {
	case <-unmountCalled:
	case <-time.After(time.Second):
		t.Fatal("onUnmount was not triggered")
	}
}
