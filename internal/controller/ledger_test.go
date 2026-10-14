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

package controller

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	checkpointv1alpha1 "github.com/cjh2625/checkpoint-operator/api/v1alpha1"
)

type failingLister struct{ client.Reader }

func (failingLister) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("forbidden")
}

var _ = Describe("Checkpoint ledger", func() {
	ctx := context.Background()

	It("should hold every CR's current and restored-from refs", func() {
		for name, st := range map[string]checkpointv1alpha1.CheckpointStatus{
			"ledger-a": {
				ContainerCheckpoints: []checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "c", Ref: "a:2"}, {ContainerName: "d", Ref: "a-d:2"}},
				RestoredFrom:         []checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "c", Ref: "a:1"}},
			},
			"ledger-b": {ContainerCheckpoints: []checkpointv1alpha1.ContainerCheckpointRef{{ContainerName: "c", Ref: "a:2"}}},
			"ledger-c": {},
		} {
			cp := &checkpointv1alpha1.Checkpoint{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Spec:       checkpointv1alpha1.CheckpointSpec{TargetPodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": name}}},
			}
			Expect(k8sClient.Create(ctx, cp)).To(Succeed())
			DeferCleanup(deleteCR, ctx, cp)
			cp.Status = st
			Expect(k8sClient.Status().Update(ctx, cp)).To(Succeed())
		}
		ledger, err := CheckpointLedger(ctx, k8sClient)
		Expect(err).NotTo(HaveOccurred())
		Expect(ledger).To(Equal(map[string]bool{"a:2": true, "a-d:2": true, "a:1": true}))
	})

	It("should return an error, not an empty ledger, when listing fails", func() {
		ledger, err := CheckpointLedger(ctx, failingLister{k8sClient})
		Expect(err).To(HaveOccurred())
		Expect(ledger).To(BeNil())
	})
})
