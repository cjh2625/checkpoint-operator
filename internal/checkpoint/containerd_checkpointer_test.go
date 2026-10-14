/*
Copyright 2026 cjh2625.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package checkpoint

import (
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func running(name, id string) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, ContainerID: "containerd://" + id,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
}

// spec.containers만, kubelet이 지금 알려 주는 ID로 고른다. 끝난 init 컨테이너, 같은 Pod의 죽은 컨테이너(이전 시도·재시작),
// 같은 이름의 죽은 원본 Pod의 컨테이너는 Pod 자신의 status에 없으므로 포함하지 않는다.
func TestWorkloadContainersFromStatus(t *testing.T) {
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "fetch"}},
			Containers:     []corev1.Container{{Name: "db"}, {Name: "loader"}},
		},
		Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "fetch", ContainerID: "containerd://i1",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}},
			// spec 순서와 다르게 나열됨. "db"는 한 번 재시작해서 옛 ID는 lastState에만 있다.
			ContainerStatuses: []corev1.ContainerStatus{running("loader", "l2"), running("db", "d2")},
		},
	}
	pod.Status.ContainerStatuses[1].LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ContainerID: "containerd://d1"}
	got, err := workloadContainersFromStatus(pod)
	if err != nil {
		t.Fatal(err)
	}
	if want := []workloadContainer{{name: "db", id: "d2"}, {name: "loader", id: "l2"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// 실행 중이 아니거나 아직 보고되지 않은 컨테이너는 건너뛰지 않고 이번 시도를 실패시킨다. 컨테이너가 빠진 체크포인트로는 Pod를 복원할 수 없기 때문이다.
func TestWorkloadContainersFromStatusNotRunning(t *testing.T) {
	base := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "db"}, {Name: "loader"}}},
	}
	for name, statuses := range map[string][]corev1.ContainerStatus{
		"no status yet":  nil,
		"one missing":    {running("db", "d1")},
		"one terminated": {running("db", "d1"), {Name: "loader", ContainerID: "containerd://l1", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}},
		"one waiting":    {running("db", "d1"), {Name: "loader", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "RunContainerError"}}}},
		"no ID":          {running("db", "d1"), {Name: "loader", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
	} {
		pod := base
		pod.Status.ContainerStatuses = statuses
		if got, err := workloadContainersFromStatus(pod); err == nil {
			t.Errorf("%s: got %v, want an error", name, got)
		}
	}
}

// 주입된 kube-api-access 볼륨과 모든 컨테이너(init 컨테이너 포함)의 그 마운트를 뺀다. init 컨테이너가 지워진 볼륨을 마운트해 복원 Pod가 거부된 적이 있다.
func TestSanitizePodSpecDropsInjectedTokenEverywhere(t *testing.T) {
	token := corev1.VolumeMount{Name: "kube-api-access-abcde", MountPath: serviceAccountTokenMountPath}
	work := corev1.VolumeMount{Name: "work", MountPath: "/work"}
	spec := corev1.PodSpec{
		Volumes:        []corev1.Volume{{Name: "work"}, {Name: "kube-api-access-abcde"}},
		InitContainers: []corev1.Container{{Name: "fetch", VolumeMounts: []corev1.VolumeMount{work, token}}},
		Containers:     []corev1.Container{{Name: "train", VolumeMounts: []corev1.VolumeMount{work, token}}},
		EphemeralContainers: []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug",
			VolumeMounts: []corev1.VolumeMount{token}}}},
	}
	got := sanitizePodSpecForCheckpoint(spec)
	if got.EphemeralContainers != nil {
		t.Errorf("ephemeral containers kept: they cannot be set on Pod creation")
	}
	if len(got.Volumes) != 1 || got.Volumes[0].Name != "work" {
		t.Errorf("volumes = %v", got.Volumes)
	}
	for _, c := range append(got.InitContainers, got.Containers...) {
		if !reflect.DeepEqual(c.VolumeMounts, []corev1.VolumeMount{work}) {
			t.Errorf("%s mounts = %v", c.Name, c.VolumeMounts)
		}
	}
	if len(spec.InitContainers[0].VolumeMounts) != 2 {
		t.Errorf("the original spec was modified")
	}
}

// 다음 체크포인트 주기는 CompletedAt부터 센다. 그래서 워크로드가 재개된 뒤에만 찍어야 한다.
func TestFinishPauseStampsAfterResume(t *testing.T) {
	pauseStart := time.Now()
	var resumedAt time.Time
	var r Result
	finishPause(&r, pauseStart, func() {
		time.Sleep(50 * time.Millisecond) // 느린 재개
		resumedAt = time.Now()
	})
	if r.CompletedAt.Before(resumedAt) {
		t.Fatalf("CompletedAt %v is before resume finished %v", r.CompletedAt, resumedAt)
	}
	if got := r.CompletedAt.Sub(pauseStart); r.PauseDuration != got {
		t.Fatalf("PauseDuration %v != CompletedAt-pauseStart %v", r.PauseDuration, got)
	}
}
