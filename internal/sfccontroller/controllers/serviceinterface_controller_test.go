/*
Copyright 2024 NVIDIA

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
	"fmt"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/internal/utils"
	dpfconditions "github.com/nvidia/doca-platform/pkg/conditions"
	"github.com/nvidia/doca-platform/pkg/ecpf"
	ecpfMock "github.com/nvidia/doca-platform/pkg/ecpf/mock"
	"github.com/nvidia/doca-platform/pkg/ovsmodel"
	"github.com/nvidia/doca-platform/pkg/ovsutils"
	testutils "github.com/nvidia/doca-platform/test/utils"

	"github.com/fluxcd/pkg/runtime/conditions"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

//nolint:goconst
var _ = Describe("service interface controller", func() {
	var (
		mockCtrl        *gomock.Controller
		cleanupObjects  []client.Object
		sir             *ServiceInterfaceReconciler
		ovsMock         *ovsutils.MockAPI
		ecpfManagerMock *ecpfMock.MockECPFManager
		ctx             = context.Background()
		ns              *corev1.Namespace
	)

	BeforeEach(func() {
		cleanupObjects = []client.Object{}
		mockCtrl = gomock.NewController(GinkgoT())
		ovsMock = ovsutils.NewMockAPI(mockCtrl)
		ecpfManagerMock = ecpfMock.NewMockECPFManager(mockCtrl)

		sir = &ServiceInterfaceReconciler{
			Client:      testClient,
			NodeName:    testNodeName,
			OVS:         ovsMock,
			ECPFManager: ecpfManagerMock,
		}

		ns = &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-ns-",
			},
		}
		Expect(testClient.Create(ctx, ns)).To(Succeed())
		// note: envtest does not support namespace deletion, we use generated name so its fine to keep
		// the namespace around for the test duration.
		// see: https://book.kubebuilder.io/reference/envtest#namespace-usage-limitation
	})

	AfterEach(func() {
		Expect(testutils.CleanupWithFinalizerRemovalAndWait(ctx, testClient, cleanupObjects...)).To(Succeed())
		mockCtrl.Finish()
	})

	peerBridge := "br-peer"
	peerPatchName := "peer-patch"
	patchIfaceSpec := dpuservicev1.ServiceInterfaceSpec{
		Node:          &testNodeName,
		InterfaceType: dpuservicev1.InterfaceTypePatch,
		Patch: &dpuservicev1.PatchDef{
			PeerBridge:    peerBridge,
			PeerPatchName: &peerPatchName,
		},
	}

	patchIfaceSpecWithPeerExternalIDs := dpuservicev1.ServiceInterfaceSpec{
		Node:          &testNodeName,
		InterfaceType: dpuservicev1.InterfaceTypePatch,
		Patch: &dpuservicev1.PatchDef{
			PeerBridge:    peerBridge,
			PeerPatchName: &peerPatchName,
			PeerExternalIDs: map[string]string{
				"custom-key":  "custom-value",
				"another-key": "another-value",
			},
		},
	}

	patchIfaceSpecWithEmptyPeerExternalIDs := dpuservicev1.ServiceInterfaceSpec{
		Node:          &testNodeName,
		InterfaceType: dpuservicev1.InterfaceTypePatch,
		Patch: &dpuservicev1.PatchDef{
			PeerBridge:      peerBridge,
			PeerPatchName:   &peerPatchName,
			PeerExternalIDs: map[string]string{},
		},
	}

	patchIfaceSpecWithReservedDPFID := dpuservicev1.ServiceInterfaceSpec{
		Node:          &testNodeName,
		InterfaceType: dpuservicev1.InterfaceTypePatch,
		Patch: &dpuservicev1.PatchDef{
			PeerBridge:    peerBridge,
			PeerPatchName: &peerPatchName,
			PeerExternalIDs: map[string]string{
				"dpf-id":     "user-provided-value",
				"custom-key": "custom-value",
			},
		},
	}

	patchIfaceSpecWithEmptyDPFID := dpuservicev1.ServiceInterfaceSpec{
		Node:          &testNodeName,
		InterfaceType: dpuservicev1.InterfaceTypePatch,
		Patch: &dpuservicev1.PatchDef{
			PeerBridge:    peerBridge,
			PeerPatchName: &peerPatchName,
			PeerExternalIDs: map[string]string{
				"dpf-id":     "",
				"custom-key": "custom-value",
			},
		},
	}

	pfIfaceSpec := dpuservicev1.ServiceInterfaceSpec{
		Node:          &testNodeName,
		InterfaceType: dpuservicev1.InterfaceTypePF,
		PF: &dpuservicev1.PF{
			ID: 1,
		},
	}

	vfIfaceSpec := dpuservicev1.ServiceInterfaceSpec{
		Node:          &testNodeName,
		InterfaceType: dpuservicev1.InterfaceTypeVF,
		VF: &dpuservicev1.VF{
			PFID: 1,
			VFID: 2,
		},
	}

	physicalIfaceSpec := dpuservicev1.ServiceInterfaceSpec{
		Node:          &testNodeName,
		InterfaceType: dpuservicev1.InterfaceTypePhysical,
		Physical: &dpuservicev1.Physical{
			InterfaceName: "eth2",
		},
	}

	vlanIfaceSpec := dpuservicev1.ServiceInterfaceSpec{
		Node:          &testNodeName,
		InterfaceType: dpuservicev1.InterfaceTypeVLAN,
		Vlan: &dpuservicev1.VLAN{
			VlanID:             1,
			ParentInterfaceRef: "eth1",
		},
	}

	serviceIfaceSpec := dpuservicev1.ServiceInterfaceSpec{
		Node:          &testNodeName,
		InterfaceType: dpuservicev1.InterfaceTypeService,
		Service: &dpuservicev1.ServiceDef{
			ServiceID:     "test-service",
			Network:       "test-network",
			InterfaceName: "test-interface",
		},
	}

	ovnIfaceSpec := dpuservicev1.ServiceInterfaceSpec{
		Node:          &testNodeName,
		InterfaceType: dpuservicev1.InterfaceTypeOVN,
		OVN:           &dpuservicev1.OVN{},
	}

	Context("add interface", func() {
		var si *dpuservicev1.ServiceInterface

		BeforeEach(func() {
			si = &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service-interface",
					Namespace: ns.Name,
				},
			}
		})

		It("should add finalizer", func() {
			si := &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service-interface",
					Namespace: ns.Name,
				},
				Spec: dpuservicev1.ServiceInterfaceSpec{
					Node:          &testNodeName,
					InterfaceType: dpuservicev1.InterfaceTypePF,
					PF: &dpuservicev1.PF{
						ID: 1,
					},
				},
			}
			Expect(testClient.Create(ctx, si)).To(Succeed())
			cleanupObjects = append(cleanupObjects, si)

			_, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: si.Namespace,
				Name:      si.Name,
			}})
			Expect(err).To(Succeed())

			Expect(testClient.Get(ctx, types.NamespacedName{
				Namespace: si.Namespace,
				Name:      si.Name,
			}, si)).To(Succeed())
			Expect(controllerutil.ContainsFinalizer(si, ServiceInterfaceFinalizer)).To(BeTrue())
		})

		DescribeTable("reconcile flow", func(spec dpuservicev1.ServiceInterfaceSpec, mocks func(), ready bool, representorPresent bool) {
			si := &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-service-interface",
					Namespace: ns.Name,
				},
				Spec: spec,
			}
			controllerutil.AddFinalizer(si, ServiceInterfaceFinalizer)
			Expect(testClient.Create(ctx, si)).To(Succeed())
			cleanupObjects = append(cleanupObjects, si)

			// init mocks
			mocks()

			req := ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: si.Namespace,
				Name:      si.Name,
			}}

			result, err := sir.Reconcile(ctx, req)
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).NotTo(BeZero())

			Expect(testClient.Get(ctx, types.NamespacedName{
				Namespace: si.Namespace,
				Name:      si.Name,
			}, si)).To(Succeed())
			Expect(conditions.IsReady(si)).To(Equal(ready))
			// RepresentorPresent is only False if the representor lookup fails. A failure in OVS does not
			// change it. None of these failures is a missing representor of a host VF.
			condition := meta.FindStatusCondition(si.Status.Conditions, string(dpuservicev1.RepresentorPresent))
			if representorPresent {
				Expect(condition).To(HaveField("Status", metav1.ConditionTrue))
			} else {
				Expect(condition).To(And(
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(dpfconditions.ReasonError)),
					HaveField("Message", representorNotCheckedMessage),
				))
			}
		},
			Entry("fail to set port external ids",
				physicalIfaceSpec,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetPortExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(errors.New("failed to set port external ids"))
				}, false, true),
			Entry("failed to add interface",
				physicalIfaceSpec,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(errors.New("failed to add port"))
				}, false, true),
			Entry("failed to get port name",
				pfIfaceSpec,
				func() {
					ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("", fmt.Errorf("failed to get port name"))
				}, false, false),
			Entry("failed to add interface after the representor was found",
				pfIfaceSpec,
				func() {
					ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("pf0hpf", nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(errors.New("failed to add port"))
				}, false, true),
			Entry("success pf interface",
				pfIfaceSpec,
				func() {
					ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("pf0hpf", nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(
						gomock.Any(),
						gomock.Any(),
						gomock.Eq(map[string]string{ovsutils.DPFIDKey: client.ObjectKeyFromObject(si).String()}),
					).Return(nil)
					ovsMock.EXPECT().SetPortExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				}, true, true),
			Entry("success vf interface",
				vfIfaceSpec,
				func() {
					ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("pf0vf2", nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(
						gomock.Any(),
						gomock.Any(),
						gomock.Eq(map[string]string{ovsutils.DPFIDKey: client.ObjectKeyFromObject(si).String()}),
					).Return(nil)
					ovsMock.EXPECT().SetPortExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				}, true, true),
			Entry("fail to set inteface external ids",
				physicalIfaceSpec,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(errors.New("failed to set external ids"))
				}, false, true),
			Entry("success patch interface",
				patchIfaceSpec,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Eq(map[string]string{ovsutils.DPFIDKey: client.ObjectKeyFromObject(si).String()})).
						Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Eq(map[string]string{"dpf-id": client.ObjectKeyFromObject(si).String()})).
						Return(nil)
				}, true, true),
			Entry("failed to add patch port",
				patchIfaceSpec,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(errors.New("failed to add patch port"))
				}, false, true),
			Entry("failed to add second port",
				patchIfaceSpec,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(errors.New("failed to add port"))
				}, false, true),
			Entry("failed to set first peer option for patch interface",
				patchIfaceSpec,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(errors.New("failed to set interface options"))
				}, false, true),
			Entry("failed to set second peer option for patch interface",
				patchIfaceSpec,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(errors.New("failed to set interface options"))
				}, false, true),
			Entry("failed to set interface external ids",
				patchIfaceSpec,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(errors.New("failed to set interface external ids"))
				}, false, true),
			Entry("success patch interface with peer external IDs",
				patchIfaceSpecWithPeerExternalIDs,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Eq(map[string]string{ovsutils.DPFIDKey: client.ObjectKeyFromObject(si).String()})).
						Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Eq(map[string]string{
						"dpf-id":      client.ObjectKeyFromObject(si).String(),
						"custom-key":  "custom-value",
						"another-key": "another-value",
					})).
						Return(nil)
				}, true, true),
			Entry("success patch interface with empty PeerExternalIDs map",
				patchIfaceSpecWithEmptyPeerExternalIDs,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Eq(map[string]string{"dpf-id": client.ObjectKeyFromObject(si).String()})).
						Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Eq(map[string]string{"dpf-id": client.ObjectKeyFromObject(si).String()})).
						Return(nil)
				},
				true, true),
			Entry("failed to set peer external ids",
				patchIfaceSpecWithPeerExternalIDs,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).
						Return(errors.New("failed to set peer external ids"))
				}, false, true),
			Entry("reject patch interface when user sets dpf-id in peer external IDs",
				patchIfaceSpecWithReservedDPFID,
				func() {},
				false, true),
			Entry("reject patch interface when user sets empty dpf-id in peer external IDs",
				patchIfaceSpecWithEmptyDPFID,
				func() {},
				false, true),
			Entry("nothing to do for vlan type interface",
				vlanIfaceSpec,
				func() {},
				true, true),
			Entry("nothing to do for service type interface",
				serviceIfaceSpec,
				func() {},
				true, true),
			Entry("success ovn interface",
				ovnIfaceSpec,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Eq(map[string]string{ovsutils.DPFIDKey: client.ObjectKeyFromObject(si).String()})).
						Return(nil)
				}, true, true),
			Entry("failed to add ovn patch port",
				ovnIfaceSpec,
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).
						Return(errors.New("failed to add ovn patch port"))
				}, false, true),
		)
	})

	Context("reconcile a VF whose representor does not exist yet", func() {
		errMissing := fmt.Errorf("%w on ECPF candidates: 0000:03:00.0", ecpf.ErrRepresentorNotFound)

		It("explains the missing host VF and reports it in RepresentorPresent", func() {
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)

			spec := *vfIfaceSpec.DeepCopy()
			si := &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{Name: "test-service-interface", Namespace: ns.Name},
				Spec:       spec,
			}
			controllerutil.AddFinalizer(si, ServiceInterfaceFinalizer)
			Expect(testClient.Create(ctx, si)).To(Succeed())
			cleanupObjects = append(cleanupObjects, si)

			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(si)}
			_, err := sir.Reconcile(ctx, req)
			Expect(err).To(Succeed())
			Expect(testClient.Get(ctx, req.NamespacedName, si)).To(Succeed())
			Expect(conditions.IsReady(si)).To(BeFalse())
			Expect(meta.FindStatusCondition(si.Status.Conditions, string(dpuservicev1.ServiceInterfaceReconciled))).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(dpfconditions.ReasonError)),
				HaveField("Message", "Error occurred: "+vfRepresentorMissingMessage(si.GetVF())),
			))
			Expect(meta.FindStatusCondition(si.Status.Conditions, string(dpuservicev1.RepresentorPresent))).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(dpfconditions.ReasonPending)),
				HaveField("Message", vfRepresentorMissingMessage(si.GetVF())),
			))
		})

		It("sets RepresentorPresent and Ready once the representor exists", func() {
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)
			spec := *vfIfaceSpec.DeepCopy()
			si := &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{Name: "test-service-interface", Namespace: ns.Name},
				Spec:       spec,
			}
			controllerutil.AddFinalizer(si, ServiceInterfaceFinalizer)
			Expect(testClient.Create(ctx, si)).To(Succeed())
			cleanupObjects = append(cleanupObjects, si)

			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(si)}
			_, err := sir.Reconcile(ctx, req)
			Expect(err).To(Succeed())
			Expect(testClient.Get(ctx, req.NamespacedName, si)).To(Succeed())

			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("pf1vf2", nil)
			ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
			ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ovsMock.EXPECT().SetPortExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			_, err = sir.Reconcile(ctx, req)
			Expect(err).To(Succeed())

			Expect(testClient.Get(ctx, req.NamespacedName, si)).To(Succeed())
			// RepresentorPresent is not part of the Ready summary, but all conditions are True here.
			Expect(conditions.IsReady(si)).To(BeTrue())
			Expect(meta.FindStatusCondition(si.Status.Conditions, string(dpuservicev1.RepresentorPresent))).To(And(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", string(dpfconditions.ReasonSuccess)),
				HaveField("Message", BeEmpty()),
			))
		})

		It("explains the missing VF for a VF of the DPU itself as well, because the controller number does not matter", func() {
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)

			spec := *vfIfaceSpec.DeepCopy()
			spec.VF.NICSelector = &dpuservicev1.NICSelectorSpec{
				Type:             dpuservicev1.NICSelectorTypeDPU,
				ControllerNumber: ptr.To[int32](0),
			}
			si := &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{Name: "test-service-interface", Namespace: ns.Name},
				Spec:       spec,
			}
			controllerutil.AddFinalizer(si, ServiceInterfaceFinalizer)
			Expect(testClient.Create(ctx, si)).To(Succeed())
			cleanupObjects = append(cleanupObjects, si)

			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(si)}
			_, err := sir.Reconcile(ctx, req)
			Expect(err).To(Succeed())
			Expect(testClient.Get(ctx, req.NamespacedName, si)).To(Succeed())
			Expect(meta.FindStatusCondition(si.Status.Conditions, string(dpuservicev1.ServiceInterfaceReconciled))).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Message", ContainSubstring("Representor (controller 0, PF 1, VF 2) does not exist yet.")),
			))
			Expect(meta.FindStatusCondition(si.Status.Conditions, string(dpuservicev1.RepresentorPresent))).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(dpfconditions.ReasonPending)),
				HaveField("Message", "Representor (controller 0, PF 1, VF 2) does not exist yet."),
			))
		})
	})

	It("reconcile non existing object - consider as deleted", func() {
		nn := types.NamespacedName{
			Namespace: "non-existing",
			Name:      "non-existing",
		}

		result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
		Expect(err).To(Succeed())
		Expect(result.RequeueAfter).To(BeZero())
	})

	Context("reconcile delete pf", func() {
		var deletedServiceInterface *dpuservicev1.ServiceInterface

		BeforeEach(func() {
			deletedServiceInterface = &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "deleted-service-interface",
					Namespace: ns.Name,
				},
				Spec: dpuservicev1.ServiceInterfaceSpec{
					Node:          &testNodeName,
					InterfaceType: dpuservicev1.InterfaceTypePF,
					PF: &dpuservicev1.PF{
						ID: 1,
					},
				},
			}

			controllerutil.AddFinalizer(deletedServiceInterface, ServiceInterfaceFinalizer)

			Expect(testClient.Create(ctx, deletedServiceInterface)).To(Succeed())
			cleanupObjects = append(cleanupObjects, deletedServiceInterface)
			Expect(testClient.Delete(ctx, deletedServiceInterface)).To(Succeed())
		})

		It("should return success", func() {

			ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("pf0hpf", nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(nil)

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should skip OVS delete when a matching non-terminating NSI entry exists", func() {
			setNameLabel := dpuservicev1.SvcDpuGroupName + "/serviceinterfaceset-name"
			setNSLabel := dpuservicev1.SvcDpuGroupName + "/serviceinterfaceset-namespace"

			si := &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "handoff-si",
					Namespace: ns.Name,
					Labels: map[string]string{
						setNameLabel: "my-set",
						setNSLabel:   ns.Name,
					},
				},
				Spec: dpuservicev1.ServiceInterfaceSpec{
					Node:          &testNodeName,
					InterfaceType: dpuservicev1.InterfaceTypePF,
					PF:            &dpuservicev1.PF{ID: 1},
				},
			}
			controllerutil.AddFinalizer(si, ServiceInterfaceFinalizer)
			Expect(testClient.Create(ctx, si)).To(Succeed())
			cleanupObjects = append(cleanupObjects, si)
			Expect(testClient.Delete(ctx, si)).To(Succeed())

			nsi := &dpuservicev1.NodeServiceInterfaces{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "handoff-nsi",
					Namespace: utils.NSIObjectsNamespace,
				},
				Spec: dpuservicev1.NodeServiceInterfacesSpec{
					Node: testNodeName,
					Type: dpuservicev1.NSITypeSFC,
					Interfaces: []dpuservicev1.InterfaceEntry{{
						Name: ns.Name + "_my-set",
						Labels: map[string]string{
							setNameLabel: "my-set",
							setNSLabel:   ns.Name,
						},
						InterfaceType: dpuservicev1.InterfaceTypePF,
						PF:            &dpuservicev1.PF{ID: 1},
					}},
				},
			}
			controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(testClient.Create(ctx, nsi)).To(Succeed())
			cleanupObjects = append(cleanupObjects, nsi)

			sir.Client = mgrClient
			Eventually(func(g Gomega) {
				cachedSI := &dpuservicev1.ServiceInterface{}
				g.Expect(mgrClient.Get(ctx, client.ObjectKeyFromObject(si), cachedSI)).To(Succeed())
				g.Expect(cachedSI.DeletionTimestamp.IsZero()).To(BeFalse())
			}).Should(Succeed())
			Eventually(func(g Gomega) {
				nsiList := &dpuservicev1.NodeServiceInterfacesList{}
				g.Expect(mgrClient.List(ctx, nsiList,
					client.InNamespace(utils.NSIObjectsNamespace),
					client.MatchingFields{utils.NSINodeFieldKey: testNodeName},
				)).To(Succeed())
				g.Expect(nsiList.Items).To(ContainElement(HaveField("Name", nsi.Name)))
			}).Should(Succeed())

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: si.Namespace,
				Name:      si.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(BeZero())

			Eventually(func(g Gomega) {
				err := testClient.Get(ctx, client.ObjectKeyFromObject(si), &dpuservicev1.ServiceInterface{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).Should(Succeed())
		})

		It("should delete OVS port when the NSI entry belongs to a different set", func() {
			setNameLabel := dpuservicev1.SvcDpuGroupName + "/serviceinterfaceset-name"
			setNSLabel := dpuservicev1.SvcDpuGroupName + "/serviceinterfaceset-namespace"

			si := &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "non-matching-handoff-si",
					Namespace: ns.Name,
					Labels: map[string]string{
						setNameLabel: "my-set",
						setNSLabel:   ns.Name,
					},
				},
				Spec: dpuservicev1.ServiceInterfaceSpec{
					Node:          &testNodeName,
					InterfaceType: dpuservicev1.InterfaceTypePF,
					PF:            &dpuservicev1.PF{ID: 1},
				},
			}
			controllerutil.AddFinalizer(si, ServiceInterfaceFinalizer)
			Expect(testClient.Create(ctx, si)).To(Succeed())
			cleanupObjects = append(cleanupObjects, si)
			Expect(testClient.Delete(ctx, si)).To(Succeed())

			nsi := &dpuservicev1.NodeServiceInterfaces{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "non-matching-handoff-nsi",
					Namespace: utils.NSIObjectsNamespace,
				},
				Spec: dpuservicev1.NodeServiceInterfacesSpec{
					Node: testNodeName,
					Type: dpuservicev1.NSITypeSFC,
					Interfaces: []dpuservicev1.InterfaceEntry{{
						Name: ns.Name + "_other-set",
						Labels: map[string]string{
							setNameLabel: "other-set",
							setNSLabel:   ns.Name,
						},
						InterfaceType: dpuservicev1.InterfaceTypePF,
						PF:            &dpuservicev1.PF{ID: 1},
					}},
				},
			}
			controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(testClient.Create(ctx, nsi)).To(Succeed())
			cleanupObjects = append(cleanupObjects, nsi)

			sir.Client = mgrClient
			Eventually(func(g Gomega) {
				cachedSI := &dpuservicev1.ServiceInterface{}
				g.Expect(mgrClient.Get(ctx, client.ObjectKeyFromObject(si), cachedSI)).To(Succeed())
				g.Expect(cachedSI.DeletionTimestamp.IsZero()).To(BeFalse())
			}).Should(Succeed())
			Eventually(func(g Gomega) {
				nsiList := &dpuservicev1.NodeServiceInterfacesList{}
				g.Expect(mgrClient.List(ctx, nsiList,
					client.InNamespace(utils.NSIObjectsNamespace),
					client.MatchingFields{utils.NSINodeFieldKey: testNodeName},
				)).To(Succeed())
				g.Expect(nsiList.Items).To(ContainElement(HaveField("Name", nsi.Name)))
			}).Should(Succeed())

			ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("pf0hpf", nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), "pf0hpf", nil).Return(nil)

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: si.Namespace,
				Name:      si.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(BeZero())

			Eventually(func(g Gomega) {
				err := testClient.Get(ctx, client.ObjectKeyFromObject(si), &dpuservicev1.ServiceInterface{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).Should(Succeed())
		})

		It("should requeue if failed to delete port", func() {
			ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("pf0hpf", nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(errors.New("failed to delete port"))

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).NotTo(BeZero())
		})

		It("should requeue if OVS lookup fails after port name resolution fails", func() {
			ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("", fmt.Errorf("failed to get port name"))
			ovsMock.EXPECT().GetIfaceWithExternalIDs(gomock.Any(), gomock.Eq(map[string]string{
				ovsutils.DPFIDKey: client.ObjectKeyFromObject(deletedServiceInterface).String(),
			})).Return(nil, errors.New("failed to query OVS"))

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).NotTo(BeZero())
		})
	})

	Context("reconcile delete vf", func() {
		var deletedServiceInterface *dpuservicev1.ServiceInterface

		BeforeEach(func() {
			deletedServiceInterface = &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "deleted-service-interface",
					Namespace: ns.Name,
				},
				Spec: dpuservicev1.ServiceInterfaceSpec{
					Node:          &testNodeName,
					InterfaceType: dpuservicev1.InterfaceTypeVF,
					VF: &dpuservicev1.VF{
						PFID: 0,
						VFID: 2,
					},
				},
			}

			controllerutil.AddFinalizer(deletedServiceInterface, ServiceInterfaceFinalizer)

			Expect(testClient.Create(ctx, deletedServiceInterface)).To(Succeed())
			cleanupObjects = append(cleanupObjects, deletedServiceInterface)
			Expect(testClient.Delete(ctx, deletedServiceInterface)).To(Succeed())
		})

		It("should return success", func() {

			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("pf0hvf2", nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), "pf0hvf2", nil).Return(nil)

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should remove the finalizer when the representor and owned OVS interface are absent", func() {
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", fmt.Errorf("failed to get port name"))
			ovsMock.EXPECT().GetIfaceWithExternalIDs(gomock.Any(), gomock.Eq(map[string]string{
				ovsutils.DPFIDKey: client.ObjectKeyFromObject(deletedServiceInterface).String(),
			})).Return(nil, ovsutils.ErrIfaceNotFound)

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should delete the owned OVS interface when the representor is absent", func() {
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", fmt.Errorf("failed to get port name"))
			ovsMock.EXPECT().GetIfaceWithExternalIDs(gomock.Any(), gomock.Eq(map[string]string{
				ovsutils.DPFIDKey: client.ObjectKeyFromObject(deletedServiceInterface).String(),
			})).Return(&ovsmodel.Interface{Name: "stale-vf-representor"}, nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), SFCBridge, "stale-vf-representor", nil).Return(nil)

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should requeue if OVS lookup fails after representor resolution fails", func() {
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", fmt.Errorf("failed to get port name"))
			ovsMock.EXPECT().GetIfaceWithExternalIDs(gomock.Any(), gomock.Eq(map[string]string{
				ovsutils.DPFIDKey: client.ObjectKeyFromObject(deletedServiceInterface).String(),
			})).Return(nil, errors.New("failed to query OVS"))

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).NotTo(BeZero())
		})
	})

	Context("delete patch port", func() {
		var deletedServiceInterface *dpuservicev1.ServiceInterface

		BeforeEach(func() {
			peerBridge := "br-peer"
			peerPatchName := "peer-patch"
			deletedServiceInterface = &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "deleted-service-interface",
					Namespace: ns.Name,
				},
				Spec: dpuservicev1.ServiceInterfaceSpec{
					Node:          &testNodeName,
					InterfaceType: dpuservicev1.InterfaceTypePatch,
					Patch: &dpuservicev1.PatchDef{
						PeerBridge:    peerBridge,
						PeerPatchName: &peerPatchName,
					},
				},
			}

			controllerutil.AddFinalizer(deletedServiceInterface, ServiceInterfaceFinalizer)

			Expect(testClient.Create(ctx, deletedServiceInterface)).To(Succeed())
			cleanupObjects = append(cleanupObjects, deletedServiceInterface)
			Expect(testClient.Delete(ctx, deletedServiceInterface)).To(Succeed())
		})

		It("should return success", func() {
			// delete patch port between bridges
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(nil)

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should requeue if failed to delete patch port", func() {
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(errors.New("failed to delete patch port"))

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).NotTo(BeZero())
		})

		It("should requeue if failed to delete peer patch port", func() {
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(errors.New("failed to delete peer patch port"))

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).NotTo(BeZero())
		})

		It("should delete SI patch ports when a matching NSI entry exists", func() {
			setNameLabel := dpuservicev1.SvcDpuGroupName + "/serviceinterfaceset-name"
			setNSLabel := dpuservicev1.SvcDpuGroupName + "/serviceinterfaceset-namespace"
			peerBridge := "br-peer"

			si := &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "handoff-hashed-patch-si",
					Namespace: ns.Name,
					Labels: map[string]string{
						setNameLabel: "my-set",
						setNSLabel:   ns.Name,
					},
				},
				Spec: dpuservicev1.ServiceInterfaceSpec{
					Node:          &testNodeName,
					InterfaceType: dpuservicev1.InterfaceTypePatch,
					Patch: &dpuservicev1.PatchDef{
						PeerBridge: peerBridge,
					},
				},
			}
			controllerutil.AddFinalizer(si, ServiceInterfaceFinalizer)
			Expect(testClient.Create(ctx, si)).To(Succeed())
			cleanupObjects = append(cleanupObjects, si)
			Expect(testClient.Delete(ctx, si)).To(Succeed())

			nsi := &dpuservicev1.NodeServiceInterfaces{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "handoff-hashed-patch-nsi",
					Namespace: utils.NSIObjectsNamespace,
				},
				Spec: dpuservicev1.NodeServiceInterfacesSpec{
					Node: testNodeName,
					Type: dpuservicev1.NSITypeSFC,
					Interfaces: []dpuservicev1.InterfaceEntry{{
						Name: ns.Name + "_my-set",
						Labels: map[string]string{
							setNameLabel: "my-set",
							setNSLabel:   ns.Name,
						},
						InterfaceType: dpuservicev1.InterfaceTypePatch,
						Patch: &dpuservicev1.PatchDef{
							PeerBridge: peerBridge,
						},
					}},
				},
			}
			controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(testClient.Create(ctx, nsi)).To(Succeed())
			cleanupObjects = append(cleanupObjects, nsi)

			sir.Client = mgrClient
			// Wait for the cache to observe deletion before reconciling the SI.
			Eventually(func(g Gomega) {
				cachedSI := &dpuservicev1.ServiceInterface{}
				g.Expect(mgrClient.Get(ctx, client.ObjectKeyFromObject(si), cachedSI)).To(Succeed())
				g.Expect(cachedSI.DeletionTimestamp.IsZero()).To(BeFalse())
			}).Should(Succeed())
			Eventually(func(g Gomega) {
				nsiList := &dpuservicev1.NodeServiceInterfacesList{}
				g.Expect(mgrClient.List(ctx, nsiList,
					client.InNamespace(utils.NSIObjectsNamespace),
					client.MatchingFields{utils.NSINodeFieldKey: testNodeName},
				)).To(Succeed())
				g.Expect(nsiList.Items).To(ContainElement(HaveField("Name", nsi.Name)))
			}).Should(Succeed())

			siKey := types.NamespacedName{Namespace: si.Namespace, Name: si.Name}
			patchPort, peerPatchPort := getPatchPortNames(si, siKey.String(), peerBridge)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), SFCBridge, patchPort, nil).Return(nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), peerBridge, peerPatchPort, nil).Return(nil)

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: siKey})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(BeZero())

			Eventually(func(g Gomega) {
				err := testClient.Get(ctx, client.ObjectKeyFromObject(si), &dpuservicev1.ServiceInterface{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}).Should(Succeed())
		})
	})

	Context("reconcile delete ovn", func() {
		var deletedServiceInterface *dpuservicev1.ServiceInterface

		BeforeEach(func() {
			deletedServiceInterface = &dpuservicev1.ServiceInterface{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "deleted-service-interface",
					Namespace: ns.Name,
				},
				Spec: dpuservicev1.ServiceInterfaceSpec{
					Node:          &testNodeName,
					InterfaceType: dpuservicev1.InterfaceTypeOVN,
					OVN:           &dpuservicev1.OVN{},
				},
			}

			controllerutil.AddFinalizer(deletedServiceInterface, ServiceInterfaceFinalizer)

			Expect(testClient.Create(ctx, deletedServiceInterface)).To(Succeed())
			cleanupObjects = append(cleanupObjects, deletedServiceInterface)
			Expect(testClient.Delete(ctx, deletedServiceInterface)).To(Succeed())
		})

		It("should return success", func() {
			// delete ovn patch port between bridges
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(nil)

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should requeue if failed to delete ovn patch port", func() {
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(errors.New("failed to delete ovn patch port"))

			result, err := sir.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Namespace: deletedServiceInterface.Namespace,
				Name:      deletedServiceInterface.Name,
			}})
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).NotTo(BeZero())
		})
	})
})
