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

package spiffe

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/dpuheartbeat"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilrand "k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The fake client models neither Server-Side Apply field ownership nor the DPU's status validation.
var _ = Describe("Heartbeat (envtest)", Ordered, func() {
	var (
		testEnv   *envtest.Environment
		k8sClient client.Client
		envCtx    context.Context
	)

	BeforeAll(func() {
		if os.Getenv("KUBEBUILDER_ASSETS") == "" {
			Skip("KUBEBUILDER_ASSETS not set; skipping envtest heartbeat verification")
		}
		envCtx = context.Background()
		testEnv = &envtest.Environment{
			CRDDirectoryPaths: []string{
				filepath.Join("..", "..", "..", "..", "config", "provisioning", "crd", "bases"),
			},
			ErrorIfCRDPathMissing: true,
			BinaryAssetsDirectory: filepath.Join("..", "..", "..", "..", "hack", "tools", "bin", "k8s",
				"1.32.0-"+runtime.GOOS+"-"+runtime.GOARCH),
		}
		restCfg, err := testEnv.Start()
		Expect(err).NotTo(HaveOccurred())
		Expect(restCfg).NotTo(BeNil())

		s := scheme.Scheme
		Expect(provisioningv1.AddToScheme(s)).To(Succeed())
		k8sClient, err = client.New(restCfg, client.Options{Scheme: s})
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		if testEnv != nil {
			Expect(testEnv.Stop()).To(Succeed())
		}
	})

	It("renews the lease and removes the status an older agent wrote", func() {
		name := "hb-" + utilrand.String(6)
		dpu := &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: provisioningv1.DPUSpec{
				BFB:           ptr.To("test-bfb"),
				SerialNumber:  "MT" + utilrand.String(10),
				DPUDeviceName: "hb-dev-" + utilrand.String(4),
				DPUFlavor:     "dpu-flavor",
				NodeEffect:    provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			},
		}
		Expect(k8sClient.Create(envCtx, dpu)).To(Succeed())
		// Seed a valid status: in production the provisioning controller sets phase/conditions
		// before the agent's heartbeat runs, and the CRD rejects a status patch that would leave
		// phase empty or conditions null.
		dpu.Status.Phase = provisioningv1.DPUReady
		dpu.Status.Conditions = []metav1.Condition{}
		dpu.Status.AgentStatus = &provisioningv1.AgentStatus{KubeletVersion: ptr.To("v1.32.0")}
		Expect(k8sClient.Status().Update(envCtx, dpu)).To(Succeed())
		key := client.ObjectKeyFromObject(dpu)
		cfg := Config{Client: k8sClient, DPUName: name, DPUNamespace: "default", DPUUID: string(dpu.UID)}

		By("an older agent's Server-Side Apply heartbeat")
		legacy := &unstructured.Unstructured{}
		legacy.SetGroupVersionKind(provisioningv1.GroupVersion.WithKind(provisioningv1.DPUKind))
		legacy.SetName(name)
		legacy.SetNamespace("default")
		Expect(unstructured.SetNestedMap(legacy.Object, map[string]any{
			"lastProbeTime": time.Now().UTC().Format(time.RFC3339), "lastProbeMessage": "",
		}, "status", "agentStatus", "spiffe")).To(Succeed())
		Expect(k8sClient.Status().Patch(envCtx, legacy, client.Apply,
			client.FieldOwner("dpuagent-heartbeat"), client.ForceOwnership)).To(Succeed())

		By("a failure while the lease does not exist yet")
		reported := cfg.probeOnce(envCtx, nil)
		got := &provisioningv1.DPU{}
		Expect(k8sClient.Get(envCtx, key, got)).To(Succeed())
		Expect(got.Status.AgentStatus.Spiffe.LastProbeMessage).To(HaveValue(ContainSubstring("get lease")))
		Expect(got.Status.AgentStatus.Spiffe.LastProbeTime).To(BeNil())

		By("a renewal once the provisioning controller created the lease")
		lease := &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: dpuheartbeat.LeaseName(name), Namespace: "default"},
			Spec:       coordinationv1.LeaseSpec{HolderIdentity: ptr.To(string(dpu.UID))},
		}
		Expect(k8sClient.Create(envCtx, lease)).To(Succeed())
		cfg.probeOnce(envCtx, reported)

		Expect(k8sClient.Get(envCtx, client.ObjectKeyFromObject(lease), lease)).To(Succeed())
		Expect(dpuheartbeat.Freshness(lease, time.Now(), time.Minute)).To(Equal(dpuheartbeat.Fresh))
		Expect(k8sClient.Get(envCtx, key, got)).To(Succeed())
		Expect(got.Status.AgentStatus.Spiffe).To(BeNil())
		Expect(got.Status.AgentStatus.KubeletVersion).To(HaveValue(Equal("v1.32.0")))

		By("further renewals leave the DPU alone")
		resourceVersion := got.ResourceVersion
		cfg.probeOnce(envCtx, ptr.To(""))
		Expect(k8sClient.Get(envCtx, key, got)).To(Succeed())
		Expect(got.ResourceVersion).To(Equal(resourceVersion))
	})
})
