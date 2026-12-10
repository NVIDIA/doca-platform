/*
Copyright 2026 NVIDIA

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

package e2e

import (
	"context"
	"fmt"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ValidateBMCDiagnosticsOnRequest requests a BMC diagnostics collection for one Ready DPU and
// expects it to succeed. It runs on BlueField-4 only, where a collection takes about 1.5 minutes.
func ValidateBMCDiagnosticsOnRequest(ctx context.Context, input *systemTestInput) {
	dpus := &provisioningv1.DPUList{}
	Expect(input.client.List(ctx, dpus, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
	var key client.ObjectKey
	for _, dpu := range dpus.Items {
		if dpu.Status.Phase == provisioningv1.DPUReady && dpu.Status.DPUType == provisioningv1.DPUTypeBlueField4 {
			key = client.ObjectKeyFromObject(&dpu)
			break
		}
	}
	if key.Name == "" {
		Skip("Skip BMC diagnostics test as there is no Ready BlueField-4 DPU")
	}

	By(fmt.Sprintf("Requesting a BMC diagnostics collection for DPU %s", key.Name))
	dpu := &provisioningv1.DPU{}
	Eventually(func(g Gomega) {
		g.Expect(input.client.Get(ctx, key, dpu)).To(Succeed())
		original := dpu.DeepCopy()
		if dpu.Annotations == nil {
			dpu.Annotations = map[string]string{}
		}
		dpu.Annotations[provisioningv1.AnnotationCollectBMCDiagnostics] = "true"
		g.Expect(input.client.Patch(ctx, dpu, client.MergeFrom(original))).To(Succeed())
	}).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())

	// The Job is stopped after 25 minutes, so the result is known by then.
	Eventually(func(g Gomega) {
		g.Expect(input.client.Get(ctx, key, dpu)).To(Succeed())
		g.Expect(dpu.Annotations).NotTo(HaveKey(provisioningv1.AnnotationCollectBMCDiagnostics), "the request is not accepted yet")
		cond := apimeta.FindStatusCondition(dpu.Status.Conditions, provisioningv1.DPUCondBMCDiagnostics.String())
		g.Expect(cond).NotTo(BeNil())
		if cond.Status == metav1.ConditionFalse {
			StopTrying(fmt.Sprintf("the collection failed: %s", cond.Message)).Now()
		}
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), cond.Message)
	}).WithTimeout(27 * time.Minute).WithPolling(time.Second).Should(Succeed())
	Expect(dpu.Status.BMCDiagnostics).NotTo(BeNil())
	Expect(dpu.Status.BMCDiagnostics.Trigger).To(Equal("request"))
	Expect(dpu.Status.Phase).To(Equal(provisioningv1.DPUReady), "a collection must not change the DPU's phase")
}
