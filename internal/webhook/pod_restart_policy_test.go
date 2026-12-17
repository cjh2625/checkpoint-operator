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

package webhook

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPodWarnerWarnsWhenASelectingCheckpointExists(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(
		testCheckpoint("ns", "cp-b", app),
		testCheckpoint("ns", "cp-a", map[string]string{"app": "x"}),
		testCheckpoint("ns", "other-selector", map[string]string{"app": "y"}),
		testCheckpoint("other-ns", "other-namespace", app),
	).Build()
	w := &PodRestartPolicyWarner{Client: c}

	warnings, err := w.ValidateCreate(context.Background(), testPod("ns", "web", corev1.RestartPolicyAlways, app))
	if err != nil {
		t.Fatalf("a warning-only webhook must never return an error, got %v", err)
	}
	if len(warnings) != 1 || !strings.HasPrefix(warnings[0], "Target Pod 'web' has restartPolicy Always.") ||
		!strings.Contains(warnings[0], "Set restartPolicy: Never.") || !strings.Contains(warnings[0], "Checkpoint 'cp-a', 'cp-b'") {
		t.Fatalf("warnings = %q", warnings)
	}
	if strings.Contains(warnings[0], "other-selector") || strings.Contains(warnings[0], "other-namespace") {
		t.Fatalf("only Checkpoints that select this Pod in its namespace may be named: %q", warnings)
	}
}

func TestPodWarnerStaysSilentWhenThereIsNothingToSay(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(testCheckpoint("ns", "cp", app)).Build()
	w := &PodRestartPolicyWarner{Client: c}
	owned := testPod("ns", "owned", corev1.RestartPolicyAlways, app)
	owned.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "rs", UID: "u", Controller: ptr.To(true)}}

	cases := map[string]*corev1.Pod{
		"restartPolicy Never":           testPod("ns", "p", corev1.RestartPolicyNever, app),
		"made by a controller":          owned,
		"no Checkpoint selects the Pod": testPod("ns", "p", corev1.RestartPolicyAlways, map[string]string{"app": "nobody"}),
		"another namespace":             testPod("elsewhere", "p", corev1.RestartPolicyAlways, app),
	}
	for name, pod := range cases {
		if got, err := w.ValidateCreate(context.Background(), pod); err != nil || len(got) != 0 {
			t.Errorf("%s: warnings=%q err=%v", name, got, err)
		}
	}
	if got, err := w.ValidateUpdate(context.Background(), cases["restartPolicy Never"], cases["restartPolicy Never"]); err != nil || got != nil {
		t.Errorf("update: warnings=%q err=%v", got, err)
	}
	if got, err := w.ValidateDelete(context.Background(), cases["restartPolicy Never"]); err != nil || got != nil {
		t.Errorf("delete: warnings=%q err=%v", got, err)
	}
}

func TestPodWarnerNamesGenerateNamePodsAndSurvivesErrors(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(testCheckpoint("ns", "cp", app)).Build()
	pod := testPod("ns", "", corev1.RestartPolicyOnFailure, app)
	pod.GenerateName = "job-"
	warnings, err := (&PodRestartPolicyWarner{Client: c}).ValidateCreate(context.Background(), pod)
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "Target Pod 'job-*'") {
		t.Fatalf("generateName Pod: warnings=%q err=%v", warnings, err)
	}

	// Checkpoint 목록이 실패해도 Pod 생성을 막지 않는다.
	if got, err := (&PodRestartPolicyWarner{Client: failingReader{}}).ValidateCreate(context.Background(), testPod("ns", "p", corev1.RestartPolicyAlways, app)); err != nil || len(got) != 0 {
		t.Fatalf("list failure must pass silently: warnings=%q err=%v", got, err)
	}

	// 잘못된 셀렉터를 가진 Checkpoint는 건너뛰고 나머지로 판단한다.
	bad := testCheckpoint("ns", "bad", nil)
	bad.Spec.TargetPodSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "k", Operator: "Bogus"}}
	c2 := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(bad, testCheckpoint("ns", "good", app)).Build()
	got, err := (&PodRestartPolicyWarner{Client: c2}).ValidateCreate(context.Background(), testPod("ns", "p", corev1.RestartPolicyAlways, app))
	if err != nil || len(got) != 1 || !strings.Contains(got[0], "'good'") || strings.Contains(got[0], "'bad'") {
		t.Fatalf("invalid selector: warnings=%q err=%v", got, err)
	}
}
