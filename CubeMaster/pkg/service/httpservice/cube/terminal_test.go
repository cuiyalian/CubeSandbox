// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/api/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/base/constants"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/cubelet"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
	"google.golang.org/grpc/metadata"
)

type fakeTerminalClient struct {
	recvErr error
}

func (f *fakeTerminalClient) Send(*cubebox.TerminalFrame) error { return nil }

func (f *fakeTerminalClient) Recv() (*cubebox.TerminalFrame, error) { return nil, f.recvErr }

func (f *fakeTerminalClient) Header() (metadata.MD, error) { return nil, nil }

func (f *fakeTerminalClient) Trailer() metadata.MD { return nil }

func (f *fakeTerminalClient) CloseSend() error { return nil }

func (f *fakeTerminalClient) Context() context.Context { return context.Background() }

func (f *fakeTerminalClient) SendMsg(any) error { return nil }

func (f *fakeTerminalClient) RecvMsg(any) error { return nil }

type fakeTerminalWriter struct {
	controls []terminalWSControlFrame
	messages []fakeTerminalMessage
}

type fakeTerminalMessage struct {
	messageType int
	data        []byte
}

func (w *fakeTerminalWriter) writeControl(frame terminalWSControlFrame) error {
	w.controls = append(w.controls, frame)
	return nil
}

func (w *fakeTerminalWriter) writeMessage(messageType int, data []byte) error {
	w.messages = append(w.messages, fakeTerminalMessage{messageType: messageType, data: data})
	return nil
}

func TestTerminalOriginAllowed(t *testing.T) {
	tests := []struct {
		name   string
		host   string
		origin string
		want   bool
	}{
		{name: "missing origin", host: "127.0.0.1:8089", want: false},
		{name: "same host", host: "127.0.0.1:8089", origin: "http://127.0.0.1:8089", want: true},
		{name: "same host different case", host: "LOCALHOST:8089", origin: "http://localhost:8089", want: true},
		{name: "different port", host: "127.0.0.1:8089", origin: "http://127.0.0.1:12088", want: false},
		{name: "different host", host: "127.0.0.1:8089", origin: "https://example.com", want: false},
		{name: "invalid origin", host: "127.0.0.1:8089", origin: "://bad", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &http.Request{
				Host:   tt.host,
				Header: http.Header{},
			}
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}

			if got := terminalOriginAllowed(req); got != tt.want {
				t.Fatalf("terminalOriginAllowed() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParseTerminalUint32(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		fallback uint32
		want     uint32
	}{
		{name: "blank", raw: "", fallback: 24, want: 24},
		{name: "spaces", raw: " 80 ", fallback: 24, want: 80},
		{name: "zero", raw: "0", fallback: 24, want: 24},
		{name: "negative", raw: "-1", fallback: 24, want: 24},
		{name: "invalid", raw: "wide", fallback: 24, want: 24},
		{name: "too large", raw: "4294967296", fallback: 24, want: 24},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseTerminalUint32(tt.raw, tt.fallback); got != tt.want {
				t.Fatalf("parseTerminalUint32(%q, %d) = %d, want %d", tt.raw, tt.fallback, got, tt.want)
			}
		})
	}
}

func TestSelectTerminalContainerUsesFirstMatchingContainer(t *testing.T) {
	containers := []*types.ContainerInfo{
		{ContainerID: "sandbox-1", Status: terminalContainerRunning, Type: "sandbox"},
		{ContainerID: "sandbox-1-shadow", Status: terminalContainerRunning, Type: "sandbox"},
		{ContainerID: "sidecar", Status: terminalContainerRunning, Type: "helper"},
	}

	selected := selectTerminalContainer("sandbox-1", "", containers)

	if selected == nil || selected.ContainerID != "sandbox-1" {
		t.Fatalf("selected container = %#v, want sandbox-1", selected)
	}
}

