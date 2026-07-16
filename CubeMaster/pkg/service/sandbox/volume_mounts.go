// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	cubeboxv1 "github.com/tencentcloud/CubeSandbox/CubeMaster/api/services/cubebox/v1"
	"github.com/tencentcloud/CubeSandbox/CubeMaster/pkg/service/sandbox/types"
)

const (
	containerTypeSandbox   = "sandbox"
	containerTypeContainer = "container"
)

// collectVolumeMountsFromContainers gathers workload container mounts, skipping
// the sandbox pod container and nil entries.
func collectVolumeMountsFromContainers(containers []*cubeboxv1.Container) []*cubeboxv1.VolumeMounts {
	if len(containers) == 0 {
		return nil
	}
	out := make([]*cubeboxv1.VolumeMounts, 0)
	for _, container := range containers {
		if container == nil || container.GetType() == containerTypeSandbox {
			continue
		}
		for _, mount := range container.GetVolumeMounts() {
			if mount == nil {
				continue
			}
			out = append(out, mount)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// volumeMountsToContainerInfo converts cubelet mounts into API-facing JSON structs.
func volumeMountsToContainerInfo(mounts []*cubeboxv1.VolumeMounts) []*types.VolumeMountInfo {
	if len(mounts) == 0 {
		return nil
	}
	out := make([]*types.VolumeMountInfo, 0, len(mounts))
	for _, mount := range mounts {
		if mount == nil {
			continue
		}
		out = append(out, &types.VolumeMountInfo{
			Name:          mount.GetName(),
			ContainerPath: mount.GetContainerPath(),
			Readonly:      mount.GetReadonly(),
			HostPath:      mount.GetHostPath(),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
