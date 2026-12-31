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
	"errors"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rfclient "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/events"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/release"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

type phaseTestManager struct{ manager.Manager }

func (phaseTestManager) GetClient() client.Client                        { return nil }
func (phaseTestManager) GetAPIReader() client.Reader                     { return nil }
func (phaseTestManager) GetScheme() *runtime.Scheme                      { return nil }
func (phaseTestManager) GetEventRecorderFor(string) record.EventRecorder { return nil }

func TestCMXUpgradeWithCurrentAgentAdvancesToDPUConfig(t *testing.T) {
	opts := util.DPUOptions{DPUInstallInterface: string(provisioningv1.InstallViaRedFish)}
	r := NewDPUReconciler(phaseTestManager{}, nil, nil, nil, opts, nil, rfclient.NewProvider(nil))
	dpu := &provisioningv1.DPU{Status: provisioningv1.DPUStatus{
		DPUType:     provisioningv1.DPUTypeBlueField4CMX,
		Phase:       provisioningv1.DPUUpgrade,
		AgentStatus: &provisioningv1.AgentStatus{Version: release.DPFVersion()},
	}}

	h := r.phaseHandlerFor(t.Context(), dpu)
	if h == nil {
		t.Fatal("missing Upgrade handler for BlueField4CMX")
	}
	status, err := h(t.Context(), dpu, r.ctrlCtx)
	if err != nil {
		t.Fatal(err)
	}
	if status.Phase != provisioningv1.DPUConfig {
		t.Fatalf("phase = %q, want %q", status.Phase, provisioningv1.DPUConfig)
	}
}

// TestPhaseHandlerForDispatchesCMXToIsolatedHandlers verifies BlueField4CMX DPUs use cmxHandlers
// while BF3 and BF4 DPUs continue to use the default handlers map.
func TestPhaseHandlerForDispatchesCMXToIsolatedHandlers(t *testing.T) {
	called := ""
	defaultHandler := func(context.Context, *provisioningv1.DPU, *util.ControllerContext) (provisioningv1.DPUStatus, error) {
		called = "default"
		return provisioningv1.DPUStatus{}, nil
	}
	cmxHandler := func(context.Context, *provisioningv1.DPU, *util.ControllerContext) (provisioningv1.DPUStatus, error) {
		called = "cmx"
		return provisioningv1.DPUStatus{}, nil
	}

	reconciler := &DPUReconciler{
		handlers: map[provisioningv1.DPUPhase]PhaseHandlerFunc{
			provisioningv1.DPUUpdateFirmware: defaultHandler,
		},
		cmxHandlers: map[provisioningv1.DPUPhase]PhaseHandlerFunc{
			provisioningv1.DPUUpdateFirmware: cmxHandler,
		},
	}

	cases := []struct {
		name    string
		dpuType provisioningv1.DPUType
		want    string
	}{
		{
			name:    "BlueField3 uses default handler",
			dpuType: provisioningv1.DPUTypeBlueField3,
			want:    "default",
		},
		{
			name:    "BlueField4 uses default handler",
			dpuType: provisioningv1.DPUTypeBlueField4,
			want:    "default",
		},
		{
			name:    "BlueField4CMX uses CMX handler",
			dpuType: provisioningv1.DPUTypeBlueField4CMX,
			want:    "cmx",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called = ""
			dpu := &provisioningv1.DPU{
				Status: provisioningv1.DPUStatus{
					DPUType: tc.dpuType,
					Phase:   provisioningv1.DPUUpdateFirmware,
				},
			}
			h := reconciler.phaseHandlerFor(context.Background(), dpu)
			if h == nil {
				t.Fatalf("expected non-nil handler for %s", tc.dpuType)
			}
			if _, err := h(context.Background(), dpu, nil); err != nil {
				t.Fatalf("handler returned unexpected error: %v", err)
			}
			if called != tc.want {
				t.Fatalf("called = %q, want %q", called, tc.want)
			}
		})
	}
}

// TestReconcilePrePhaseDoesNotBlockOnImmediateMetadataFailure checks that a rejected Node patch for
// cluster.nodeLabels is reported and retried without stopping phase dispatch.
func TestReconcilePrePhaseDoesNotBlockOnImmediateMetadataFailure(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()

	scheme := runtime.NewScheme()
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "dpu-1"},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
	dpuClusterClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return errors.New("label value is invalid")
			},
		}).Build()

	dpu := &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{Name: "dpu-1", Namespace: "dpf"},
		Spec: provisioningv1.DPUSpec{
			DPUNodeName: "worker-1",
			NodeEffect:  provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
			Cluster: provisioningv1.K8sCluster{
				Name:        "cluster",
				Namespace:   "dpf",
				ClusterSpec: provisioningv1.ClusterSpec{NodeLabels: map[string]string{"key1": "bad value"}},
			},
		},
		Status: provisioningv1.DPUStatus{Phase: provisioningv1.DPUServiceReadiness},
	}
	cutil.SetDPUCondition(&dpu.Status, cutil.DPUCondition(provisioningv1.DPUCondDPUClusterReady, "", "cluster configured"))

	recorder := record.NewFakeRecorder(10)
	r := &DPUReconciler{
		ctrlCtx: &util.ControllerContext{
			Client:   fake.NewClientBuilder().WithScheme(scheme).Build(),
			Scheme:   scheme,
			Recorder: recorder,
		},
		dpuClusterNode: func(context.Context, client.Client, *provisioningv1.DPU) (*corev1.Node, client.Client, error) {
			return node.DeepCopy(), dpuClusterClient, nil
		},
	}

	requeue, err := r.reconcilePrePhase(ctx, dpu)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(requeue).To(BeTrue())
	g.Expect(recorder.Events).To(Receive(ContainSubstring(events.EventNodeMetadataApplyFailedReason)))
}
