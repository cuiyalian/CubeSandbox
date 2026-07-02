// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import (
	"net/http"
	"testing"
)

func TestTerminalOriginAllowed(t *testing.T) {
	tests := []struct {
		name   string
		host   string
		origin string
		want   bool
	}{
		{name: "missing origin", host: "127.0.0.1:8089", want: true},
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
