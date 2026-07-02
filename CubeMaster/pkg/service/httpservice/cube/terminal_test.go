// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cube

import "testing"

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
