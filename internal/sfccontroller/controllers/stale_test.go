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
	"math"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/pkg/ecpf"
	ecpfMock "github.com/nvidia/doca-platform/pkg/ecpf/mock"
	"github.com/nvidia/doca-platform/pkg/ovsmodel"
	"github.com/nvidia/doca-platform/pkg/ovsutils"
	testutils "github.com/nvidia/doca-platform/test/utils"

	"antrea.io/antrea/pkg/ovs/openflow"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	gomock "go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

//nolint:goconst
var _ = Describe("stale flows cleanup", func() {
	var (
		ctrl           *gomock.Controller
		sor            *StaleObjectRemover
		ofb            *MockBridge
		zero           uint64
		testNS         *corev1.Namespace
		cleanupObjects []client.Object
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		ofb = NewMockBridge(ctrl)
		sor = NewStaleObjectRemover(0, testClient, testNodeName, ofb, nil, nil)
		cleanupObjects = []client.Object{}

		// create test namespace
		testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-ns-"}}
		Expect(testClient.Create(ctx, testNS)).To(Succeed())
		// note: envtest does not support namespace deletion, we use generated name so its fine to keep
		// the namespace around for the test duration.
		// see: https://book.kubebuilder.io/reference/envtest#namespace-usage-limitation
	})

	AfterEach(func() {
		Expect(testutils.CleanupAndWait(ctx, testClient, cleanupObjects...)).To(Succeed())
		ctrl.Finish()
	})

	It("no flows", func() {
		ofb.EXPECT().DumpFlows(zero, zero).Return(map[uint64]*openflow.FlowStates{}, nil).Times(1)
		Expect(sor.removeStaleFlows(ctx)).To(Succeed())
	})

	It("stale flow", func() {
		ofb.EXPECT().DumpFlows(zero, zero).Return(map[uint64]*openflow.FlowStates{100: {}}, nil).Times(1)
		ofb.EXPECT().DeleteFlowsByCookie(uint64(100), uint64(math.MaxUint64)).Return(nil).Times(1)
		Expect(sor.removeStaleFlows(ctx)).To(Succeed())
	})

	It("delete only stale", func() {
		serviceChainNamespacedName := testNS.Name + "/" + "dpu-service-chain"
		ofb.EXPECT().DumpFlows(zero, zero).
			Return(map[uint64]*openflow.FlowStates{100: {}, hash(serviceChainNamespacedName): {}}, nil).Times(1)
		ofb.EXPECT().DeleteFlowsByCookie(uint64(100), uint64(math.MaxUint64)).Return(nil).Times(1)

		testServiceChain := &dpuservicev1.ServiceChain{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpu-service-chain",
				Namespace: testNS.Name,
			},
			// spec is not relevant for the test
			Spec: dpuservicev1.ServiceChainSpec{
				Switches: []dpuservicev1.Switch{
					{
						Ports: []dpuservicev1.Port{
							{
								ServiceInterface: dpuservicev1.ServiceIfc{
									MatchLabels: map[string]string{"p1": "srv1"},
								},
							},
						},
					},
				},
			},
		}
		Expect(testClient.Create(ctx, testServiceChain)).To(Succeed())
		cleanupObjects = append(cleanupObjects, testServiceChain)

		Expect(sor.removeStaleFlows(ctx)).To(Succeed())
	})

	It("failed to dump flows", func() {
		ofb.EXPECT().DumpFlows(gomock.Any(), gomock.Any()).Return(nil, fmt.Errorf("error")).Times(1)
		Expect(sor.removeStaleFlows(ctx)).ShouldNot(Succeed())
	})

	It("failed to remove flows", func() {
		ofb.EXPECT().DumpFlows(zero, zero).Return(map[uint64]*openflow.FlowStates{100: {}}, nil).Times(1)
		ofb.EXPECT().DeleteFlowsByCookie(gomock.Any(), gomock.Any()).Return(fmt.Errorf("error")).Times(1)
		Expect(sor.removeStaleFlows(ctx)).ShouldNot(Succeed())
	})

})

