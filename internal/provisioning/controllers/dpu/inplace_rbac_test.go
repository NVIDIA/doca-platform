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

package dpu

import (
	"context"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestEnsureAgentRBACSkipsIdleAndDeletingDPUs checks that neither an idle DPU
// nor a DPU being deleted gets new agent permissions.
func TestEnsureAgentRBACSkipsIdleAndDeletingDPUs(t *testing.T) {
	ctx := context.Background()
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(rbacv1.AddToScheme(scheme)).To(Succeed())

	dpu := agentRBACDPU()
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &DPUReconciler{
		ctrlCtx: &util.ControllerContext{
			Client: c,
			Scheme: scheme,
		},
	}
	dpu.Status.Phase = provisioningv1.DPUReady
	dpu.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
		InProgress: ptr.To(false),
	}
	g.Expect(r.ensureAgentRBAC(ctx, dpu)).To(Succeed())

	dpu.Status.Phase = provisioningv1.DPUConfig
	dpu.DeletionTimestamp = ptr.To(metav1.Now())
	g.Expect(r.ensureAgentRBAC(ctx, dpu)).To(Succeed())
	err := c.Get(ctx, types.NamespacedName{
		Name:      "da-" + dpu.Name,
		Namespace: dpu.Namespace,
	}, &rbacv1.Role{})
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
}

// TestEnsureAgentRBACTracksFlavor checks that agent permissions follow ConfigMap
// references added or removed after Prepare BFB, with or without an in-place round.
func TestEnsureAgentRBACTracksFlavor(t *testing.T) {
	ctx := context.Background()
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(rbacv1.AddToScheme(scheme)).To(Succeed())

	for _, tc := range []struct {
		phase   provisioningv1.DPUPhase
		inPlace bool
	}{
		{
			phase: provisioningv1.DPUOSInstalling,
		},
		{
			phase: provisioningv1.DPUConfig,
		},
		{
			phase:   provisioningv1.DPUReady,
			inPlace: true,
		},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			g := NewWithT(t)
			dpu := agentRBACDPU()
			dpu.Status.Phase = tc.phase
			if tc.inPlace {
				dpu.Status.DPUReconfig = &provisioningv1.DPUReconfigStatus{
					InProgress: ptr.To(true),
					Round:      1,
				}
			}
			flavor := &provisioningv1.DPUFlavor{
				ObjectMeta: metav1.ObjectMeta{
					Name:      dpu.Spec.DPUFlavor,
					Namespace: dpu.Namespace,
				},
			}
			device := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      dpu.Spec.DPUDeviceName,
					Namespace: dpu.Namespace,
				},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu, flavor, device).Build()
			r := &DPUReconciler{
				ctrlCtx: &util.ControllerContext{
					Client: c,
					Scheme: scheme,
				},
			}
			// Prepare BFB creates the Role before the flavor references either ConfigMap.
			g.Expect(cutil.EnsureDPUAgentRole(ctx, c, dpu, device, "")).To(Succeed())
			g.Expect(configMapNames(ctx, g, c, dpu)).To(ConsistOf("dpf-ca-trust-bundle"))

			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(flavor), flavor)).To(Succeed())
			base := flavor.DeepCopy()
			flavor.Spec.ConfigFiles = []provisioningv1.ConfigFile{agentAppliedMarkerFile()}
			g.Expect(c.Patch(ctx, flavor, client.MergeFrom(base))).To(Succeed())
			g.Expect(r.ensureAgentRBAC(ctx, dpu)).To(Succeed())
			g.Expect(configMapNames(ctx, g, c, dpu)).To(ConsistOf("dpf-ca-trust-bundle", "dpf-reconfig-marker"))

			base = flavor.DeepCopy()
			flavor.Spec.ConfigFiles = nil
			flavor.Spec.DMSBlueprint = provisioningv1.DMSBlueprintSpec{
				BlueprintRef: provisioningv1.BlueprintConfigMapRef{
					Name: "spcx-blueprints-r1",
				},
				Profile: "ra22-SPX_Multiplane",
			}
			g.Expect(c.Patch(ctx, flavor, client.MergeFrom(base))).To(Succeed())
			g.Expect(r.ensureAgentRBAC(ctx, dpu)).To(Succeed())
			g.Expect(configMapNames(ctx, g, c, dpu)).To(ConsistOf("dpf-ca-trust-bundle", "spcx-blueprints-r1"))
		})
	}
}

// agentRBACDPU returns a DPU with the device and flavor references used by the agent Role tests.
func agentRBACDPU() *provisioningv1.DPU {
	return &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker1",
			Namespace: "dpf-operator-system",
			UID:       "dpu-uid",
		},
		Spec: provisioningv1.DPUSpec{
			DPUFlavor:     "passthrough",
			DPUDeviceName: "worker1-device",
		},
	}
}

// agentAppliedMarkerFile returns an agent-applied config file sourced from the
// dpf-reconfig-marker ConfigMap.
func agentAppliedMarkerFile() provisioningv1.ConfigFile {
	return provisioningv1.ConfigFile{
		Type: ptr.To(provisioningv1.ConfigFileTypeAgentApplied),
		Path: "/var/tmp/dpf-reconfig-marker",
		ContentFrom: &provisioningv1.ConfigFileContentSource{
			ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: "dpf-reconfig-marker",
				},
				Key: "marker",
			},
		},
	}
}

// configMapNames returns the ConfigMap resourceNames granted to the per-DPU
// agent Role.
func configMapNames(ctx context.Context, g *WithT, c client.Client, dpu *provisioningv1.DPU) []string {
	role := &rbacv1.Role{}
	g.Expect(c.Get(ctx, types.NamespacedName{
		Name:      "da-" + dpu.Name,
		Namespace: dpu.Namespace,
	}, role)).To(Succeed())
	var names []string
	for _, rule := range role.Rules {
		if len(rule.Resources) == 1 && rule.Resources[0] == "configmaps" {
			names = append(names, rule.ResourceNames...)
		}
	}
	return names
}
