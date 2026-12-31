package runnerd

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

const (
	SendBuffer             = 128
	HeartbeatInterval      = 15 * time.Second
	InboundStaleTimeout    = 50 * time.Second
	InboundStaleCheckEvery = 10 * time.Second
	RecentCheckRunLimit    = 256
	MaxPendingEvents       = 10000
	DefaultDetachAfter     = 2 * time.Minute
	DetachCheckEvery       = 5 * time.Second
	StandbyPollDefault     = 30 * time.Second
	StandbyPollMin         = 5 * time.Second
	StandbyPollMax         = 5 * time.Minute
	StandbyCallTimeout     = 20 * time.Second
)

var ErrAgentDetached = errors.New("runner detached")

type SendQueue struct {
	Ch      chan *corev1.RunnerMessage
	Done    chan struct{}
	mu      sync.Mutex
	sendErr error
}

// DaemonMessageSender is the send half of a bidirectional RunnerService.Connect
// client stream.
type DaemonMessageSender interface {
	Send(*corev1.RunnerMessage) error
	CloseSend() error
}

// DaemonConnectStream is satisfied by corev1.RunnerService_ConnectClient.
type DaemonConnectStream interface {
	DaemonMessageSender
	Recv() (*corev1.ServerMessage, error)
}

func NewSendQueue(ctx context.Context, stream DaemonMessageSender, buffer int) *SendQueue {
	return NewSendQueueWithCancel(ctx, nil, stream, buffer)
}

func NewSendQueueWithCancel(ctx context.Context, onError func(), stream DaemonMessageSender, buffer int) *SendQueue {
	q := &SendQueue{
		Ch:   make(chan *corev1.RunnerMessage, buffer),
		Done: make(chan struct{}),
	}
	go func() {
		defer close(q.Done)
		for {
			select {
			case <-ctx.Done():
				_ = stream.CloseSend()
				q.setErr(ctx.Err())
				return
			case msg := <-q.Ch:
				if msg == nil {
					continue
				}
				if err := stream.Send(msg); err != nil {
					q.setErr(err)
					if onError != nil {
						onError()
					}
					return
				}
			}
		}
	}()
	return q
}

func (q *SendQueue) Send(ctx context.Context, msg *corev1.RunnerMessage) error {
	select {
	case <-q.Done:
		if err := q.Err(); err != nil {
			return err
		}
		return io.ErrClosedPipe
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-q.Done:
		if err := q.Err(); err != nil {
			return err
		}
		return io.ErrClosedPipe
	case q.Ch <- msg:
		return nil
	}
}

func (q *SendQueue) Wait() error {
	<-q.Done
	return q.Err()
}

func (q *SendQueue) setErr(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.sendErr = err
}

func (q *SendQueue) Err() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.sendErr
}

type InboundState struct {
	mu   sync.Mutex
	last time.Time
}

func NewInboundState(now time.Time) *InboundState {
	return &InboundState{last: now}
}

func (s *InboundState) Mark(now time.Time) {
	s.mu.Lock()
	s.last = now
	s.mu.Unlock()
}

func (s *InboundState) LastSeen() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func InboundStale(last time.Time, now time.Time, timeout time.Duration) bool {
	if last.IsZero() || timeout <= 0 || now.Before(last) {
		return false
	}
	return now.Sub(last) > timeout
}

func RegisterDaemonMessage(name, runtimeName, version, instanceID string, concurrency int, allowHostExec bool) *corev1.RunnerMessage {
	return RegisterDaemonMessageWithLabels(name, runtimeName, version, instanceID, concurrency, allowHostExec, nil)
}

func RegisterDaemonMessageWithLabels(name, runtimeName, version, instanceID string, concurrency int, allowHostExec bool, labels []string) *corev1.RunnerMessage {
	name = ResolvedRunnerName(name)
	version = strings.TrimSpace(version)
	if version == "" {
		version = "dev"
	}
	runtimes := DetectContainerRuntimes()
	return &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Register{Register: &corev1.RegisterRunner{
			Name:              name,
			Runtime:           runtimeName,
			Version:           version,
			ContainerRuntimes: runtimes,
			AllowHostExec:     allowHostExec,
			InstanceId:        instanceID,
			Concurrency:       int32(concurrency),
			Metadata:          CollectRunnerMetadata(labels, runtimes, allowHostExec, concurrency),
		}},
	}
}

func HeartbeatDaemonMessage() *corev1.RunnerMessage {
	return &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Heartbeat{Heartbeat: &corev1.Heartbeat{}},
	}
}

