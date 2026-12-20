package service

import (
	"context"
	"io"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/metadata"
)

type fakeRunnerConnectStream struct {
	ctx  context.Context
	in   chan *corev1.DaemonMessage
	out  chan *corev1.ServerMessage
	done chan struct{}
}

func newFakeRunnerConnectStream(ctx context.Context) *fakeRunnerConnectStream {
	return &fakeRunnerConnectStream{
		ctx:  ctx,
		in:   make(chan *corev1.DaemonMessage, 8),
		out:  make(chan *corev1.ServerMessage, 16),
		done: make(chan struct{}),
	}
}

func (f *fakeRunnerConnectStream) Context() context.Context     { return f.ctx }
func (f *fakeRunnerConnectStream) SetHeader(metadata.MD) error  { return nil }
func (f *fakeRunnerConnectStream) SendHeader(metadata.MD) error { return nil }
func (f *fakeRunnerConnectStream) SetTrailer(metadata.MD)       {}
func (f *fakeRunnerConnectStream) SendMsg(any) error            { return nil }
func (f *fakeRunnerConnectStream) RecvMsg(any) error            { return nil }
func (f *fakeRunnerConnectStream) Send(m *corev1.ServerMessage) error {
	select {
	case f.out <- m:
		return nil
	case <-f.ctx.Done():
		return f.ctx.Err()
	}
}
func (f *fakeRunnerConnectStream) Recv() (*corev1.DaemonMessage, error) {
	select {
	case m, ok := <-f.in:
		if !ok {
			return nil, io.EOF
		}
		return m, nil
	case <-f.ctx.Done():
		return nil, f.ctx.Err()
	}
}

func TestRunnerCLIUpdatePushOverConnectAndStandby(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := asUser(t, handlers, "user_alice", "alice")
	aliceID, _ := authctx.SubjectID(alice)
	if err := mem.Auth.CreateOrganization(alice, "gitslice", []string{aliceID}, aliceID); err != nil {
		t.Fatalf("CreateOrganization(gitslice): %v", err)
	}
	cliSliceRef := &corev1.SliceRef{Account: "gitslice", Slice: "cli"}
	mem.PutSlice(cliSliceRef, []string{"/gitslice/cli"}, "public")

	connCtx, cancelConn := context.WithCancel(alice)
	defer cancelConn()
	stream := newFakeRunnerConnectStream(connCtx)
	stream.in <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_Register{
			Register: &corev1.RegisterDaemon{
				Name:    "box-1",
				Runtime: automationDaemonRuntime,
				Version: "v0.4.8",
			},
		},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- handlers.Runner.Connect(stream)
	}()

	// Receive initial DaemonRegistered (no CLI release yet).
	select {
	case msg := <-stream.out:
		reg := msg.GetRegistered()
		if reg == nil || reg.GetDaemonId() == "" {
			t.Fatalf("first message = %+v, want DaemonRegistered", msg)
		}
		if reg.GetLatestCliVersion() != "" {
			t.Fatalf("initial LatestCliVersion = %q, want empty", reg.GetLatestCliVersion())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DaemonRegistered")
	}

	// Create a gitslice/cli release and upload a binary archive first; should NOT push yet.
	rel, err := handlers.Release.CreateRelease(alice, &corev1.CreateReleaseRequest{
		Slice:   cliSliceRef,
		TagName: "v0.9.0",
		Title:   "gs v0.9.0",
	})
	if err != nil {
		t.Fatalf("CreateRelease: %v", err)
	}
	if _, err := handlers.Release.UploadReleaseAsset(alice, &corev1.UploadReleaseAssetRequest{
		ReleaseId: rel.GetId(),
		Name:      "gs_linux_amd64.tar.gz",
		Data:      []byte("archive"),
	}); err != nil {
		t.Fatalf("UploadReleaseAsset(archive): %v", err)
	}
	select {
	case msg := <-stream.out:
		t.Fatalf("unexpected push before checksums.txt upload: %+v", msg)
	case <-time.After(50 * time.Millisecond):
	}

	// Uploading checksums.txt (final step of release workflow) pushes CliUpdateAvailable immediately.
	if _, err := handlers.Release.UploadReleaseAsset(alice, &corev1.UploadReleaseAssetRequest{
		ReleaseId: rel.GetId(),
		Name:      "checksums.txt",
		Data:      []byte("deadbeef  gs_linux_amd64.tar.gz\n"),
	}); err != nil {
		t.Fatalf("UploadReleaseAsset(checksums.txt): %v", err)
	}
	select {
	case msg := <-stream.out:
		upd := msg.GetCliUpdateAvailable()
		if upd == nil || upd.GetLatestVersion() != "v0.9.0" {
			t.Fatalf("pushed message = %+v, want CliUpdateAvailable{v0.9.0}", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CliUpdateAvailable push")
	}

	// StandbyPoll also returns LatestCliVersion immediately (even without polling releases externally).
	checkMax := int64(200 << 30)
	checkUsed := int64(18 << 30)
	builderMax := int64(0)
	builderUsed := int64(12 << 30)
	pollResp, err := handlers.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "box-1",
		Runtime: automationDaemonRuntime,
		Version: "v0.4.8",
		Metadata: &corev1.RunnerMetadata{
			Os:                    "linux",
			Arch:                  "amd64",
			CheckCacheMaxBytes:    &checkMax,
			CheckCacheUsedBytes:   &checkUsed,
			BuilderCacheMaxBytes:  &builderMax,
			BuilderCacheUsedBytes: &builderUsed,
		},
	})
	if err != nil {
		t.Fatalf("StandbyPoll: %v", err)
	}
	if pollResp.GetLatestCliVersion() != "v0.9.0" {
		t.Fatalf("StandbyPoll.LatestCliVersion = %q, want v0.9.0", pollResp.GetLatestCliVersion())
	}

	// Verify RunnerMetadata cache telemetry persisted and returned via ListRunners.
	listed, err := handlers.Runner.ListRunners(alice, &corev1.ListDaemonsRequest{})
	if err != nil {
		t.Fatalf("ListRunners: %v", err)
	}
	if len(listed.GetDaemons()) != 1 {
		t.Fatalf("ListRunners count = %d, want 1", len(listed.GetDaemons()))
	}
	gotMeta := listed.GetDaemons()[0].GetMetadata()
	if gotMeta == nil {
		t.Fatal("ListRunners returned nil metadata")
	}
	if gotMeta.CheckCacheMaxBytes == nil || *gotMeta.CheckCacheMaxBytes != checkMax ||
		gotMeta.CheckCacheUsedBytes == nil || *gotMeta.CheckCacheUsedBytes != checkUsed ||
		gotMeta.BuilderCacheMaxBytes == nil || *gotMeta.BuilderCacheMaxBytes != 0 ||
		gotMeta.BuilderCacheUsedBytes == nil || *gotMeta.BuilderCacheUsedBytes != builderUsed {
		t.Fatalf("persisted cache metadata mismatch: %+v", gotMeta)
	}

	// Scale-to-zero idle fast path still advertises cached LatestCliVersion without touching SQL.
	handlers.Runner.gate = activity.NewIdle(time.Minute)
	idleResp, err := handlers.Runner.StandbyPoll(alice, &corev1.StandbyPollRequest{
		Name:    "box-1",
		Runtime: automationDaemonRuntime,
		Version: "v0.4.8",
	})
	if err != nil {
		t.Fatalf("idle StandbyPoll: %v", err)
	}
	if idleResp.GetLatestCliVersion() != "v0.9.0" {
		t.Fatalf("idle StandbyPoll.LatestCliVersion = %q, want v0.9.0", idleResp.GetLatestCliVersion())
	}

	close(stream.in)
	<-errCh
}

