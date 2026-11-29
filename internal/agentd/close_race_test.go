package agentd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc"
)

type blockingAuthClient struct {
	fakeAgentAuthClient
	inCreate       chan struct{}
	createCanceled chan struct{}
}

func (b *blockingAuthClient) CreateApiKey(ctx context.Context, req *corev1.CreateApiKeyRequest, opts ...grpc.CallOption) (*corev1.CreateApiKeyResponse, error) {
	close(b.inCreate)
	<-ctx.Done()
	close(b.createCanceled)
	return nil, ctx.Err()
}

func TestHandleCloseWorkspaceCancelsInFlightStartConversation(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "conversations"), 0o700); err != nil {
		t.Fatal(err)
	}
	auth := &blockingAuthClient{
		inCreate:       make(chan struct{}),
		createCanceled: make(chan struct{}),
	}
	d := &Daemon{
		Host: HostCallbacks{
			Home:       t.TempDir(),
			ServerAddr: "127.0.0.1:9090",
			Token:      "daemon-root-token",
		},
		Auth:          auth,
		Runtime:       &fakeAgentRuntime{skipHistory: true},
		BaseCtx:       context.Background(),
		WorkingDir:    root,
		DaemonID:      "agent_daemon_1",
		AllowedSlices: []string{"acme/app"},
		conversations: map[string]*Conversation{},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.HandleStartConversation(context.Background(), &corev1.StartConversation{
			ConversationId: "conv_race_1",
			Slice:          &corev1.SliceRef{Account: "acme", Slice: "app"},
			SliceId:        "slice_1",
			Role:           "writer",
		})
	}()

	select {
	case <-auth.inCreate:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for HandleStartConversation to enter CreateApiKey")
	}

	d.HandleCloseWorkspace(&corev1.CloseWorkspace{
		ConversationId:  "conv_race_1",
		DeleteWorkspace: true,
	})

	select {
	case <-auth.createCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("HandleCloseWorkspace did not cancel in-flight StartConversation context")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("HandleStartConversation did not exit after close")
	}
	if got := d.getConversation("conv_race_1"); got != nil {
		t.Fatalf("closed conversation still registered in daemon map")
	}
}