func HeartbeatDaemonMessageWithActiveRuns(activeRuns []*corev1.ActiveRunnerRun) *corev1.RunnerMessage {
	return &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Heartbeat{Heartbeat: &corev1.Heartbeat{
			ActiveRuns:         activeRuns,
			ActiveRunsReported: true,
		}},
	}
}

func DetachDaemonMessage() *corev1.RunnerMessage {
	return &corev1.RunnerMessage{Payload: &corev1.RunnerMessage_Detach{Detach: &corev1.Detach{}}}
}

func SubscribeEventsDaemonMessage(sub *corev1.SubscribeEvents) *corev1.RunnerMessage {
	if sub == nil {
		sub = &corev1.SubscribeEvents{}
	}
	return &corev1.RunnerMessage{Payload: &corev1.RunnerMessage_SubscribeEvents{SubscribeEvents: sub}}
}

const (
	defaultMinCheckConcurrency = 1
	defaultMaxCheckConcurrency = 8
	reservedHostMemoryBytes    = 4 * 1024 * 1024 * 1024 // 4 GiB reserved for host OS + container VM
	bytesPerCheckSlotMemory    = 4 * 1024 * 1024 * 1024 // 4 GiB per concurrent containerized check
)

// DefaultCheckConcurrencyFor computes a safe default concurrent check limit
// from host CPU cores and RAM (after reserving headroom for the host OS and
// container runtime VM) so containerized E2E checks do not thrash memory or
// exhaust Docker's default bridge address pools.
func DefaultCheckConcurrencyFor(cpus int, memBytes int64) int {
	n := cpus / 2
	if n < defaultMinCheckConcurrency {
		n = defaultMinCheckConcurrency
	}
	if memBytes > 0 {
		usable := memBytes - reservedHostMemoryBytes
		if usable < 0 {
			usable = 0
		}
		memSlots := int(usable / bytesPerCheckSlotMemory)
		if memSlots < defaultMinCheckConcurrency {
			memSlots = defaultMinCheckConcurrency
		}
		if memSlots < n {
			n = memSlots
		}
	}
	if n > defaultMaxCheckConcurrency {
		n = defaultMaxCheckConcurrency
	}
	return n
}

// DefaultCheckConcurrency computes the safe default concurrent check limit for
// this host.
func DefaultCheckConcurrency() int {
	info := cachedPlatformHostInfo()
	return DefaultCheckConcurrencyFor(runtime.NumCPU(), info.MemoryBytes)
}

// CheckSlotsFromEnv returns the daemon's check concurrency semaphore.
// GITSLICE_CHECK_CONCURRENCY accepts a positive integer, or "unlimited"/"0" to
// opt out of a limit. When unset, a safe host-based default is used.
func CheckSlotsFromEnv() chan struct{} {
	return CheckSlotsFor(0)
}

// CheckSlotsFor resolves check concurrency from an explicit flag override (>0),
// else GITSLICE_CHECK_CONCURRENCY, else DefaultCheckConcurrency(). Pass -1 (or
// set GITSLICE_CHECK_CONCURRENCY=unlimited or 0) to opt into unlimited slots.
func CheckSlotsFor(override int) chan struct{} {
	if override > 0 {
		return make(chan struct{}, override)
	}
	if override < 0 {
		return nil
	}
	raw, ok := os.LookupEnv("GITSLICE_CHECK_CONCURRENCY")
	if ok {
		trimmed := strings.TrimSpace(strings.ToLower(raw))
		if trimmed == "unlimited" || trimmed == "0" {
			return nil
		}
		if n, err := strconv.Atoi(trimmed); err == nil && n > 0 {
			return make(chan struct{}, n)
		}
	}
	return make(chan struct{}, DefaultCheckConcurrency())
}

func NewInstanceID() string {
	var b [8]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return fmt.Sprintf("p%d", os.Getpid())
	}
	return hex.EncodeToString(b[:])
}

func StandbyRetryWait(failures int) time.Duration {
	return min(StandbyPollDefault<<min(max(failures-1, 0), 8), StandbyPollMax)
}

func StandbyPollOverride() (time.Duration, bool) {
	value := strings.TrimSpace(os.Getenv("GITSLICE_RUNNER_POLL_INTERVAL"))
	if value == "" {
		return 0, false
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed < 10*time.Millisecond {
		return 0, false
	}
	return parsed, true
}

func IsStandbyUnsupported(err error) bool {
	switch grpcstatus.Code(err) {
	case codes.Unimplemented, codes.FailedPrecondition:
		return true
	}
	return false
}
