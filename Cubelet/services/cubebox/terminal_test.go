// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/errdefs"
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/Cubelet/api/services/cubebox/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeTerminalSender struct {
	err    error
	frames []*cubeboxv1.TerminalFrame
}

func (s *fakeTerminalSender) Send(frame *cubeboxv1.TerminalFrame) error {
	s.frames = append(s.frames, frame)
	return s.err
}

type fakeTerminalKiller struct {
	signal syscall.Signal
	err    error
}

func (k *fakeTerminalKiller) Kill(_ context.Context, signal syscall.Signal, _ ...containerd.KillOpts) error {
	k.signal = signal
	return k.err
}

type fakeTerminalDeleter struct {
	errs  []error
	calls int
}

func (d *fakeTerminalDeleter) Delete(context.Context, ...containerd.ProcessDeleteOpts) (*containerd.ExitStatus, error) {
	d.calls++
	if len(d.errs) == 0 {
		return &containerd.ExitStatus{}, nil
	}
	err := d.errs[0]
	d.errs = d.errs[1:]
	if err != nil {
		return nil, err
	}
	return &containerd.ExitStatus{}, nil
}

func TestTerminalOutputWriterCopiesDataAndSetsMetadata(t *testing.T) {
	sender := &fakeTerminalSender{}
	var lastActive int64 = 1
	writer := &terminalOutputWriter{
		stream:      sender,
		sendMu:      &sync.Mutex{},
		lastActive:  &lastActive,
		requestID:   "req-1",
		sessionID:   "session-1",
		sandboxID:   "sandbox-1",
		containerID: "container-1",
	}

	data := []byte("hello")
	n, err := writer.Write(data)
	if err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if n != len(data) {
		t.Fatalf("Write() bytes = %d, want %d", n, len(data))
	}
	data[0] = 'x'

	if len(sender.frames) != 1 {
		t.Fatalf("sent frames = %d, want 1", len(sender.frames))
	}
	frame := sender.frames[0]
	if frame.GetType() != cubeboxv1.TerminalFrame_OUTPUT {
		t.Fatalf("frame type = %v, want OUTPUT", frame.GetType())
	}
	if frame.GetRequestID() != "req-1" || frame.GetSessionId() != "session-1" || frame.GetSandboxId() != "sandbox-1" || frame.GetContainerId() != "container-1" {
		t.Fatalf("frame metadata mismatch: %+v", frame)
	}
	if string(frame.GetData()) != "hello" {
		t.Fatalf("frame data = %q, want %q", string(frame.GetData()), "hello")
	}
	if atomic.LoadInt64(&lastActive) <= 1 {
		t.Fatalf("lastActive was not updated")
	}
}

func TestTerminalOutputWriterHandlesEmptyAndSendError(t *testing.T) {
	sender := &fakeTerminalSender{}
	var lastActive int64
	writer := &terminalOutputWriter{
		stream:     sender,
		sendMu:     &sync.Mutex{},
		lastActive: &lastActive,
	}

	n, err := writer.Write(nil)
	if err != nil {
		t.Fatalf("Write(nil) error = %v", err)
	}
	if n != 0 || len(sender.frames) != 0 {
		t.Fatalf("Write(nil) bytes=%d frames=%d, want 0 and 0", n, len(sender.frames))
	}

	sendErr := errors.New("send failed")
	sender.err = sendErr
	atomic.StoreInt64(&lastActive, 42)
	n, err = writer.Write([]byte("x"))
	if !errors.Is(err, sendErr) {
		t.Fatalf("Write() error = %v, want %v", err, sendErr)
	}
	if n != 0 {
		t.Fatalf("Write() bytes = %d, want 0 on send error", n)
	}
	if got := atomic.LoadInt64(&lastActive); got != 42 {
		t.Fatalf("lastActive = %d, want unchanged value 42 on send error", got)
	}
}

func TestTerminalErrorFrameSetsProtocolFields(t *testing.T) {
	frame := terminalErrorFrame("req-1", "session-1", "sandbox-1", "container-1", "boom")

	if frame.GetType() != cubeboxv1.TerminalFrame_ERROR {
		t.Fatalf("frame type = %v, want ERROR", frame.GetType())
	}
	if frame.GetRequestID() != "req-1" || frame.GetSessionId() != "session-1" || frame.GetSandboxId() != "sandbox-1" || frame.GetContainerId() != "container-1" {
		t.Fatalf("frame metadata mismatch: %+v", frame)
	}
	if frame.GetMessage() != "boom" {
		t.Fatalf("frame message = %q, want %q", frame.GetMessage(), "boom")
	}
}

