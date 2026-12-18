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

package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/pkg/conditions"
	"github.com/nvidia/doca-platform/pkg/ecpf"
	ecpfMock "github.com/nvidia/doca-platform/pkg/ecpf/mock"
	"github.com/nvidia/doca-platform/pkg/ovsutils"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

//nolint:goconst
var _ = Describe("node service interfaces controller", func() {
	var (
		mockCtrl        *gomock.Controller
		cleanupObjects  []client.Object
		nsir            *NodeServiceInterfacesReconciler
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

		nsir = &NodeServiceInterfacesReconciler{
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
	})

	AfterEach(func() {
		Expect(testutils.CleanupWithFinalizerRemovalAndWait(ctx, testClient, cleanupObjects...)).To(Succeed())
		mockCtrl.Finish()
	})

	newNSI := func(entries ...dpuservicev1.InterfaceEntry) *dpuservicev1.NodeServiceInterfaces {
		return &dpuservicev1.NodeServiceInterfaces{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-nsi",
				Namespace: utils.NSIObjectsNamespace,
			},
			Spec: dpuservicev1.NodeServiceInterfacesSpec{
				Node:       testNodeName,
				Type:       dpuservicev1.NSITypeSFC,
				Interfaces: entries,
			},
		}
	}

	reconcileReq := func(nsi *dpuservicev1.NodeServiceInterfaces) ctrl.Request {
		return ctrl.Request{NamespacedName: types.NamespacedName{Namespace: nsi.Namespace, Name: nsi.Name}}
	}

	findSpecEntry := func(nsi *dpuservicev1.NodeServiceInterfaces, name string) *dpuservicev1.InterfaceEntry {
		for i := range nsi.Spec.Interfaces {
			if nsi.Spec.Interfaces[i].Name == name {
				return &nsi.Spec.Interfaces[i]
			}
		}
		return nil
	}

	// pfEntry is computed lazily since it needs the namespace created in BeforeEach.
	pfEntry := func() dpuservicev1.InterfaceEntry {
		return dpuservicev1.InterfaceEntry{
			Name:          ns.Name + "_pf-entry",
			InterfaceType: dpuservicev1.InterfaceTypePF,
			PF:            &dpuservicev1.PF{ID: 1},
		}
	}

	It("should add finalizer", func() {
		nsi := newNSI()
		Expect(testClient.Create(ctx, nsi)).To(Succeed())
		cleanupObjects = append(cleanupObjects, nsi)

		_, err := nsir.Reconcile(ctx, reconcileReq(nsi))
		Expect(err).To(Succeed())

		Expect(testClient.Get(ctx, types.NamespacedName{Namespace: nsi.Namespace, Name: nsi.Name}, nsi)).To(Succeed())
		Expect(controllerutil.ContainsFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)).To(BeTrue())
	})

	Context("patch", func() {
		const otherFinalizer = "example.com/other"
		var nsi *dpuservicev1.NodeServiceInterfaces

		BeforeEach(func() {
			nsi = newNSI(pfEntry())
			controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(testClient.Create(ctx, nsi)).To(Succeed())
			cleanupObjects = append(cleanupObjects, nsi)
		})

		// changedByOthers changes the spec of the stored object like servicechainset does, so a copy read before is
		// stale and one generation behind.
		changedByOthers := func() {
			changed := nsi.DeepCopy()
			changed.Spec.Interfaces[0].Labels = map[string]string{"changed": "true"}
			Expect(testClient.Update(ctx, changed)).To(Succeed())
		}

		It("writes the status of a stale copy without a conflict", func() {
			stale := nsi.DeepCopy()
			changedByOthers()

			updated := stale.DeepCopy()
			conditions.AddTrue(updated, dpuservicev1.NodeServiceInterfacesReconciled)
			Expect(nsir.patch(ctx, stale, updated)).To(Succeed())

			got := &dpuservicev1.NodeServiceInterfaces{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), got)).To(Succeed())
			Expect(got.Spec.Interfaces[0].Labels).To(HaveKeyWithValue("changed", "true"))
			// The status reports the generation it was computed for, the newer spec is reconciled next.
			Expect(got.Generation).To(Equal(stale.Generation + 1))
			Expect(got.Status.ObservedGeneration).To(Equal(stale.Generation))
			Expect(conditions.Get(got, dpuservicev1.NodeServiceInterfacesReconciled)).To(And(
				HaveField("Status", metav1.ConditionTrue), HaveField("ObservedGeneration", stale.Generation)))
		})

		It("removes the finalizer together with a status change", func() {
			stale := nsi.DeepCopy()
			changedByOthers()

			updated := stale.DeepCopy()
			conditions.AddTrue(updated, dpuservicev1.NodeServiceInterfacesReconciled)
			controllerutil.RemoveFinalizer(updated, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(nsir.patch(ctx, stale, updated)).To(Succeed())

			got := &dpuservicev1.NodeServiceInterfaces{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), got)).To(Succeed())
			Expect(got.Finalizers).To(BeEmpty())
			Expect(got.Spec.Interfaces[0].Labels).To(HaveKeyWithValue("changed", "true"))
			Expect(conditions.Get(got, dpuservicev1.NodeServiceInterfacesReconciled)).To(And(
				HaveField("Status", metav1.ConditionTrue), HaveField("ObservedGeneration", stale.Generation)))
		})

		It("keeps a finalizer of others when it removes its own after a status change", func() {
			stale := nsi.DeepCopy()
			others := nsi.DeepCopy()
			controllerutil.AddFinalizer(others, otherFinalizer)
			Expect(testClient.Update(ctx, others)).To(Succeed())

			updated := stale.DeepCopy()
			conditions.AddTrue(updated, dpuservicev1.NodeServiceInterfacesReconciled)
			controllerutil.RemoveFinalizer(updated, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(nsir.patch(ctx, stale, updated)).To(Succeed())

			got := &dpuservicev1.NodeServiceInterfaces{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), got)).To(Succeed())
			Expect(got.Finalizers).To(ConsistOf(otherFinalizer))
		})

		It("writes the status of a deleted slice others still hold when it removes its finalizer", func() {
			others := nsi.DeepCopy()
			controllerutil.AddFinalizer(others, otherFinalizer)
			Expect(testClient.Update(ctx, others)).To(Succeed())
			Expect(testClient.Delete(ctx, others)).To(Succeed())
			deleted := &dpuservicev1.NodeServiceInterfaces{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), deleted)).To(Succeed())

			updated := deleted.DeepCopy()
			conditions.AddTrue(updated, dpuservicev1.NodeServiceInterfacesReconciled)
			controllerutil.RemoveFinalizer(updated, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(nsir.patch(ctx, deleted, updated)).To(Succeed())

			got := &dpuservicev1.NodeServiceInterfaces{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), got)).To(Succeed())
			Expect(got.Finalizers).To(ConsistOf(otherFinalizer))
			Expect(conditions.IsTrue(got, dpuservicev1.NodeServiceInterfacesReconciled)).To(BeTrue())
		})

		It("skips the status of a deleted slice when it removes the last finalizer", func() {
			// The slice is gone right after, so the skipped write can only be seen by counting the requests.
			deleted := nsi.DeepCopy()
			deleted.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			var statusWrites int
			c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(deleted).
				WithStatusSubresource(&dpuservicev1.NodeServiceInterfaces{}).
				WithInterceptorFuncs(interceptor.Funcs{
					SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
						statusWrites++
						return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
					},
				}).Build()
			orig := &dpuservicev1.NodeServiceInterfaces{}
			Expect(c.Get(ctx, client.ObjectKeyFromObject(deleted), orig)).To(Succeed())

			updated := orig.DeepCopy()
			conditions.AddTrue(updated, dpuservicev1.NodeServiceInterfacesReconciled)
			controllerutil.RemoveFinalizer(updated, dpuservicev1.NodeServiceInterfacesFinalizer)
			r := &NodeServiceInterfacesReconciler{Client: c}
			Expect(r.patch(ctx, orig, updated)).To(Succeed())

			Expect(statusWrites).To(BeZero())
			Expect(apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(deleted), orig))).To(BeTrue())
		})

		It("fails on a conflict when others changed the finalizers of a stale copy", func() {
			// The stored status already holds what patch adds, so only the finalizer is left to write.
			conditions.SetSummary(nsi)
			nsi.Status.ObservedGeneration = nsi.Generation
			Expect(testClient.Status().Update(ctx, nsi)).To(Succeed())
			stale := nsi.DeepCopy()
			others := nsi.DeepCopy()
			controllerutil.AddFinalizer(others, otherFinalizer)
			Expect(testClient.Update(ctx, others)).To(Succeed())

			updated := stale.DeepCopy()
			controllerutil.RemoveFinalizer(updated, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(apierrors.IsConflict(nsir.patch(ctx, stale, updated))).To(BeTrue())

			got := &dpuservicev1.NodeServiceInterfaces{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), got)).To(Succeed())
			Expect(got.Finalizers).To(ConsistOf(dpuservicev1.NodeServiceInterfacesFinalizer, otherFinalizer))
		})

		It("removes the finalizer when the status does not change", func() {
			// The stored status already holds what patch adds, so only the finalizer is left to write.
			conditions.SetSummary(nsi)
			nsi.Status.ObservedGeneration = nsi.Generation
			Expect(testClient.Status().Update(ctx, nsi)).To(Succeed())

			updated := nsi.DeepCopy()
			controllerutil.RemoveFinalizer(updated, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(nsir.patch(ctx, nsi.DeepCopy(), updated)).To(Succeed())

			got := &dpuservicev1.NodeServiceInterfaces{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), got)).To(Succeed())
			Expect(got.Finalizers).To(BeEmpty())
		})

		It("writes nothing when nothing changed", func() {
			// The stored status already holds what patch adds: the summary and the observed generation.
			conditions.SetSummary(nsi)
			nsi.Status.ObservedGeneration = nsi.Generation
			Expect(testClient.Status().Update(ctx, nsi)).To(Succeed())
			rv := nsi.ResourceVersion

			Expect(nsir.patch(ctx, nsi.DeepCopy(), nsi.DeepCopy())).To(Succeed())

			got := &dpuservicev1.NodeServiceInterfaces{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), got)).To(Succeed())
			Expect(got.ResourceVersion).To(Equal(rv))
		})
	})

	Context("reconcile active entries", func() {
		DescribeTable("reconcile flow", func(entry dpuservicev1.InterfaceEntry, mocks func(), ready bool) {
			entry.Name = ns.Name + "_" + entry.Name
			nsi := newNSI(entry)
			controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(testClient.Create(ctx, nsi)).To(Succeed())
			cleanupObjects = append(cleanupObjects, nsi)

			mocks()

			result, err := nsir.Reconcile(ctx, reconcileReq(nsi))
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).NotTo(BeZero())

			Expect(testClient.Get(ctx, types.NamespacedName{Namespace: nsi.Namespace, Name: nsi.Name}, nsi)).To(Succeed())
			Expect(conditions.IsTrue(nsi, dpuservicev1.NodeServiceInterfacesReconciled)).To(Equal(ready))

			// Read the entry back from the API server: fields with CRD defaults (e.g. ovn.externalBridge)
			// are only populated on write, so a locally built entry hashes differently.
			storedEntry := findSpecEntry(nsi, entry.Name)
			Expect(storedEntry).NotTo(BeNil())

			Expect(nsi.GetEntryStatus(entry.Name)).NotTo(BeNil())
			Expect(nsi.IsEntryReady(storedEntry)).To(Equal(ready))
			representorPresent := nsi.EntryRepresentorPresent(storedEntry)
			Expect(representorPresent).NotTo(BeNil())
			if ready {
				Expect(representorPresent.Status).To(Equal(metav1.ConditionTrue))
				st := nsi.FindInterfaceEntryStatus(entry.Name)
				Expect(st.ObservedSpecHash).To(Equal(storedEntry.SpecHash()))
				readyCond := conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)
				Expect(readyCond).NotTo(BeNil())
				Expect(readyCond.ObservedGeneration).To(BeZero(),
					"per-entry conditions must not stamp NSI metadata.generation")
			}
		},
			Entry("success pf interface",
				dpuservicev1.InterfaceEntry{
					Name:          "pf-entry",
					InterfaceType: dpuservicev1.InterfaceTypePF,
					PF:            &dpuservicev1.PF{ID: 1},
				},
				func() {
					ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("pf0hpf", nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetPortExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				}, true),
			Entry("failed to get port name",
				dpuservicev1.InterfaceEntry{
					Name:          "pf-entry",
					InterfaceType: dpuservicev1.InterfaceTypePF,
					PF:            &dpuservicev1.PF{ID: 1},
				},
				func() {
					ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("", fmt.Errorf("failed to get port name"))
				}, false),
			Entry("success physical interface",
				dpuservicev1.InterfaceEntry{
					Name:          "physical-entry",
					InterfaceType: dpuservicev1.InterfaceTypePhysical,
					Physical:      &dpuservicev1.Physical{InterfaceName: "eth2"},
				},
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetPortExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				}, true),
			Entry("failed to add physical interface",
				dpuservicev1.InterfaceEntry{
					Name:          "physical-entry",
					InterfaceType: dpuservicev1.InterfaceTypePhysical,
					Physical:      &dpuservicev1.Physical{InterfaceName: "eth2"},
				},
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(errors.New("failed to add port"))
				}, false),
			Entry("success patch interface",
				dpuservicev1.InterfaceEntry{
					Name:          "patch-entry",
					InterfaceType: dpuservicev1.InterfaceTypePatch,
					Patch:         &dpuservicev1.PatchDef{PeerBridge: "br-peer"},
				},
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				}, true),
			Entry("nothing to do for vlan type interface",
				dpuservicev1.InterfaceEntry{
					Name:          "vlan-entry",
					InterfaceType: dpuservicev1.InterfaceTypeVLAN,
					Vlan:          &dpuservicev1.VLAN{VlanID: 1, ParentInterfaceRef: "eth1"},
				},
				func() {},
				true),
			Entry("nothing to do for service type interface",
				dpuservicev1.InterfaceEntry{
					Name:          "service-entry",
					InterfaceType: dpuservicev1.InterfaceTypeService,
					Service:       &dpuservicev1.ServiceDef{ServiceID: "test-service", Network: "test-network", InterfaceName: "test-interface"},
				},
				func() {},
				true),
			Entry("success ovn interface",
				dpuservicev1.InterfaceEntry{
					Name:          "ovn-entry",
					InterfaceType: dpuservicev1.InterfaceTypeOVN,
					OVN:           &dpuservicev1.OVN{},
				},
				func() {
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceOptions(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
					ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				}, true),
		)
	})

	Context("reconcile a VF entry whose representor does not exist yet", func() {
		vfEntry := func() dpuservicev1.InterfaceEntry {
			return dpuservicev1.InterfaceEntry{
				Name:          ns.Name + "_vf-entry",
				InterfaceType: dpuservicev1.InterfaceTypeVF,
				VF: &dpuservicev1.VF{
					PFID: 0,
					VFID: 3,
				},
			}
		}
		errMissing := fmt.Errorf("%w on ECPF candidates: 0000:03:00.0", ecpf.ErrRepresentorNotFound)

		reconcileEntry := func(entry dpuservicev1.InterfaceEntry) (*dpuservicev1.NodeServiceInterfaces, ctrl.Result) {
			nsi := newNSI(entry)
			controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(testClient.Create(ctx, nsi)).To(Succeed())
			cleanupObjects = append(cleanupObjects, nsi)

			result, err := nsir.Reconcile(ctx, reconcileReq(nsi))
			Expect(err).To(Succeed())
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), nsi)).To(Succeed())
			return nsi, result
		}

		It("reports an error with a message that explains the missing host VF and keeps re-checking", func() {
			entry := vfEntry()
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)

			nsi, result := reconcileEntry(entry)
			Expect(result.RequeueAfter).To(Equal(RequeueIntervalError))

			storedEntry := findSpecEntry(nsi, entry.Name)
			Expect(nsi.IsEntryReady(storedEntry)).To(BeFalse())
			Expect(nsi.IsVFEntryReadyWithoutRepresentor(storedEntry)).To(BeFalse())
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", vfRepresentorMissingMessage(entry.VF)),
			))
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(conditions.ReasonPending)),
				HaveField("Message", vfRepresentorMissingMessage(entry.VF)),
			))
			// The condition of the NodeServiceInterfaces shows the same message, not the lookup error.
			Expect(conditions.Get(nsi, dpuservicev1.NodeServiceInterfacesReconciled)).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", ContainSubstring("entry "+entry.Name+": "+vfRepresentorMissingMessage(entry.VF))),
				HaveField("Message", Not(ContainSubstring("no representor found"))),
			))
		})

		It("connects the VF and sets Ready once the representor exists", func() {
			entry := vfEntry()
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)
			nsi, _ := reconcileEntry(entry)

			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("pf0vf3", nil)
			ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
			ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			ovsMock.EXPECT().SetPortExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
			result, err := nsir.Reconcile(ctx, reconcileReq(nsi))
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(Equal(RequeueIntervalSuccess))

			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), nsi)).To(Succeed())
			storedEntry := findSpecEntry(nsi, entry.Name)
			Expect(nsi.IsEntryReady(storedEntry)).To(BeTrue())
			Expect(nsi.IsVFEntryReadyWithoutRepresentor(storedEntry)).To(BeFalse())
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)).To(And(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", string(conditions.ReasonSuccess)),
				HaveField("Message", BeEmpty()),
			))
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(And(
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", string(conditions.ReasonSuccess)),
				HaveField("Message", BeEmpty()),
			))
			Expect(conditions.IsTrue(nsi, dpuservicev1.NodeServiceInterfacesReconciled)).To(BeTrue())
		})

		It("reports the error itself when the representor lookup fails", func() {
			entry := vfEntry()
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errors.New("devlink failed"))

			nsi, _ := reconcileEntry(entry)
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)).To(And(
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", ContainSubstring("devlink failed")),
			))
			// The lookup failed, so it is not known whether the representor exists.
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", representorNotCheckedMessage),
			))
			Expect(conditions.Get(nsi, dpuservicev1.NodeServiceInterfacesReconciled)).To(
				HaveField("Reason", string(conditions.ReasonError)))
		})

		It("keeps RepresentorPresent True when the interface fails in OVS after the representor was found", func() {
			entry := vfEntry()
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("pf0vf3", nil)
			ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(errors.New("add port failed"))

			nsi, _ := reconcileEntry(entry)
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)).To(And(
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", ContainSubstring("add port failed")),
			))
			// The lookup found the representor. The failure in OVS is reported in Ready only.
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(
				HaveField("Status", metav1.ConditionTrue))
		})

		It("reports the error itself for a PF entry, which does not depend on the host", func() {
			entry := pfEntry()
			ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("", errMissing)

			nsi, _ := reconcileEntry(entry)
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)).To(And(
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", ContainSubstring("no representor found")),
			))
			// Only the missing representor of a VF is reported as Pending.
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", representorNotFoundMessage),
			))
		})

		It("explains the missing VF for a VF of the DPU itself as well, because the controller number does not matter", func() {
			entry := vfEntry()
			entry.VF.NICSelector = &dpuservicev1.NICSelectorSpec{
				Type:             dpuservicev1.NICSelectorTypeDPU,
				ControllerNumber: ptr.To[int32](0),
			}
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)

			nsi, _ := reconcileEntry(entry)
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)).To(And(
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", vfRepresentorMissingMessage(entry.VF)),
			))
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(conditions.ReasonPending)),
				HaveField("Message", "Representor (controller 0, PF 0, VF 3) does not exist yet."),
			))
			Expect(conditions.Get(nsi, dpuservicev1.NodeServiceInterfacesReconciled)).To(
				HaveField("Reason", string(conditions.ReasonError)))
		})

		It("explains the missing host VF for a host VF with an explicit controller number", func() {
			entry := vfEntry()
			entry.VF.NICSelector = &dpuservicev1.NICSelectorSpec{
				Type:             dpuservicev1.NICSelectorTypeDPU,
				ControllerNumber: ptr.To[int32](2),
			}
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)

			nsi, _ := reconcileEntry(entry)
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)).To(And(
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", "Representor (controller 2, PF 0, VF 3) does not exist yet."),
			))
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(conditions.ReasonPending)),
				HaveField("Message", vfRepresentorMissingMessage(entry.VF)),
			))
		})

		It("reports an error for a missing host VF when the policy is Fail", func() {
			entry := vfEntry()
			entry.VF.MissingRepresentorPolicy = dpuservicev1.MissingRepresentorPolicyFail
			ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)

			nsi, _ := reconcileEntry(entry)
			Expect(nsi.IsEntryReady(findSpecEntry(nsi, entry.Name))).To(BeFalse())
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)).To(And(
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", vfRepresentorMissingMessage(entry.VF)),
			))
			Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(conditions.ReasonPending)),
				HaveField("Message", vfRepresentorMissingMessage(entry.VF)),
			))
		})

		Context("and the entry tolerates a missing representor", func() {
			toleratingEntry := func() dpuservicev1.InterfaceEntry {
				entry := vfEntry()
				entry.VF.MissingRepresentorPolicy = dpuservicev1.MissingRepresentorPolicyTolerate
				return entry
			}

			It("sets the entry Ready while RepresentorPresent is False and keeps re-checking", func() {
				entry := toleratingEntry()
				ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)

				nsi, result := reconcileEntry(entry)
				Expect(result.RequeueAfter).To(Equal(requeueIntervalMissingRepresentor))

				storedEntry := findSpecEntry(nsi, entry.Name)
				Expect(nsi.IsEntryReady(storedEntry)).To(BeTrue())
				Expect(nsi.IsVFEntryReadyWithoutRepresentor(storedEntry)).To(BeTrue())
				// Ready is True as for a connected entry. RepresentorPresent tells that the host VF is missing.
				Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)).To(And(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
					HaveField("Message", BeEmpty()),
				))
				Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(And(
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
					HaveField("Message", vfRepresentorMissingMessage(entry.VF)),
				))
				// Everything else follows from the status of the entry's Ready condition.
				Expect(conditions.Get(nsi, dpuservicev1.NodeServiceInterfacesReconciled)).To(And(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
					HaveField("Message", BeEmpty()),
				))
				Expect(conditions.IsTrue(nsi, conditions.TypeReady)).To(BeTrue())
			})

			It("connects the VF and sets RepresentorPresent once the representor exists", func() {
				entry := toleratingEntry()
				ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)
				nsi, _ := reconcileEntry(entry)

				ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("pf0vf3", nil)
				ovsMock.EXPECT().AddPort(gomock.Any(), gomock.Any()).Return(nil)
				ovsMock.EXPECT().SetIfaceExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				ovsMock.EXPECT().SetPortExternalIDs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil)
				result, err := nsir.Reconcile(ctx, reconcileReq(nsi))
				Expect(err).To(Succeed())
				Expect(result.RequeueAfter).To(Equal(RequeueIntervalSuccess))

				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), nsi)).To(Succeed())
				storedEntry := findSpecEntry(nsi, entry.Name)
				Expect(nsi.IsEntryReady(storedEntry)).To(BeTrue())
				Expect(nsi.IsVFEntryReadyWithoutRepresentor(storedEntry)).To(BeFalse())
				Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)).To(And(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
					HaveField("Message", BeEmpty()),
				))
				Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(And(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
					HaveField("Message", BeEmpty()),
				))
				Expect(conditions.Get(nsi, dpuservicev1.NodeServiceInterfacesReconciled)).To(And(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
				))
			})

			It("still reports an error when the representor lookup itself fails", func() {
				entry := toleratingEntry()
				ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errors.New("devlink failed"))

				nsi, _ := reconcileEntry(entry)
				storedEntry := findSpecEntry(nsi, entry.Name)
				Expect(nsi.IsEntryReady(storedEntry)).To(BeFalse())
				Expect(nsi.IsVFEntryReadyWithoutRepresentor(storedEntry)).To(BeFalse())
				Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), conditions.TypeReady)).To(And(
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonError)),
				))
				Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(And(
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonError)),
					HaveField("Message", representorNotCheckedMessage),
				))
				Expect(conditions.Get(nsi, dpuservicev1.NodeServiceInterfacesReconciled)).To(
					HaveField("Reason", string(conditions.ReasonError)))
			})

			It("tolerates the missing representor of a VF of the DPU itself as well, because the user chose the policy", func() {
				entry := toleratingEntry()
				entry.VF.NICSelector = &dpuservicev1.NICSelectorSpec{
					Type:             dpuservicev1.NICSelectorTypeDPU,
					ControllerNumber: ptr.To[int32](0),
				}
				ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)

				nsi, result := reconcileEntry(entry)
				Expect(result.RequeueAfter).To(Equal(requeueIntervalMissingRepresentor))
				Expect(nsi.IsVFEntryReadyWithoutRepresentor(findSpecEntry(nsi, entry.Name))).To(BeTrue())
				Expect(conditions.Get(nsi.GetEntryStatus(entry.Name), dpuservicev1.RepresentorPresent)).To(And(
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
				))
			})

			It("reports an error when another entry fails while the missing host VF is tolerated", func() {
				vf, pf := toleratingEntry(), pfEntry()
				nsi := newNSI(vf, pf)
				controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
				Expect(testClient.Create(ctx, nsi)).To(Succeed())
				cleanupObjects = append(cleanupObjects, nsi)

				ecpfManagerMock.EXPECT().GetRepresentorForVFServiceInterface(gomock.Any()).Return("", errMissing)
				ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("", errors.New("devlink failed"))
				_, err := nsir.Reconcile(ctx, reconcileReq(nsi))
				Expect(err).To(Succeed())

				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), nsi)).To(Succeed())
				Expect(nsi.IsVFEntryReadyWithoutRepresentor(findSpecEntry(nsi, vf.Name))).To(BeTrue())
				Expect(conditions.Get(nsi, dpuservicev1.NodeServiceInterfacesReconciled)).To(And(
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonError)),
					HaveField("Message", And(ContainSubstring("devlink failed"), Not(ContainSubstring("waiting for its VF representor")))),
				))
			})
		})
	})

	Context("reconcile terminating entry", func() {
		It("should release OVS resources and set ResourceReleased", func() {
			entry := pfEntry()
			entry.Terminating = true
			nsi := newNSI(entry)
			controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(testClient.Create(ctx, nsi)).To(Succeed())
			cleanupObjects = append(cleanupObjects, nsi)

			ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("pf0hpf", nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), "pf0hpf", gomock.Any()).Return(nil)

			_, err := nsir.Reconcile(ctx, reconcileReq(nsi))
			Expect(err).To(Succeed())

			Expect(testClient.Get(ctx, types.NamespacedName{Namespace: nsi.Namespace, Name: nsi.Name}, nsi)).To(Succeed())
			Expect(nsi.IsEntryResourceReleased(&entry)).To(BeTrue())
			st := nsi.FindInterfaceEntryStatus(entry.Name)
			Expect(st).NotTo(BeNil())
			Expect(st.ObservedSpecHash).To(Equal(entry.SpecHash()))
		})

		It("should not touch OVS again once ResourceReleased is already set", func() {
			entry := pfEntry()
			entry.Terminating = true
			nsi := newNSI(entry)
			controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(testClient.Create(ctx, nsi)).To(Succeed())
			cleanupObjects = append(cleanupObjects, nsi)

			nsi.Status.InterfaceStatuses = []dpuservicev1.InterfaceEntryStatus{{Name: entry.Name}}
			Expect(testClient.Status().Update(ctx, nsi)).To(Succeed())
			conditions.AddTrue(nsi.GetEntryStatus(entry.Name), dpuservicev1.ResourceReleased)
			nsi.FindInterfaceEntryStatus(entry.Name).SetObservedSpecHash(&entry)
			Expect(testClient.Status().Update(ctx, nsi)).To(Succeed())

			// no OVS mock expectations set: any call would fail the test.
			_, err := nsir.Reconcile(ctx, reconcileReq(nsi))
			Expect(err).To(Succeed())
		})

		It("should requeue with error if release fails", func() {
			entry := pfEntry()
			entry.Terminating = true
			nsi := newNSI(entry)
			controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(testClient.Create(ctx, nsi)).To(Succeed())
			cleanupObjects = append(cleanupObjects, nsi)

			ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("pf0hpf", nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), "pf0hpf", gomock.Any()).Return(errors.New("failed to delete port"))

			result, err := nsir.Reconcile(ctx, reconcileReq(nsi))
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).NotTo(BeZero())

			Expect(testClient.Get(ctx, types.NamespacedName{Namespace: nsi.Namespace, Name: nsi.Name}, nsi)).To(Succeed())
			entryStatus := nsi.GetEntryStatus(entry.Name)
			Expect(entryStatus).NotTo(BeNil())
			Expect(conditions.IsTrue(entryStatus, dpuservicev1.ResourceReleased)).To(BeFalse())
		})
	})

	Context("orphaned status pruning", func() {
		It("removes status entries with no matching spec entry", func() {
			nsi := newNSI()
			controllerutil.AddFinalizer(nsi, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(testClient.Create(ctx, nsi)).To(Succeed())
			cleanupObjects = append(cleanupObjects, nsi)

			nsi.Status.InterfaceStatuses = []dpuservicev1.InterfaceEntryStatus{{Name: "stale-entry"}}
			Expect(testClient.Status().Update(ctx, nsi)).To(Succeed())

			_, err := nsir.Reconcile(ctx, reconcileReq(nsi))
			Expect(err).To(Succeed())

			Expect(testClient.Get(ctx, types.NamespacedName{Namespace: nsi.Namespace, Name: nsi.Name}, nsi)).To(Succeed())
			Expect(nsi.Status.InterfaceStatuses).To(BeEmpty())
		})
	})

	It("reconcile non existing object - consider as deleted", func() {
		nn := types.NamespacedName{Namespace: "non-existing", Name: "non-existing"}

		result, err := nsir.Reconcile(ctx, ctrl.Request{NamespacedName: nn})
		Expect(err).To(Succeed())
		Expect(result.RequeueAfter).To(BeZero())
	})

	It("ignores NodeServiceInterfaces outside the central namespace", func() {
		nsi := newNSI(pfEntry())
		nsi.Name = "tenant-nsi"
		nsi.Namespace = ns.Name
		Expect(testClient.Create(ctx, nsi)).To(Succeed())
		cleanupObjects = append(cleanupObjects, nsi)

		result, err := nsir.Reconcile(ctx, reconcileReq(nsi))
		Expect(err).To(Succeed())
		Expect(result.RequeueAfter).To(BeZero())

		Expect(testClient.Get(ctx, client.ObjectKeyFromObject(nsi), nsi)).To(Succeed())
		Expect(nsi.Finalizers).To(BeEmpty())
		Expect(nsi.Status.InterfaceStatuses).To(BeEmpty())
	})

	Context("reconcile delete", func() {
		var deletedNSI *dpuservicev1.NodeServiceInterfaces

		BeforeEach(func() {
			deletedNSI = newNSI(pfEntry())
			controllerutil.AddFinalizer(deletedNSI, dpuservicev1.NodeServiceInterfacesFinalizer)
			Expect(testClient.Create(ctx, deletedNSI)).To(Succeed())
			cleanupObjects = append(cleanupObjects, deletedNSI)
			Expect(testClient.Delete(ctx, deletedNSI)).To(Succeed())
		})

		It("cleans up every entry and removes the finalizer", func() {
			ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("pf0hpf", nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), "pf0hpf", gomock.Any()).Return(nil)

			result, err := nsir.Reconcile(ctx, reconcileReq(deletedNSI))
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("skips released entries and removes the finalizer", func() {
			entry := deletedNSI.Spec.Interfaces[0]
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(deletedNSI), deletedNSI)).To(Succeed())
			deletedNSI.Status.InterfaceStatuses = []dpuservicev1.InterfaceEntryStatus{{Name: entry.Name}}
			conditions.AddTrue(deletedNSI.GetEntryStatus(entry.Name), dpuservicev1.ResourceReleased)
			deletedNSI.FindInterfaceEntryStatus(entry.Name).SetObservedSpecHash(&entry)
			Expect(testClient.Status().Update(ctx, deletedNSI)).To(Succeed())

			// no OVS mock expectations set: the interface may belong to a new entry by now, any call fails the test.
			result, err := nsir.Reconcile(ctx, reconcileReq(deletedNSI))
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).To(BeZero())
			Expect(apierrors.IsNotFound(testClient.Get(ctx, client.ObjectKeyFromObject(deletedNSI), deletedNSI))).To(BeTrue())
		})

		It("requeues with error if OVS cleanup fails", func() {
			ecpfManagerMock.EXPECT().GetRepresentorForPFServiceInterface(gomock.Any()).Return("pf0hpf", nil)
			ovsMock.EXPECT().DelPortByName(gomock.Any(), gomock.Any(), "pf0hpf", gomock.Any()).Return(errors.New("failed to delete port"))

			result, err := nsir.Reconcile(ctx, reconcileReq(deletedNSI))
			Expect(err).To(Succeed())
			Expect(result.RequeueAfter).NotTo(BeZero())

			Expect(testClient.Get(ctx, types.NamespacedName{Namespace: deletedNSI.Namespace, Name: deletedNSI.Name}, deletedNSI)).To(Succeed())
			Expect(controllerutil.ContainsFinalizer(deletedNSI, dpuservicev1.NodeServiceInterfacesFinalizer)).To(BeTrue())
		})
	})
})