func TestSelectTerminalContainerFallbackAndExplicitID(t *testing.T) {
	containers := []*types.ContainerInfo{
		{ContainerID: "paused-primary", Status: 0, Type: "sandbox"},
		{ContainerID: "helper-1", Status: terminalContainerRunning, Type: "helper"},
		{ContainerID: "helper-2", Status: terminalContainerRunning, Type: "helper"},
	}

	fallback := selectTerminalContainer("sandbox-1", "", containers)
	if fallback == nil || fallback.ContainerID != "helper-1" {
		t.Fatalf("fallback container = %#v, want helper-1", fallback)
	}

	explicit := selectTerminalContainer("sandbox-1", "helper-2", containers)
	if explicit == nil || explicit.ContainerID != "helper-2" {
		t.Fatalf("explicit container = %#v, want helper-2", explicit)
	}
}

func TestWaitTerminalBridgeDoneReturnsWhenDoneCloses(t *testing.T) {
	done := make(chan struct{})
	close(done)

	start := time.Now()
	waitTerminalBridgeDone(context.Background(), done, time.Second)
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("waitTerminalBridgeDone() took %s for closed done channel", elapsed)
	}
}

func TestWaitTerminalBridgeDoneHonorsTimeout(t *testing.T) {
	done := make(chan struct{})

	start := time.Now()
	waitTerminalBridgeDone(context.Background(), done, time.Millisecond)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waitTerminalBridgeDone() took %s, want timeout near 1ms", elapsed)
	}
}

func TestWaitTerminalBridgeGoroutinesReturnsAfterWaitGroup(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(time.Millisecond)
	}()

	start := time.Now()
	waitTerminalBridgeGoroutines(context.Background(), &wg, time.Second)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waitTerminalBridgeGoroutines() took %s", elapsed)
	}
}

func TestTerminalAuditOperatorPrefersHeaderAndFallsBackToUA(t *testing.T) {
	ctx := constants.WithUA(context.Background(), "ua-operator")

	if got := terminalAuditOperator(ctx, " header-operator "); got != "header-operator" {
		t.Fatalf("terminalAuditOperator(header) = %q, want header-operator", got)
	}
	if got := terminalAuditOperator(ctx, "\r\n"); got != "ua-operator" {
		t.Fatalf("terminalAuditOperator(fallback) = %q, want ua-operator", got)
	}
	if got := terminalAuditOperator(context.Background(), ""); got != "" {
		t.Fatalf("terminalAuditOperator(empty) = %q, want empty", got)
	}
}

func TestSanitizeTerminalAuditOperatorRemovesControlsAndTruncates(t *testing.T) {
	long := strings.Repeat("a", 140)
	got := sanitizeTerminalAuditOperator(" alice\n" + long)

	if strings.ContainsAny(got, "\r\n\t") {
		t.Fatalf("sanitizeTerminalAuditOperator() kept control characters: %q", got)
	}
	if len(got) > 128 {
		t.Fatalf("sanitizeTerminalAuditOperator() length = %d, want <= 128", len(got))
	}
}

func TestBridgeTerminalToWebsocketSendsErrorOnNonCleanRecvFailure(t *testing.T) {
	errCh := make(chan error, 1)
	done := make(chan struct{})
	recvErr := errors.New("cubelet stream reset")
	writer := &fakeTerminalWriter{}
	stream := &cubelet.TerminalStream{CubeboxMgr_TerminalClient: &fakeTerminalClient{recvErr: recvErr}}

	go bridgeTerminalToWebsocket(context.Background(), writer, stream, "session-1", errCh, done)

	select {
	case err := <-errCh:
		if !errors.Is(err, recvErr) {
			t.Fatalf("bridge error = %v, want %v", err, recvErr)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for bridge error")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for bridge done")
	}

	if len(writer.controls) != 1 {
		t.Fatalf("written controls = %#v, want one error control", writer.controls)
	}
	frame := writer.controls[0]
	if frame.Type != "error" || frame.Message != terminalConnectionLostMessage || frame.SessionID != "session-1" {
		t.Fatalf("control frame = %#v, want terminal connection lost error", frame)
	}
}