//nolint:goconst
var _ = Describe("stale ports cleanup", func() {
	var (
		ctrl                  *gomock.Controller
		ovsMock               *ovsutils.MockAPI
		ECPFManagerMock       *ecpfMock.MockECPFManager
		ovsConditionalAPIMock *ovsutils.MockConditionalAPI
		sor                   *StaleObjectRemover
		testNS                *corev1.Namespace
		cleanupObjects        []client.Object
	)

	BeforeEach(func() {
		ctrl = gomock.NewController(GinkgoT())
		ovsMock = ovsutils.NewMockAPI(ctrl)
		ovsConditionalAPIMock = ovsutils.NewMockConditionalAPI(ctrl)
		ECPFManagerMock = ecpfMock.NewMockECPFManager(ctrl)

		sor = NewStaleObjectRemover(0, mgrClient, testNodeName, nil, ovsMock, ECPFManagerMock)
		cleanupObjects = []client.Object{}

		// create test namespace
		testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "test-ns-"}}
		Expect(testClient.Create(ctx, testNS)).To(Succeed())
		// note: envtest does not support namespace deletion, we use generated name so its fine to keep
		// the namespace around for the test duration.
		// see: https://book.kubebuilder.io/reference/envtest#namespace-usage-limitation
	})

	AfterEach(func() {
		Expect(testutils.CleanupAndWait(ctx, testClient, cleanupObjects...)).To(Succeed())
		ctrl.Finish()
	})

	It("failed to get bridge from ovs", func() {
		ovsMock.EXPECT().Get(gomock.Any(), gomock.Any()).Return(fmt.Errorf("error getting ovs bridge")).Times(1)
		Expect(sor.removeStalePorts(ctx)).ShouldNot(Succeed())
	})

	It("failed to get port from ovs", func() {
		ovsMock.EXPECT().Get(gomock.Any(), gomock.Any()).DoAndReturn(
			func(ctx context.Context, bridge *ovsmodel.Bridge) error {
				bridge.Ports = []string{"1"}
				return nil
			},
		).Times(1)

		ovsConditionalAPIMock.EXPECT().List(gomock.Any(), gomock.Any()).Return(fmt.Errorf("failed getting list of ports")).Times(1)
		ovsMock.EXPECT().WhereAll(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ovsConditionalAPIMock).Times(1)

		Expect(sor.removeStalePorts(ctx)).ShouldNot(Succeed())
	})

	It("remove stale port, no service interface", func() {
		ovsMock.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(&ovsmodel.Bridge{})).DoAndReturn(
			func(ctx context.Context, bridge *ovsmodel.Bridge) error {
				bridge.Ports = []string{"1"}
				return nil
			},
		).Times(1)

		ovsConditionalAPIMock.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, ports *[]ovsmodel.Port) error {
				*ports = []ovsmodel.Port{
					{
						Name: "some-port",
					},
				}
				return nil
			},
		).Times(1)
		ovsMock.EXPECT().WhereAll(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ovsConditionalAPIMock).Times(1)

		ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(nil).Times(1)

		Expect(sor.removeStalePorts(ctx)).To(Succeed())
	})

	It("failed to delete port", func() {
		ovsMock.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(&ovsmodel.Bridge{})).DoAndReturn(
			func(ctx context.Context, bridge *ovsmodel.Bridge) error {
				bridge.Ports = []string{"1"}
				return nil
			},
		).Times(1)

		ovsConditionalAPIMock.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, ports *[]ovsmodel.Port) error {
				*ports = []ovsmodel.Port{
					{
						Name: "some-port",
					},
				}
				return nil
			},
		).Times(1)
		ovsMock.EXPECT().WhereAll(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ovsConditionalAPIMock).Times(1)

		ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), gomock.Any(), nil).Return(fmt.Errorf("failed to delete port"))

		Expect(sor.removeStalePorts(ctx)).NotTo(Succeed())
	})

	It("fails if failed to figure out port name", func() {
		// mock calls
		ovsMock.EXPECT().Get(gomock.Any(), gomock.Any()).Return(nil).Times(1)
		ECPFManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", fmt.Errorf("failed to figure out port name")).Times(1)

		si := getTestVFServiceInterface("dpu-service-interface", testNS.Name, testNodeName, 3, nil, nil)
		Expect(testClient.Create(ctx, si)).To(Succeed())
		cleanupObjects = append(cleanupObjects, si)
		Eventually(func() error {
			return mgrClient.Get(ctx, client.ObjectKeyFromObject(si), &dpuservicev1.ServiceInterface{})
		}).Should(Succeed())

		Expect(sor.removeStalePorts(ctx)).NotTo(Succeed())
	})

	It("remove only stale ports", func() {
		serviceInterface := &dpuservicev1.ServiceInterface{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpu-service-interface",
				Namespace: testNS.Name,
			},
			Spec: dpuservicev1.ServiceInterfaceSpec{
				Node:          &testNodeName,
				InterfaceType: "vf",
				VF: &dpuservicev1.VF{
					PFID: 0,
					VFID: 3,
				},
			},
		}
		Expect(testClient.Create(ctx, serviceInterface)).To(Succeed())
		cleanupObjects = append(cleanupObjects, serviceInterface)
		Eventually(func() error {
			return mgrClient.Get(ctx, client.ObjectKeyFromObject(serviceInterface), &dpuservicev1.ServiceInterface{})
		}).Should(Succeed())

		ovsMock.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(&ovsmodel.Bridge{})).DoAndReturn(
			func(ctx context.Context, bridge *ovsmodel.Bridge) error {
				bridge.Ports = []string{"1", "2"}
				return nil
			},
		).Times(1)

		ovsConditionalAPIMock.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, ports *[]ovsmodel.Port) error {
				*ports = []ovsmodel.Port{
					{Name: "some-port"},
				}
				return nil
			},
		).Times(1)
		ovsMock.EXPECT().WhereAll(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ovsConditionalAPIMock).Times(1)

		ovsConditionalAPIMock.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, ports *[]ovsmodel.Port) error {
				*ports = []ovsmodel.Port{
					{Name: "pf0vf3"},
				}
				return nil
			},
		).Times(1)
		ovsMock.EXPECT().WhereAll(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ovsConditionalAPIMock).Times(1)
		ovsMock.EXPECT().DelPortByName(gomock.Any(), SFCBridge, "some-port", nil).Return(nil).Times(1)
		ECPFManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("pf0vf3", nil).Times(1)

		Expect(sor.removeStalePorts(ctx)).To(Succeed())
	})

	It("does not remove a port backing a live NSI-mode VF entry", func() {
		nsi := &dpuservicev1.NodeServiceInterfaces{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nsi", Namespace: utils.NSIObjectsNamespace},
			Spec: dpuservicev1.NodeServiceInterfacesSpec{
				Node: testNodeName,
				Type: dpuservicev1.NSITypeSFC,
				Interfaces: []dpuservicev1.InterfaceEntry{{
					Name:          "nsi-entry-stale-test",
					InterfaceType: dpuservicev1.InterfaceTypeVF,
					VF:            &dpuservicev1.VF{PFID: 0, VFID: 3},
				}},
			},
		}
		Expect(testClient.Create(ctx, nsi)).To(Succeed())
		cleanupObjects = append(cleanupObjects, nsi)
		Eventually(func() error {
			return mgrClient.Get(ctx, client.ObjectKeyFromObject(nsi), &dpuservicev1.NodeServiceInterfaces{})
		}).Should(Succeed())

		ovsMock.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(&ovsmodel.Bridge{})).DoAndReturn(
			func(ctx context.Context, bridge *ovsmodel.Bridge) error {
				bridge.Ports = []string{"1", "2"}
				return nil
			},
		).Times(1)

		ovsConditionalAPIMock.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, ports *[]ovsmodel.Port) error {
				*ports = []ovsmodel.Port{{Name: "some-port"}}
				return nil
			},
		).Times(1)
		ovsMock.EXPECT().WhereAll(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ovsConditionalAPIMock).Times(1)

		// This port backs the NSI VF entry and must survive; only "some-port" may hit DelPortByName below.
		ovsConditionalAPIMock.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, ports *[]ovsmodel.Port) error {
				*ports = []ovsmodel.Port{{Name: "pf0vf3"}}
				return nil
			},
		).Times(1)
		ovsMock.EXPECT().WhereAll(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ovsConditionalAPIMock).Times(1)
		ovsMock.EXPECT().DelPortByName(gomock.Any(), SFCBridge, "some-port", nil).Return(nil).Times(1)
		ECPFManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("pf0vf3", nil).Times(1)

		Expect(sor.removeStalePorts(ctx)).To(Succeed())
	})

	It("does not remove a port backing a Terminating NSI entry", func() {
		nsi := &dpuservicev1.NodeServiceInterfaces{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nsi-terminating", Namespace: utils.NSIObjectsNamespace},
			Spec: dpuservicev1.NodeServiceInterfacesSpec{
				Node: testNodeName,
				Type: dpuservicev1.NSITypeSFC,
				Interfaces: []dpuservicev1.InterfaceEntry{{
					Name:          "nsi-entry-terminating",
					Terminating:   true,
					InterfaceType: dpuservicev1.InterfaceTypeVF,
					VF:            &dpuservicev1.VF{PFID: 0, VFID: 3},
				}},
			},
		}
		Expect(testClient.Create(ctx, nsi)).To(Succeed())
		cleanupObjects = append(cleanupObjects, nsi)
		Eventually(func() error {
			return mgrClient.Get(ctx, client.ObjectKeyFromObject(nsi), &dpuservicev1.NodeServiceInterfaces{})
		}).Should(Succeed())

		ovsMock.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(&ovsmodel.Bridge{})).DoAndReturn(
			func(ctx context.Context, bridge *ovsmodel.Bridge) error {
				bridge.Ports = []string{"1"}
				return nil
			},
		).Times(1)

		ovsConditionalAPIMock.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, ports *[]ovsmodel.Port) error {
				*ports = []ovsmodel.Port{{Name: "pf0vf3"}}
				return nil
			},
		).Times(1)
		ovsMock.EXPECT().WhereAll(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ovsConditionalAPIMock).Times(1)
		// The terminating entry's port is protected; NodeServiceInterfacesReconciler owns its teardown, so DelPortByName must not fire.
		ECPFManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("pf0vf3", nil).Times(1)

		Expect(sor.removeStalePorts(ctx)).To(Succeed())
	})

	It("removes stale ports although the representor of a tolerated host VF NSI entry does not exist", func() {
		nsi := &dpuservicev1.NodeServiceInterfaces{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nsi-tolerate", Namespace: utils.NSIObjectsNamespace},
			Spec: dpuservicev1.NodeServiceInterfacesSpec{
				Node: testNodeName,
				Type: dpuservicev1.NSITypeSFC,
				Interfaces: []dpuservicev1.InterfaceEntry{{
					Name:          "nsi-entry-tolerate",
					InterfaceType: dpuservicev1.InterfaceTypeVF,
					VF:            &dpuservicev1.VF{PFID: 0, VFID: 3, MissingRepresentorPolicy: dpuservicev1.MissingRepresentorPolicyTolerate},
				}},
			},
		}
		Expect(testClient.Create(ctx, nsi)).To(Succeed())
		cleanupObjects = append(cleanupObjects, nsi)
		Eventually(func() error {
			return mgrClient.Get(ctx, client.ObjectKeyFromObject(nsi), &dpuservicev1.NodeServiceInterfaces{})
		}).Should(Succeed())

		ovsMock.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(&ovsmodel.Bridge{})).DoAndReturn(
			func(ctx context.Context, bridge *ovsmodel.Bridge) error {
				bridge.Ports = []string{"1"}
				return nil
			},
		).Times(1)

		ovsConditionalAPIMock.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, ports *[]ovsmodel.Port) error {
				*ports = []ovsmodel.Port{{Name: "some-port"}}
				return nil
			},
		).Times(1)
		ovsMock.EXPECT().WhereAll(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ovsConditionalAPIMock).Times(1)
		ECPFManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", fmt.Errorf("%w on ECPF candidates: 0000:03:00.0", ecpf.ErrRepresentorNotFound)).Times(1)
		// The entry has no port yet, so only "some-port" is stale.
		ovsMock.EXPECT().DelPortByName(gomock.Any(), SFCBridge, "some-port", nil).Return(nil).Times(1)
		Expect(sor.removeStalePorts(ctx)).To(Succeed())
	})

	It("fails if the representor of a host VF NSI entry does not exist and the policy is Fail", func() {
		nsi := &dpuservicev1.NodeServiceInterfaces{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nsi-fail", Namespace: utils.NSIObjectsNamespace},
			Spec: dpuservicev1.NodeServiceInterfacesSpec{
				Node: testNodeName,
				Type: dpuservicev1.NSITypeSFC,
				Interfaces: []dpuservicev1.InterfaceEntry{{
					Name:          "nsi-entry-fail",
					InterfaceType: dpuservicev1.InterfaceTypeVF,
					VF:            &dpuservicev1.VF{PFID: 0, VFID: 3, MissingRepresentorPolicy: dpuservicev1.MissingRepresentorPolicyFail},
				}},
			},
		}
		Expect(testClient.Create(ctx, nsi)).To(Succeed())
		cleanupObjects = append(cleanupObjects, nsi)
		Eventually(func() error {
			return mgrClient.Get(ctx, client.ObjectKeyFromObject(nsi), &dpuservicev1.NodeServiceInterfaces{})
		}).Should(Succeed())

		ovsMock.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(&ovsmodel.Bridge{})).DoAndReturn(
			func(ctx context.Context, bridge *ovsmodel.Bridge) error {
				bridge.Ports = []string{"1"}
				return nil
			},
		).Times(1)

		ovsConditionalAPIMock.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, ports *[]ovsmodel.Port) error {
				*ports = []ovsmodel.Port{{Name: "some-port"}}
				return nil
			},
		).Times(1)
		ovsMock.EXPECT().WhereAll(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ovsConditionalAPIMock).Times(1)
		ECPFManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", fmt.Errorf("%w on ECPF candidates: 0000:03:00.0", ecpf.ErrRepresentorNotFound)).Times(1)
		// No port is removed, because the port of the entry is not known.
		Expect(sor.removeStalePorts(ctx)).NotTo(Succeed())
	})

	It("fails if the lookup of the representor of a tolerated host VF NSI entry fails for another reason", func() {
		nsi := &dpuservicev1.NodeServiceInterfaces{
			ObjectMeta: metav1.ObjectMeta{Name: "test-nsi-tolerate-lookup-error", Namespace: utils.NSIObjectsNamespace},
			Spec: dpuservicev1.NodeServiceInterfacesSpec{
				Node: testNodeName,
				Type: dpuservicev1.NSITypeSFC,
				Interfaces: []dpuservicev1.InterfaceEntry{{
					Name:          "nsi-entry-tolerate-lookup-error",
					InterfaceType: dpuservicev1.InterfaceTypeVF,
					VF:            &dpuservicev1.VF{PFID: 0, VFID: 3, MissingRepresentorPolicy: dpuservicev1.MissingRepresentorPolicyTolerate},
				}},
			},
		}
		Expect(testClient.Create(ctx, nsi)).To(Succeed())
		cleanupObjects = append(cleanupObjects, nsi)
		Eventually(func() error {
			return mgrClient.Get(ctx, client.ObjectKeyFromObject(nsi), &dpuservicev1.NodeServiceInterfaces{})
		}).Should(Succeed())

		ovsMock.EXPECT().Get(gomock.Any(), gomock.AssignableToTypeOf(&ovsmodel.Bridge{})).DoAndReturn(
			func(ctx context.Context, bridge *ovsmodel.Bridge) error {
				bridge.Ports = []string{"1"}
				return nil
			},
		).Times(1)

		ovsConditionalAPIMock.EXPECT().List(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, ports *[]ovsmodel.Port) error {
				*ports = []ovsmodel.Port{{Name: "some-port"}}
				return nil
			},
		).Times(1)
		ovsMock.EXPECT().WhereAll(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(ovsConditionalAPIMock).Times(1)
		ECPFManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errors.New("devlink failed")).Times(1)
		// No port is removed, because the port of the entry is not known.
		Expect(sor.removeStalePorts(ctx)).NotTo(Succeed())
	})
})