func TestTerminalIdleExpired(t *testing.T) {
	now := time.Unix(100, 0)
	timeout := 15 * time.Minute

	tests := []struct {
		name       string
		lastActive time.Time
		want       bool
	}{
		{name: "active within timeout", lastActive: now.Add(-timeout + time.Second), want: false},
		{name: "exact timeout boundary", lastActive: now.Add(-timeout), want: true},
		{name: "past timeout", lastActive: now.Add(-timeout - time.Second), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := terminalIdleExpired(tt.lastActive.UnixNano(), now, timeout)
			if got != tt.want {
				t.Fatalf("terminalIdleExpired() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTerminalFrameRefreshesIdleOnlyForInputBytes(t *testing.T) {
	tests := []struct {
		name  string
		frame *cubeboxv1.TerminalFrame
		want  bool
	}{
		{
			name:  "input bytes",
			frame: &cubeboxv1.TerminalFrame{Type: cubeboxv1.TerminalFrame_INPUT, Data: []byte("ls\n")},
			want:  true,
		},
		{
			name:  "empty input",
			frame: &cubeboxv1.TerminalFrame{Type: cubeboxv1.TerminalFrame_INPUT},
			want:  false,
		},
		{
			name:  "ping keepalive",
			frame: &cubeboxv1.TerminalFrame{Type: cubeboxv1.TerminalFrame_PING},
			want:  false,
		},
		{
			name:  "resize control",
			frame: &cubeboxv1.TerminalFrame{Type: cubeboxv1.TerminalFrame_RESIZE, Rows: 31, Cols: 97},
			want:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := terminalFrameRefreshesIdle(tt.frame)
			if got != tt.want {
				t.Fatalf("terminalFrameRefreshesIdle() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTerminalSessionLimiterRejectsPerSandboxLimitAndReleases(t *testing.T) {
	limiter := newTerminalSessionLimiter(2, 0)

	release1, err := limiter.acquire("sandbox-1")
	if err != nil {
		t.Fatalf("first acquire error = %v", err)
	}
	release2, err := limiter.acquire("sandbox-1")
	if err != nil {
		t.Fatalf("second acquire error = %v", err)
	}
	if _, err := limiter.acquire("sandbox-1"); !errors.Is(err, errTerminalSessionLimit) {
		t.Fatalf("third acquire error = %v, want %v", err, errTerminalSessionLimit)
	}

	release1()
	release1()
	if release3, err := limiter.acquire("sandbox-1"); err != nil {
		t.Fatalf("acquire after release error = %v", err)
	} else {
		release3()
	}
	release2()
}

func TestTerminalSessionLimiterRejectsGlobalLimit(t *testing.T) {
	limiter := newTerminalSessionLimiter(0, 2)

	release1, err := limiter.acquire("sandbox-1")
	if err != nil {
		t.Fatalf("first acquire error = %v", err)
	}
	release2, err := limiter.acquire("sandbox-2")
	if err != nil {
		t.Fatalf("second acquire error = %v", err)
	}
	if _, err := limiter.acquire("sandbox-3"); !errors.Is(err, errTerminalSessionLimit) {
		t.Fatalf("global-limited acquire error = %v, want %v", err, errTerminalSessionLimit)
	}

	release1()
	if release3, err := limiter.acquire("sandbox-3"); err != nil {
		t.Fatalf("acquire after global release error = %v", err)
	} else {
		release3()
	}
	release2()
}

func TestTerminalSessionLimiterConcurrentAcquireHonorsLimit(t *testing.T) {
	const limit = 5
	const workers = 32
	limiter := newTerminalSessionLimiter(limit, 0)
	start := make(chan struct{})
	releases := make(chan func(), workers)
	var acquired int64
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			release, err := limiter.acquire("sandbox-1")
			if err != nil {
				return
			}
			atomic.AddInt64(&acquired, 1)
			releases <- release
		}()
	}

	close(start)
	wg.Wait()
	close(releases)

	if acquired != limit {
		t.Fatalf("concurrent acquires = %d, want %d", acquired, limit)
	}
	for release := range releases {
		release()
	}
	if release, err := limiter.acquire("sandbox-1"); err != nil {
		t.Fatalf("acquire after concurrent releases error = %v", err)
	} else {
		release()
	}
}

func TestTerminalStreamClosedCleanly(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "eof", err: io.EOF, want: true},
		{name: "wrapped eof", err: errors.Join(io.EOF), want: true},
		{name: "grpc canceled", err: status.Error(codes.Canceled, "client closed"), want: true},
		{name: "grpc ok", err: status.Error(codes.OK, ""), want: true},
		{name: "grpc unavailable", err: status.Error(codes.Unavailable, "downstream failed"), want: false},
		{name: "plain error", err: errors.New("read failed"), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := terminalStreamClosedCleanly(tt.err)
			if got != tt.want {
				t.Fatalf("terminalStreamClosedCleanly() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTerminalKillProcessUsesSigkill(t *testing.T) {
	killer := &fakeTerminalKiller{}

	if err := terminalKillProcess(context.Background(), killer); err != nil {
		t.Fatalf("terminalKillProcess() error = %v", err)
	}
	if killer.signal != syscall.SIGKILL {
		t.Fatalf("terminalKillProcess() signal = %v, want SIGKILL", killer.signal)
	}
}

func TestTerminalKillProcessReturnsError(t *testing.T) {
	wantErr := errors.New("kill failed")
	killer := &fakeTerminalKiller{err: wantErr}

	if err := terminalKillProcess(context.Background(), killer); !errors.Is(err, wantErr) {
		t.Fatalf("terminalKillProcess() error = %v, want %v", err, wantErr)
	}
}

func TestTerminalDeleteProcessRetriesFailedPrecondition(t *testing.T) {
	oldInterval := terminalDeleteRetryInterval
	terminalDeleteRetryInterval = time.Millisecond
	defer func() { terminalDeleteRetryInterval = oldInterval }()

	deleter := &fakeTerminalDeleter{
		errs: []error{errdefs.ErrFailedPrecondition, nil},
	}

	if err := terminalDeleteProcess(context.Background(), deleter, time.Second); err != nil {
		t.Fatalf("terminalDeleteProcess() error = %v", err)
	}
	if deleter.calls != 2 {
		t.Fatalf("terminalDeleteProcess() calls = %d, want 2", deleter.calls)
	}
}

func TestTerminalDeleteRetryablePinsContainerdStateMessages(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "process must be stopped",
			err:  errors.New("current process state: running, process must be stopped before deletion"),
		},
		{
			name: "current process state",
			err:  errors.New("current process state: running"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !terminalDeleteRetryable(tt.err) {
				t.Fatalf("terminalDeleteRetryable(%v) = false, want true", tt.err)
			}
		})
	}
}

func TestTerminalDeleteProcessTreatsNotFoundAsDeleted(t *testing.T) {
	deleter := &fakeTerminalDeleter{
		errs: []error{errdefs.ErrNotFound},
	}

	if err := terminalDeleteProcess(context.Background(), deleter, time.Second); err != nil {
		t.Fatalf("terminalDeleteProcess() error = %v", err)
	}
	if deleter.calls != 1 {
		t.Fatalf("terminalDeleteProcess() calls = %d, want 1", deleter.calls)
	}
}

func TestTerminalDeleteProcessReturnsNonRetryableError(t *testing.T) {
	wantErr := errors.New("delete failed")
	deleter := &fakeTerminalDeleter{
		errs: []error{wantErr},
	}

	if err := terminalDeleteProcess(context.Background(), deleter, time.Second); !errors.Is(err, wantErr) {
		t.Fatalf("terminalDeleteProcess() error = %v, want %v", err, wantErr)
	}
	if deleter.calls != 1 {
		t.Fatalf("terminalDeleteProcess() calls = %d, want 1", deleter.calls)
	}
}

func TestTerminalWaitDone(t *testing.T) {
	done := make(chan struct{})
	close(done)
	if !terminalWaitDone(done, time.Second) {
		t.Fatalf("terminalWaitDone() = false, want true for closed channel")
	}

	open := make(chan struct{})
	if terminalWaitDone(open, time.Millisecond) {
		t.Fatalf("terminalWaitDone() = true, want false for timeout")
	}
}
