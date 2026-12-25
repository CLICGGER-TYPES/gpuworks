package kube

import (
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube/kubeapi"
)

func TestInstancePodRendersTmpfsMountsAsMemoryEmptyDir(t *testing.T) {
	spec := runtime.WorkloadSpec{
		Name:  "gpuworks-tmpfs-test",
		Image: "registry.example/engine:1",
		Tmpfs: []runtime.TmpfsMount{
			{Target: ""},
			{Target: "   ", Options: "ro"},
			{Target: "/var/log/hylog", Options: "rw,nosuid,nodev,mode=1777"},
			{Target: "/run/secrets", Options: "ro,size=64m"},
		},
	}
	pod, err := instancePod(spec, podOptions{Namespace: "gpuworks", NodeName: "node-1"})
	if err != nil {
		t.Fatal(err)
	}
	vols := map[string]kubeapi.Volume{}
	for _, v := range pod.Spec.Volumes {
		vols[v.Name] = v
	}
	mounts := map[string]kubeapi.VolumeMount{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		mounts[m.Name] = m
	}
	if len(vols) != 2 || len(mounts) != 2 {
		t.Fatalf("empty targets were not skipped: volumes=%+v mounts=%+v", pod.Spec.Volumes, pod.Spec.Containers[0].VolumeMounts)
	}
	v0, m0 := vols["tmpfs0"], mounts["tmpfs0"]
	if v0.EmptyDir == nil || v0.EmptyDir.Medium != "Memory" || v0.EmptyDir.SizeLimit != "" || m0.MountPath != "/var/log/hylog" || m0.ReadOnly {
		t.Fatalf("tmpfs0 = vol:%+v mount:%+v", v0, m0)
	}
	v1, m1 := vols["tmpfs1"], mounts["tmpfs1"]
	wantSize := strconv.FormatInt(64<<20, 10)
	if v1.EmptyDir == nil || v1.EmptyDir.Medium != "Memory" || v1.EmptyDir.SizeLimit != wantSize || m1.MountPath != "/run/secrets" || !m1.ReadOnly {
		t.Fatalf("tmpfs1 = vol:%+v mount:%+v, want ro + size %s", v1, m1, wantSize)
	}

	// An invalid size option is rejected rather than silently ignored.
	bad := runtime.WorkloadSpec{
		Name:  "gpuworks-tmpfs-bad",
		Image: "registry.example/engine:1",
		Tmpfs: []runtime.TmpfsMount{{Target: "/run/bad", Options: "size=not-a-size"}},
	}
	if _, err := instancePod(bad, podOptions{Namespace: "gpuworks", NodeName: "node-1"}); err == nil || !strings.Contains(err.Error(), "tmpfs mount") {
		t.Fatalf("invalid size option err = %v, want tmpfs mount error", err)
	}
}
