// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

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
