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
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := checkpointv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func testPod(ns, name string, policy corev1.RestartPolicy, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: labels},
		Spec:       corev1.PodSpec{RestartPolicy: policy},
	}
}

func testCheckpoint(ns, name string, selector map[string]string) *checkpointv1alpha1.Checkpoint {
	return &checkpointv1alpha1.Checkpoint{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       checkpointv1alpha1.CheckpointSpec{TargetPodSelector: metav1.LabelSelector{MatchLabels: selector}},
	}
}

var app = map[string]string{"app": "x"}

func TestCheckpointWarnerWarnsForEachOffenderAndNeverRejects(t *testing.T) {
	now := metav1.Now()
	terminating := testPod("ns", "terminating", corev1.RestartPolicyAlways, app)
	terminating.DeletionTimestamp = &now
	terminating.Finalizers = []string{"x/y"}
	finished := testPod("ns", "finished", corev1.RestartPolicyOnFailure, app)
	finished.Status.Phase = corev1.PodSucceeded
	owned := testPod("ns", "owned", corev1.RestartPolicyAlways, app)
	owned.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "rs", UID: "u", Controller: ptr.To(true)}}

	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(
		testPod("ns", "b-always", corev1.RestartPolicyAlways, app),
		testPod("ns", "a-onfailure", corev1.RestartPolicyOnFailure, app),
		testPod("ns", "never", corev1.RestartPolicyNever, app),
		testPod("ns", "other-label", corev1.RestartPolicyAlways, map[string]string{"app": "y"}),
		testPod("other-ns", "other-namespace", corev1.RestartPolicyAlways, app),
		terminating, finished, owned,
	).Build()
	w := &CheckpointRestartPolicyWarner{Client: c}

	cp := testCheckpoint("ns", "cp", app)
	warnings, err := w.ValidateCreate(context.Background(), cp)
	if err != nil {
		t.Fatalf("a warning-only webhook must never return an error, got %v", err)
	}
	if len(warnings) != 2 || !strings.Contains(warnings[0], "'a-onfailure' has restartPolicy OnFailure") ||
		!strings.Contains(warnings[1], "'b-always' has restartPolicy Always") {
		t.Fatalf("warnings = %q", warnings)
	}
	if !strings.HasSuffix(warnings[0], "Set restartPolicy: Never.") {
		t.Fatalf("warning text should end with the fix, got %q", warnings[0])
	}

	// 수정에도 같은 경고, 삭제 중인 CR의 갱신과 삭제에는 없음.
	if got, err := w.ValidateUpdate(context.Background(), cp, cp); err != nil || len(got) != 2 {
		t.Fatalf("update: warnings=%q err=%v", got, err)
	}
	deleting := cp.DeepCopy()
	deleting.DeletionTimestamp = &now
	if got, err := w.ValidateUpdate(context.Background(), cp, deleting); err != nil || len(got) != 0 {
		t.Fatalf("update of a deleting CR should not warn: warnings=%q err=%v", got, err)
	}
	if got, err := w.ValidateDelete(context.Background(), cp); err != nil || got != nil {
		t.Fatalf("delete: warnings=%q err=%v", got, err)
	}
}

func TestCheckpointWarnerCapsAtFiveAndSummarizes(t *testing.T) {
	b := fake.NewClientBuilder().WithScheme(testScheme(t))
	for i := 0; i < 8; i++ {
		b = b.WithObjects(testPod("ns", fmt.Sprintf("p%d", i), corev1.RestartPolicyAlways, app))
	}
	warnings, err := (&CheckpointRestartPolicyWarner{Client: b.Build()}).ValidateCreate(context.Background(), testCheckpoint("ns", "cp", app))
	if err != nil || len(warnings) != 6 {
		t.Fatalf("want 5 pods + 1 summary line, got %d (err %v): %q", len(warnings), err, warnings)
	}
	if !strings.Contains(warnings[5], "and 3 more") {
		t.Fatalf("summary line = %q", warnings[5])
	}
}

func TestCheckpointWarnerNoWarningWhenAllNeverOrNoPods(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(testPod("ns", "p", corev1.RestartPolicyNever, app)).Build()
	w := &CheckpointRestartPolicyWarner{Client: c}
	if got, err := w.ValidateCreate(context.Background(), testCheckpoint("ns", "cp", app)); err != nil || len(got) != 0 {
		t.Fatalf("Never-only: warnings=%q err=%v", got, err)
	}
	if got, err := w.ValidateCreate(context.Background(), testCheckpoint("ns", "cp", map[string]string{"app": "nothing"})); err != nil || len(got) != 0 {
		t.Fatalf("no matching Pod: warnings=%q err=%v", got, err)
	}
}

type failingReader struct{ client.Reader }

func (failingReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("cache not ready")
}

func TestCheckpointWarnerPassesSilentlyOnErrors(t *testing.T) {
	w := &CheckpointRestartPolicyWarner{Client: failingReader{}}
	if got, err := w.ValidateCreate(context.Background(), testCheckpoint("ns", "cp", app)); err != nil || len(got) != 0 {
		t.Fatalf("list failure must not reject or warn: warnings=%q err=%v", got, err)
	}
	// 잘못된 셀렉터(연산자 오류)도 통과.
	bad := testCheckpoint("ns", "cp", nil)
	bad.Spec.TargetPodSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "k", Operator: "Bogus"}}
	c := fake.NewClientBuilder().WithScheme(testScheme(t)).Build()
	if got, err := (&CheckpointRestartPolicyWarner{Client: c}).ValidateCreate(context.Background(), bad); err != nil || len(got) != 0 {
		t.Fatalf("invalid selector must not reject or warn: warnings=%q err=%v", got, err)
	}
}
