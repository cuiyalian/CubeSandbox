// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

package sandbox

import (
	"testing"

	cubeboxv1 "github.com/tencentcloud/CubeSandbox/CubeMaster/api/services/cubebox/v1"
)

func TestCollectVolumeMountsFromContainersSkipsSandboxPod(t *testing.T) {
	containers := []*cubeboxv1.Container{
		{
			Type: containerTypeSandbox,
			VolumeMounts: []*cubeboxv1.VolumeMounts{{
				Name:          "ignored",
				ContainerPath: "/",
			}},
		},
		{
			Type: containerTypeContainer,
			VolumeMounts: []*cubeboxv1.VolumeMounts{{
				Name:          "hostdir-0",
				ContainerPath: "/mnt/data",
				HostPath:      "/tmp/data",
				Readonly:      true,
			}},
		},
	}

	got := collectVolumeMountsFromContainers(containers)
	if len(got) != 1 {
		t.Fatalf("collectVolumeMountsFromContainers() len=%d want 1", len(got))
	}
	if got[0].GetName() != "hostdir-0" || got[0].GetContainerPath() != "/mnt/data" {
		t.Fatalf("unexpected mount: %+v", got[0])
	}
	if got[0].GetHostPath() != "/tmp/data" || !got[0].GetReadonly() {
		t.Fatalf("unexpected host mount fields: %+v", got[0])
	}
}

func TestCollectVolumeMountsFromContainersSkipsNilContainer(t *testing.T) {
	containers := []*cubeboxv1.Container{
		nil,
		{
			Type: containerTypeContainer,
			VolumeMounts: []*cubeboxv1.VolumeMounts{{
				Name:          "hostdir-0",
				ContainerPath: "/mnt/data",
			}},
		},
	}

	got := collectVolumeMountsFromContainers(containers)
	if len(got) != 1 || got[0].GetName() != "hostdir-0" {
		t.Fatalf("collectVolumeMountsFromContainers()=%#v", got)
	}
}

func TestVolumeMountsToContainerInfoOmitsEmpty(t *testing.T) {
	if got := volumeMountsToContainerInfo(nil); got != nil {
		t.Fatalf("volumeMountsToContainerInfo(nil)=%v want nil", got)
	}
	if got := volumeMountsToContainerInfo([]*cubeboxv1.VolumeMounts{nil}); got != nil {
		t.Fatalf("volumeMountsToContainerInfo([nil])=%v want nil", got)
	}
}
