// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package cubebox

import (
	"github.com/tencentcloud/CubeSandbox/Cubelet/api/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/Cubelet/pkg/sandboxid"
)

func resolveSandboxIDFromList(items []*cubebox.CubeSandbox, input string) (string, error) {
	candidates := make([]string, 0, len(items))
	for _, item := range items {
		candidates = append(candidates, item.GetId())
	}
	return sandboxid.Resolve(input, candidates)
}