func TestRunnerCLIUpdateBroadcastsAcrossClusterReplicas(t *testing.T) {
	mem := memory.New()
	stores := Stores{
		Auth:        mem.Auth,
		Blobs:       mem.Blobs,
		Changesets:  mem.Changesets,
		Repository:  mem.Repository,
		Slices:      mem.Slices,
		Agents:      mem.Agents,
		Checks:      mem.Checks,
		Automations: mem.Automations,
		Releases:    mem.Releases,
	}

	net := clusterbus.NewMemoryNetwork()
	busA := &notifyingBus{Bus: net.Node("replica-a"), subscribed: make(chan struct{})}
	busB := &notifyingBus{Bus: net.Node("replica-b"), subscribed: make(chan struct{})}

	handlersA := New(stores, mem.Objects, nil, Options{ClusterBus: busA, NodeID: "replica-a"})
	handlersB := New(stores, mem.Objects, nil, Options{ClusterBus: busB, NodeID: "replica-b"})

	alice := asUser(t, handlersA, "user_alice", "alice")
	aliceID, _ := authctx.SubjectID(alice)
	if err := mem.Auth.CreateOrganization(alice, "gitslice", []string{aliceID}, aliceID); err != nil {
		t.Fatalf("CreateOrganization(gitslice): %v", err)
	}
	cliSliceRef := &corev1.SliceRef{Account: "gitslice", Slice: "cli"}
	mem.PutSlice(cliSliceRef, []string{"/gitslice/cli"}, "public")

	busCtx, cancelBus := context.WithCancel(context.Background())
	defer cancelBus()
	go handlersA.Runner.runClusterBus(busCtx)
	go handlersB.Runner.runClusterBus(busCtx)
	for name, ch := range map[string]chan struct{}{"replica-a": busA.subscribed, "replica-b": busB.subscribed} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for %s cluster bus subscription", name)
		}
	}

	// Connect a runner to replica B.
	connCtx, cancelConn := context.WithCancel(alice)
	defer cancelConn()
	streamB := newFakeRunnerConnectStream(connCtx)
	streamB.in <- &corev1.DaemonMessage{
		Payload: &corev1.DaemonMessage_Register{
			Register: &corev1.RegisterDaemon{
				Name:    "box-b",
				Runtime: automationDaemonRuntime,
				Version: "v0.4.8",
			},
		},
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- handlersB.Runner.Connect(streamB)
	}()
	select {
	case <-streamB.out:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for replica B DaemonRegistered")
	}

	// Publish CLI release on replica A; replica B's runner should receive CliUpdateAvailable.
	rel, err := handlersA.Release.CreateRelease(alice, &corev1.CreateReleaseRequest{
		Slice:   cliSliceRef,
		TagName: "v0.9.5",
		Title:   "gs v0.9.5",
	})
	if err != nil {
		t.Fatalf("CreateRelease: %v", err)
	}
	if _, err := handlersA.Release.UploadReleaseAsset(alice, &corev1.UploadReleaseAssetRequest{
		ReleaseId: rel.GetId(),
		Name:      "checksums.txt",
		Data:      []byte("deadbeef  gs_linux_amd64.tar.gz\n"),
	}); err != nil {
		t.Fatalf("UploadReleaseAsset: %v", err)
	}

	select {
	case msg := <-streamB.out:
		upd := msg.GetCliUpdateAvailable()
		if upd == nil || upd.GetLatestVersion() != "v0.9.5" {
			t.Fatalf("replica B pushed = %+v, want CliUpdateAvailable{v0.9.5}", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cross-replica CliUpdateAvailable push")
	}

	close(streamB.in)
	<-errCh
}
