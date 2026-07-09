// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/errorcode"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/localcache"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

func TestSetTimeoutValidationAllowsZero(t *testing.T) {
	const sandboxID = "sb-timeout-zero-validation"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID,
		HostIP:    "127.0.0.1",
	})
	defer localcache.DeleteSandboxCache(sandboxID)

	rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{
		RequestID: "req-zero",
		SandboxID: sandboxID,
		Timeout:   0,
	})

	assert.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	assert.Greater(t, rsp.EndAt, int64(0))
}

func TestSetTimeoutValidationRejectsNegative(t *testing.T) {
	// Only -1 (NeverTimeout) is accepted as a valid negative value.
	rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{
		RequestID: "req-negative",
		SandboxID: "sb-timeout-negative-validation",
		Timeout:   -2,
	})

	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), rsp.Ret.RetCode)
}

func TestSetTimeoutValidationAllowsNeverTimeout(t *testing.T) {
	const sandboxID = "sb-timeout-never-validation"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID,
		HostIP:    "127.0.0.1",
	})
	defer localcache.DeleteSandboxCache(sandboxID)

	rsp := SetTimeout(context.Background(), &types.SetTimeoutRequest{
		RequestID: "req-never",
		SandboxID: sandboxID,
		Timeout:   types.NeverTimeout,
	})

	assert.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
}

func TestRefreshValidationAllowsZero(t *testing.T) {
	const sandboxID = "sb-refresh-zero-validation"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID,
		HostIP:    "127.0.0.1",
	})
	defer localcache.DeleteSandboxCache(sandboxID)

	rsp := Refresh(context.Background(), &types.RefreshSandboxRequest{
		RequestID: "req-refresh-zero",
		SandboxID: sandboxID,
		Duration:  0,
	})

	assert.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
	assert.Greater(t, rsp.EndAt, int64(0))
}

func TestRefreshValidationAllowsNeverTimeout(t *testing.T) {
	const sandboxID = "sb-refresh-never-validation"
	localcache.SetSandboxCache(sandboxID, &localcache.SandboxCache{
		SandboxID: sandboxID,
		HostIP:    "127.0.0.1",
	})
	defer localcache.DeleteSandboxCache(sandboxID)

	rsp := Refresh(context.Background(), &types.RefreshSandboxRequest{
		RequestID: "req-refresh-never",
		SandboxID: sandboxID,
		Duration:  types.NeverTimeout,
	})

	assert.Equal(t, int(errorcode.ErrorCode_Success), rsp.Ret.RetCode)
}

func TestRefreshValidationRejectsInvalidNegative(t *testing.T) {
	rsp := Refresh(context.Background(), &types.RefreshSandboxRequest{
		RequestID: "req-refresh-negative",
		SandboxID: "sb-refresh-negative-validation",
		Duration:  -2,
	})

	assert.Equal(t, int(errorcode.ErrorCode_MasterParamsError), rsp.Ret.RetCode)
}
