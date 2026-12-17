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

package restartpolicy

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func pod(name string, policy corev1.RestartPolicy) corev1.Pod {
	return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PodSpec{RestartPolicy: policy}}
}

func TestOffenders(t *testing.T) {
	now := metav1.Now()
	owned := pod("owned", corev1.RestartPolicyAlways)
	owned.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "rs", UID: "u", Controller: ptr.To(true)}}
	nonController := pod("owner-without-controller", corev1.RestartPolicyAlways)
	nonController.OwnerReferences = []metav1.OwnerReference{{Kind: "Foo", Name: "f", UID: "u2"}}
	terminating := pod("terminating", corev1.RestartPolicyAlways)
	terminating.DeletionTimestamp = &now
	succeeded := pod("succeeded", corev1.RestartPolicyOnFailure)
	succeeded.Status.Phase = corev1.PodSucceeded
	failed := pod("failed", corev1.RestartPolicyAlways)
	failed.Status.Phase = corev1.PodFailed

	pods := []corev1.Pod{
		pod("z-always", corev1.RestartPolicyAlways),
		pod("a-onfailure", corev1.RestartPolicyOnFailure),
		pod("never", corev1.RestartPolicyNever),
		pod("empty", ""), // API 서버 기본값은 Always
		owned, nonController, terminating, succeeded, failed,
	}
	var got []string
	for _, p := range Offenders(pods) {
		got = append(got, p.Name)
	}
	want := "a-onfailure,empty,owner-without-controller,z-always"
	if strings.Join(got, ",") != want {
		t.Fatalf("Offenders = %v, want %s", got, want)
	}
}

func TestPolicyDefaultsToAlways(t *testing.T) {
	p := pod("p", "")
	if Policy(&p) != corev1.RestartPolicyAlways {
		t.Fatalf("empty policy should read as Always, got %q", Policy(&p))
	}
}

func TestMessageText(t *testing.T) {
	want := "Target Pod 'web' has restartPolicy OnFailure. If only a container dies, the Pod keeps running and is not restored " +
		"(deleting the Pod is still restored). Set restartPolicy: Never."
	if got := Message("web", corev1.RestartPolicyOnFailure); got != want {
		t.Fatalf("Message = %q, want %q", got, want)
	}
	if got := MessageWithCheckpoints("web", corev1.RestartPolicyAlways, []string{"c1", "c2"}); !strings.HasSuffix(got, "(selected by Checkpoint 'c1', 'c2')") ||
		!strings.HasPrefix(got, "Target Pod 'web' has restartPolicy Always.") {
		t.Fatalf("MessageWithCheckpoints = %q", got)
	}
}

func TestMessagesCapAtFive(t *testing.T) {
	var offenders []corev1.Pod
	for i := 0; i < 8; i++ {
		offenders = append(offenders, pod(fmt.Sprintf("p%d", i), corev1.RestartPolicyAlways))
	}
	got := Messages(offenders)
	if len(got) != MaxListed+1 {
		t.Fatalf("want %d lines (5 pods + summary), got %d: %v", MaxListed+1, len(got), got)
	}
	if !strings.Contains(got[MaxListed], "and 3 more") {
		t.Fatalf("summary line = %q", got[MaxListed])
	}
	if got := Messages(offenders[:5]); len(got) != 5 {
		t.Fatalf("exactly 5 pods should list 5 lines, got %d", len(got))
	}
	if got := Messages(nil); len(got) != 0 {
		t.Fatalf("no offenders should give no lines, got %v", got)
	}
}
