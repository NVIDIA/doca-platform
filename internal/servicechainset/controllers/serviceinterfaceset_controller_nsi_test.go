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
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// assertConditionCurrent waits for the named condition on the given entry to be
// True with ObservedSpecHash matching the current spec entry. This mirrors
// IsEntryReady / IsEntryResourceReleased in the controllers.
func assertConditionCurrent(nsiKey client.ObjectKey, entryName string, condType conditions.ConditionType) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		got := &dpuservicev1.NodeServiceInterfaces{}
		g.Expect(testClient.Get(ctx, nsiKey, got)).To(Succeed())
		var entry *dpuservicev1.InterfaceEntry
		for i := range got.Spec.Interfaces {
			if got.Spec.Interfaces[i].Name == entryName {
				entry = &got.Spec.Interfaces[i]
				break
			}
		}
		g.Expect(entry).NotTo(BeNil(), "entry %q should exist in NSI %s spec", entryName, nsiKey)
		switch condType {
		case conditions.TypeReady:
			g.Expect(got.IsEntryReady(entry)).To(BeTrue(),
				"entry %q should be Ready with matching ObservedSpecHash", entryName)
		case dpuservicev1.ResourceReleased:
			g.Expect(got.IsEntryResourceReleased(entry)).To(BeTrue(),
				"entry %q should be ResourceReleased with matching ObservedSpecHash", entryName)
		default:
			entryStatus := got.GetEntryStatus(entryName)
			g.Expect(entryStatus).NotTo(BeNil(), "entry %q should have a status on NSI %s", entryName, nsiKey)
			g.Expect(conditions.IsTrue(entryStatus, condType)).To(BeTrue())
		}
	}, timeout, interval).Should(Succeed())
}

// setEntryReady simulates a downstream reconciler setting Ready=True on an NSI entry
// with ObservedSpecHash matching the current spec entry.
func setEntryReady(nsi *dpuservicev1.NodeServiceInterfaces, entryName string) {
	setEntryCondition(nsi, entryName, conditions.TypeReady)
}

// markEntryReady patches the NSI status so the named entry looks Ready to the controller.
func markEntryReady(ctx context.Context, nsiKey client.ObjectKey, entryName string) {
	GinkgoHelper()
	nsi := &dpuservicev1.NodeServiceInterfaces{}
	Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
	setEntryReady(nsi, entryName)
	nsi.SetGroupVersionKind(dpuservicev1.NodeServiceInterfacesGroupVersionKind)
	nsi.SetManagedFields(nil)
	Expect(testClient.Status().Patch(ctx, nsi, client.Apply, client.ForceOwnership, client.FieldOwner("test-mig"))).To(Succeed())
}

// patchEntryConditions patches the NSI status so the named entry reports the given conditions for its
// current spec, as the sfc-controller does.
func patchEntryConditions(ctx context.Context, nsiKey client.ObjectKey, entryName string, entryConditions ...metav1.Condition) {
	GinkgoHelper()
	nsi := &dpuservicev1.NodeServiceInterfaces{}
	Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
	var entry *dpuservicev1.InterfaceEntry
	for i := range nsi.Spec.Interfaces {
		if nsi.Spec.Interfaces[i].Name == entryName {
			entry = &nsi.Spec.Interfaces[i]
			break
		}
	}
	Expect(entry).NotTo(BeNil(), "patchEntryConditions: entry %q missing from NSI spec", entryName)

	status := nsi.FindInterfaceEntryStatus(entryName)
	if status == nil {
		nsi.Status.InterfaceStatuses = append(nsi.Status.InterfaceStatuses, dpuservicev1.InterfaceEntryStatus{Name: entryName})
		status = nsi.FindInterfaceEntryStatus(entryName)
	}
	for _, condition := range entryConditions {
		meta.SetStatusCondition(&status.Conditions, condition)
	}
	status.SetObservedSpecHash(entry)

	nsi.SetGroupVersionKind(dpuservicev1.NodeServiceInterfacesGroupVersionKind)
	nsi.SetManagedFields(nil)
	Expect(testClient.Status().Patch(ctx, nsi, client.Apply, client.ForceOwnership, client.FieldOwner("test-sfc"))).To(Succeed())
}

// seedLegacyServiceInterface creates a ServiceInterface child of the given set on the given
// node, reproducing the pre-upgrade state the migration path has to converge from.
func seedLegacyServiceInterface(ctx context.Context, set *dpuservicev1.ServiceInterfaceSet, name, nodeName string) *dpuservicev1.ServiceInterface {
	GinkgoHelper()
	si := &dpuservicev1.ServiceInterface{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: set.Namespace,
			Labels: map[string]string{
				ServiceInterfaceSetNameLabel:      set.Name,
				ServiceInterfaceSetNamespaceLabel: set.Namespace,
			},
		},
		Spec: *set.Spec.Template.Spec.DeepCopy(),
	}
	si.Spec.Node = ptr.To(nodeName)
	Expect(testClient.Create(ctx, si)).To(Succeed())
	return si
}

// legacyChildNames returns the names of the ServiceInterface children of the given set.
func legacyChildNames(ctx context.Context, g Gomega, set *dpuservicev1.ServiceInterfaceSet) []string {
	list := &dpuservicev1.ServiceInterfaceList{}
	g.Expect(testClient.List(ctx, list, client.InNamespace(set.Namespace), client.MatchingLabels{
		ServiceInterfaceSetNameLabel:      set.Name,
		ServiceInterfaceSetNamespaceLabel: set.Namespace,
	})).To(Succeed())

	names := make([]string, 0, len(list.Items))
	for _, si := range list.Items {
		names = append(names, si.Name)
	}
	return names
}

// setEntryResourceReleased simulates the SFC/VPC reconciler setting ResourceReleased=True
// on a terminating NSI entry with ObservedSpecHash matching the current (terminating) spec entry.
func setEntryResourceReleased(nsi *dpuservicev1.NodeServiceInterfaces, entryName string) {
	setEntryCondition(nsi, entryName, dpuservicev1.ResourceReleased)
}

// setEntryCondition finds or creates the named InterfaceEntryStatus and sets condType=True
// with ObservedSpecHash matching the current spec entry.
func setEntryCondition(nsi *dpuservicev1.NodeServiceInterfaces, entryName string, condType conditions.ConditionType) {
	GinkgoHelper()
	var entry *dpuservicev1.InterfaceEntry
	for i := range nsi.Spec.Interfaces {
		if nsi.Spec.Interfaces[i].Name == entryName {
			entry = &nsi.Spec.Interfaces[i]
			break
		}
	}
	Expect(entry).NotTo(BeNil(), "setEntryCondition: entry %q missing from NSI spec", entryName)

	cond := metav1.Condition{
		Type:               string(condType),
		Status:             metav1.ConditionTrue,
		Reason:             string(conditions.ReasonSuccess),
		LastTransitionTime: metav1.Now(),
		// Per-entry conditions intentionally leave ObservedGeneration at 0; freshness is ObservedSpecHash.
		ObservedGeneration: 0,
	}
	for i := range nsi.Status.InterfaceStatuses {
		if nsi.Status.InterfaceStatuses[i].Name != entryName {
			continue
		}
		nsi.Status.InterfaceStatuses[i].Conditions = append(
			nsi.Status.InterfaceStatuses[i].Conditions, cond)
		nsi.Status.InterfaceStatuses[i].SetObservedSpecHash(entry)
		return
	}
	st := dpuservicev1.InterfaceEntryStatus{
		Name:       entryName,
		Conditions: []metav1.Condition{cond},
	}
	st.SetObservedSpecHash(entry)
	nsi.Status.InterfaceStatuses = append(nsi.Status.InterfaceStatuses, st)
}

// testNSIName returns a fixed name for SFC NodeServiceInterfaces objects that a test creates itself.
func testNSIName(nodeName string) string {
	return nodeName + "-" + dpuservicev1.NSITypeSFC
}

// nodeNSIs returns the SFC NodeServiceInterfaces slices of nodeName, found by label as their names are generated.
func nodeNSIs(g Gomega, nodeName string) []dpuservicev1.NodeServiceInterfaces {
	nsiList := &dpuservicev1.NodeServiceInterfacesList{}
	g.Expect(testClient.List(ctx, nsiList,
		client.InNamespace(utils.NSIObjectsNamespace),
		client.MatchingLabels{nsiNodeLabel: nodeName, nsiTypeLabel: dpuservicev1.NSITypeSFC},
	)).To(Succeed())
	return nsiList.Items
}

// fieldManagers returns the managers recorded in the managedFields of obj.
func fieldManagers(obj client.Object) []string {
	managers := make([]string, 0, len(obj.GetManagedFields()))
	for _, entry := range obj.GetManagedFields() {
		managers = append(managers, entry.Manager)
	}
	return managers
}

// nodeNSI returns the only SFC NodeServiceInterfaces slice of nodeName.
func nodeNSI(g Gomega, nodeName string) *dpuservicev1.NodeServiceInterfaces {
	nsis := nodeNSIs(g, nodeName)
	g.Expect(nsis).To(HaveLen(1), "expected one SFC NodeServiceInterfaces slice for node %s", nodeName)
	return &nsis[0]
}

// eventuallyNodeNSIKey waits until nodeName has one SFC NodeServiceInterfaces slice and returns its key.
func eventuallyNodeNSIKey(nodeName string) client.ObjectKey {
	GinkgoHelper()
	var key client.ObjectKey
	Eventually(func(g Gomega) {
		key = client.ObjectKeyFromObject(nodeNSI(g, nodeName))
	}, timeout*3, interval).Should(Succeed())
	return key
}

// cleanupNSIPathTestResources tears down NSI-path test fixtures. ServiceInterfaceSet
// deletion requires NSI entries to be marked terminating and ResourceReleased before
// the finalizer is cleared; initiate that handshake before waiting on CleanupAndWait.
func cleanupNSIPathTestResources(ctx context.Context, c client.Client, objs []client.Object) error {
	sisObjects := make([]client.Object, 0, len(objs))
	otherObjects := make([]client.Object, 0, len(objs))
	for _, o := range objs {
		if _, ok := o.(*dpuservicev1.ServiceInterfaceSet); ok {
			sisObjects = append(sisObjects, o)
			continue
		}
		otherObjects = append(otherObjects, o)
	}

	for _, o := range sisObjects {
		if err := c.Delete(ctx, o); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}

	if len(sisObjects) > 0 {
		if err := wait.PollUntilContextTimeout(ctx, interval, timeout*10, true, func(ctx context.Context) (bool, error) {
			nsiList := &dpuservicev1.NodeServiceInterfacesList{}
			if err := c.List(ctx, nsiList, client.InNamespace(utils.NSIObjectsNamespace)); err != nil {
				return false, err
			}
			for i := range nsiList.Items {
				nsi := &nsiList.Items[i]
				for _, entry := range nsi.Spec.Interfaces {
					if !entry.Terminating {
						return false, nil
					}
				}
			}
			return true, nil
		}); err != nil {
			return fmt.Errorf("waiting for NSI entries to become terminating: %w", err)
		}

		nsiList := &dpuservicev1.NodeServiceInterfacesList{}
		if err := c.List(ctx, nsiList, client.InNamespace(utils.NSIObjectsNamespace)); err != nil {
			return err
		}
		for i := range nsiList.Items {
			nsi := nsiList.Items[i].DeepCopy()
			if len(nsi.Spec.Interfaces) == 0 {
				continue
			}
			for _, entry := range nsi.Spec.Interfaces {
				setEntryResourceReleased(nsi, entry.Name)
			}
			nsi.SetGroupVersionKind(dpuservicev1.NodeServiceInterfacesGroupVersionKind)
			nsi.SetManagedFields(nil)
			if err := c.Status().Patch(ctx, nsi, client.Apply, client.ForceOwnership, client.FieldOwner("test-cleanup")); err != nil {
				return err
			}
		}

		for _, o := range sisObjects {
			key := client.ObjectKeyFromObject(o)
			if err := wait.PollUntilContextTimeout(ctx, interval, timeout*10, true, func(ctx context.Context) (bool, error) {
				if err := c.Get(ctx, key, o); err != nil {
					if apierrors.IsNotFound(err) {
						return true, nil
					}
					return false, err
				}
				return false, nil
			}); err != nil {
				return fmt.Errorf("waiting for ServiceInterfaceSet %s deletion: %w", key, err)
			}
		}
	}

	nsiList := &dpuservicev1.NodeServiceInterfacesList{}
	if err := c.List(ctx, nsiList, client.InNamespace(utils.NSIObjectsNamespace)); err != nil {
		return err
	}
	remaining := append([]client.Object{}, otherObjects...)
	for i := range nsiList.Items {
		remaining = append(remaining, &nsiList.Items[i])
	}
	return testutils.CleanupAndWait(ctx, c, remaining...)
}

var _ = Describe("ServiceInterfaceSet Controller — NSI path", func() {
	It("handles OVN interfaces without optional OVN configuration", func() {
		ovnSet := getServiceInterfaceSet("default", &metav1.LabelSelector{})
		ovnSet.Spec.Template.Spec.InterfaceType = dpuservicev1.InterfaceTypeOVN

		entry := buildInterfaceEntry(ovnSet, "default_ovn", "node-1")
		Expect(entry.InterfaceType).To(Equal(dpuservicev1.InterfaceTypeOVN))
		Expect(entry.OVN).To(BeNil())

		externalBridge := "br-custom"
		ovnSet.Spec.Template.Spec.OVN = &dpuservicev1.OVN{ExternalBridge: &externalBridge}
		entry = buildInterfaceEntry(ovnSet, "default_ovn", "node-1")
		Expect(entry.OVN).To(Equal(&dpuservicev1.OVN{ExternalBridge: &externalBridge}))
	})

	It("preserves PF and VF NIC selectors in NSI entries", func() {
		selector := &dpuservicev1.NICSelectorSpec{
			Type: dpuservicev1.NICSelectorTypePCI,
			PCI:  &dpuservicev1.PCISelector{Address: "0000:03:00.2"},
		}

		vfSet := getServiceInterfaceSet("default", &metav1.LabelSelector{})
		vfSet.Spec.Template.Spec.VF.NICSelector = selector
		vfEntry := buildInterfaceEntry(vfSet, "default_vf", "node-1")
		Expect(vfEntry.VF.NICSelector).To(Equal(selector))
		Expect(vfEntry.VF.NICSelector).NotTo(BeIdenticalTo(selector))

		pfSet := getServiceInterfaceSet("default", &metav1.LabelSelector{})
		pfSet.Spec.Template.Spec.InterfaceType = dpuservicev1.InterfaceTypePF
		pfSet.Spec.Template.Spec.PF.NICSelector = selector
		pfEntry := buildInterfaceEntry(pfSet, "default_pf", "node-1")
		Expect(pfEntry.PF.NICSelector).To(Equal(selector))
		Expect(pfEntry.PF.NICSelector).NotTo(BeIdenticalTo(selector))
	})

	It("copies missingRepresentorPolicy of a VF into the NSI entry", func() {
		vfSet := getServiceInterfaceSet("default", &metav1.LabelSelector{})
		Expect(buildInterfaceEntry(vfSet, "default_vf", "node-1").VF.MissingRepresentorPolicy).To(BeEmpty())

		vfSet.Spec.Template.Spec.VF.MissingRepresentorPolicy = dpuservicev1.MissingRepresentorPolicyTolerate
		Expect(buildInterfaceEntry(vfSet, "default_vf", "node-1").VF.MissingRepresentorPolicy).To(
			Equal(dpuservicev1.MissingRepresentorPolicyTolerate))
	})

	Context("When reconciling a new ServiceInterfaceSet", func() {
		var (
			cleanupObjects []client.Object
			testNS         *corev1.Namespace
		)
		BeforeEach(func() {
			cleanupObjects = []client.Object{}
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-nsi-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)
		})
		AfterEach(func() {
			Expect(cleanupNSIPathTestResources(ctx, testClient, cleanupObjects)).To(Succeed())
		})

		It("should select the NSI path and commit the mode annotation on first reconcile", func() {
			By("Creating a brand-new ServiceInterfaceSet (no pre-existing ServiceInterfaces)")
			sis := createServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{})
			cleanupObjects = append(cleanupObjects, sis)

			By("Waiting for the interface-mode annotation to be stamped as 'nsi'")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.ServiceInterfaceSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sis), got)).To(Succeed())
				g.Expect(got.Annotations).To(HaveKeyWithValue(interfaceModeAnnotation, interfaceModeNSI))
			}, timeout*3, interval).Should(Succeed())

			By("Verifying no legacy ServiceInterface objects are created")
			Consistently(func(g Gomega) {
				siList := &dpuservicev1.ServiceInterfaceList{}
				g.Expect(testClient.List(ctx, siList, client.InNamespace(testNS.Name))).To(Succeed())
				g.Expect(siList.Items).To(BeEmpty())
			}, 5*time.Second, interval).Should(Succeed())
		})

		It("should remove the entry after ResourceReleased=True is set", func() {
			By("Creating 1 matching node")
			matchLabels := map[string]string{"role": "nsi-term"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "nsi-node1", matchLabels))

			By("Creating a ServiceInterfaceSet")
			sis := createServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			cleanupObjects = append(cleanupObjects, sis)

			entryName := interfaceEntryName(testNS.Name, svcIfcSetName)

			By("Waiting for NSI entry to appear")
			Eventually(func(g Gomega) {
				nsi := nodeNSI(g, "nsi-node1")
				g.Expect(nsi.Spec.Interfaces).To(ContainElement(HaveField("Name", entryName)))
			}, timeout*3, interval).Should(Succeed())
			nsiKey := eventuallyNodeNSIKey("nsi-node1")

			By("Deselecting the node to trigger Terminating=true")
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "nsi-node1"}}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(node), node)).To(Succeed())
			patched := node.DeepCopy()
			patched.Labels = map[string]string{}
			Eventually(func() error {
				return testClient.Patch(ctx, patched, client.MergeFrom(node))
			}, timeout, interval).Should(Succeed())

			By("Waiting for Terminating=true on the entry")
			nsi := &dpuservicev1.NodeServiceInterfaces{}
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
				g.Expect(nsi.Spec.Interfaces).To(ContainElement(And(
					HaveField("Name", entryName),
					HaveField("Terminating", BeTrue()),
				)), "entry should be present and Terminating")
			}, timeout*3, interval).Should(Succeed())

			By("Verifying the entry stays Terminating and is not removed before ResourceReleased is set")
			Consistently(func(g Gomega) {
				got := &dpuservicev1.NodeServiceInterfaces{}
				g.Expect(testClient.Get(ctx, nsiKey, got)).To(Succeed())
				g.Expect(got.Spec.Interfaces).To(ContainElement(And(
					HaveField("Name", entryName),
					HaveField("Terminating", BeTrue()),
				)), "entry should remain Terminating until ResourceReleased is set")
			}, 5*time.Second, interval).Should(Succeed())

			By("Simulating the SFC reconciler setting ResourceReleased=True")
			setEntryResourceReleased(nsi, entryName)
			nsi.SetGroupVersionKind(dpuservicev1.NodeServiceInterfacesGroupVersionKind)
			nsi.SetManagedFields(nil)
			Expect(testClient.Status().Patch(ctx, nsi, client.Apply, client.ForceOwnership, client.FieldOwner("test-sfc"))).To(Succeed())

			By("Expecting the NSI to be deleted — the single entry was removed leaving it empty")
			Eventually(func(g Gomega) {
				err := testClient.Get(ctx, nsiKey, &dpuservicev1.NodeServiceInterfaces{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}, timeout*3, interval).Should(Succeed())
		})

		It("should place the entry in a new slice when the existing one is full", func() {
			By("Creating 1 matching node and a full slice (filler entries are terminating so cleanup can drain them)")
			matchLabels := map[string]string{"role": "nsi-spill"}
			nodeName := "nsi-spill-node"
			cleanupObjects = append(cleanupObjects, createNode(ctx, nodeName, matchLabels))
			full := &dpuservicev1.NodeServiceInterfaces{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testNSIName(nodeName),
					Namespace: utils.NSIObjectsNamespace,
					Labels:    map[string]string{nsiNodeLabel: nodeName, nsiTypeLabel: dpuservicev1.NSITypeSFC},
				},
				Spec: dpuservicev1.NodeServiceInterfacesSpec{Node: nodeName, Type: dpuservicev1.NSITypeSFC},
			}
			for i := range nsiMaxEntries {
				full.Spec.Interfaces = append(full.Spec.Interfaces, dpuservicev1.InterfaceEntry{
					Name:          fmt.Sprintf("filler_%d", i),
					Terminating:   true,
					InterfaceType: dpuservicev1.InterfaceTypeVF,
					VF:            &dpuservicev1.VF{VFID: i, PFID: 0},
				})
			}
			Expect(testClient.Create(ctx, full)).To(Succeed())

			By("Creating a ServiceInterfaceSet")
			sis := createServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			cleanupObjects = append(cleanupObjects, sis)
			entryName := interfaceEntryName(testNS.Name, svcIfcSetName)

			By("Expecting the entry in a new slice and the full one untouched")
			Eventually(func(g Gomega) {
				nsis := nodeNSIs(g, nodeName)
				g.Expect(nsis).To(HaveLen(2))
				g.Expect(nsis).To(ContainElement(And(
					HaveField("Name", Not(Equal(full.Name))),
					HaveField("Spec.Interfaces", ConsistOf(HaveField("Name", entryName))),
				)))
			}, timeout*3, interval).Should(Succeed())
			got := &dpuservicev1.NodeServiceInterfaces{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(full), got)).To(Succeed())
			Expect(got.Spec.Interfaces).To(HaveLen(nsiMaxEntries))
		})

		It("should keep an entry in a slice above the cap from an older release", func() {
			matchLabels := map[string]string{"role": "nsi-overfull"}
			nodeName := "nsi-overfull-node"
			cleanupObjects = append(cleanupObjects, createNode(ctx, nodeName, matchLabels))
			sis := createServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			cleanupObjects = append(cleanupObjects, sis)
			entryName := interfaceEntryName(testNS.Name, svcIfcSetName)
			nsiKey := eventuallyNodeNSIKey(nodeName)

			By("Filling the slice past the cap, as a release with a cap of 256 could have")
			fillers := &dpuservicev1.NodeServiceInterfaces{
				ObjectMeta: metav1.ObjectMeta{Name: nsiKey.Name, Namespace: nsiKey.Namespace},
				Spec:       dpuservicev1.NodeServiceInterfacesSpec{Node: nodeName, Type: dpuservicev1.NSITypeSFC},
			}
			for i := range nsiMaxEntries {
				fillers.Spec.Interfaces = append(fillers.Spec.Interfaces, dpuservicev1.InterfaceEntry{
					Name:          fmt.Sprintf("filler_%d", i),
					Terminating:   true,
					InterfaceType: dpuservicev1.InterfaceTypeVF,
					VF:            &dpuservicev1.VF{VFID: i, PFID: 0},
				})
			}
			fillers.SetGroupVersionKind(dpuservicev1.NodeServiceInterfacesGroupVersionKind)
			legacyManager := legacyNSIFieldManagerPrefix + "old_set"
			Expect(testClient.Patch(ctx, fillers, client.Apply, client.ForceOwnership, client.FieldOwner(legacyManager))).To(Succeed())

			// The controller replaces the whole entry list from its cache, without an optimistic lock. A write
			// from a cache that does not hold the fillers yet would remove them. testClient reads from that cache.
			By("Waiting until the cache of the controller holds the fillers")
			Eventually(func(g Gomega) {
				g.Expect(nodeNSI(g, nodeName).Spec.Interfaces).To(HaveLen(nsiMaxEntries + 1))
			}, timeout*3, interval).Should(Succeed())

			By("Changing the set so its entry is written again")
			got := &dpuservicev1.ServiceInterfaceSet{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sis), got)).To(Succeed())
			updated := got.DeepCopy()
			updated.Spec.Template.Labels = mergeMaps(updated.Spec.Template.Labels, map[string]string{"upgraded": "true"})
			Expect(testClient.Patch(ctx, updated, client.MergeFrom(got))).To(Succeed())

			By("Expecting the entry updated in place, no new slice and the older release's field manager gone")
			Eventually(func(g Gomega) {
				nsi := nodeNSI(g, nodeName)
				g.Expect(nsi.Name).To(Equal(nsiKey.Name))
				g.Expect(nsi.Spec.Interfaces).To(HaveLen(nsiMaxEntries + 1))
				g.Expect(nsi.Spec.Interfaces).To(ContainElement(And(
					HaveField("Name", entryName),
					HaveField("Labels", HaveKeyWithValue("upgraded", "true")),
				)))
				g.Expect(fieldManagers(nsi)).NotTo(ContainElement(legacyManager))
			}, timeout*3, interval).Should(Succeed())
		})

		It("should remove a duplicate entry the set wrote to another slice", func() {
			matchLabels := map[string]string{"role": "nsi-dup"}
			nodeName := "nsi-dup-node"
			cleanupObjects = append(cleanupObjects, createNode(ctx, nodeName, matchLabels))
			sis := createServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			cleanupObjects = append(cleanupObjects, sis)
			entryName := interfaceEntryName(testNS.Name, svcIfcSetName)

			By("Waiting for the entry in the node's slice")
			var entry dpuservicev1.InterfaceEntry
			Eventually(func(g Gomega) {
				nsi := nodeNSI(g, nodeName)
				g.Expect(nsi.Spec.Interfaces).To(ConsistOf(HaveField("Name", entryName)))
				entry = nsi.Spec.Interfaces[0]
			}, timeout*3, interval).Should(Succeed())

			By("Writing the same entry to a second slice as the set would from a stale cache")
			dup := &dpuservicev1.NodeServiceInterfaces{
				ObjectMeta: metav1.ObjectMeta{
					Name:      testNSIName(nodeName),
					Namespace: utils.NSIObjectsNamespace,
					Labels:    map[string]string{nsiNodeLabel: nodeName, nsiTypeLabel: dpuservicev1.NSITypeSFC},
				},
				Spec: dpuservicev1.NodeServiceInterfacesSpec{
					Node: nodeName, Type: dpuservicev1.NSITypeSFC,
					Interfaces: []dpuservicev1.InterfaceEntry{entry},
				},
			}
			dup.SetGroupVersionKind(dpuservicev1.NodeServiceInterfacesGroupVersionKind)
			Expect(testClient.Create(ctx, dup)).To(Succeed())

			// Both slices can be created in the same second, so which copy is kept is not asserted.
			By("Expecting one slice to keep the entry and the other, now empty, to go away")
			Eventually(func(g Gomega) {
				nsi := nodeNSI(g, nodeName)
				g.Expect(nsi.Spec.Interfaces).To(ConsistOf(HaveField("Name", entryName)))
			}, timeout*3, interval).Should(Succeed())
		})

		It("should report in RepresentorsPresent whether the representors of the NSI entries exist, without affecting Ready", func() {
			By("Creating 2 matching nodes and a ServiceInterfaceSet")
			matchLabels := map[string]string{"role": "nsi-representors"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "nsi-rep-node1", matchLabels))
			cleanupObjects = append(cleanupObjects, createNode(ctx, "nsi-rep-node2", matchLabels))
			sis := createServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			cleanupObjects = append(cleanupObjects, sis)

			entryName := interfaceEntryName(testNS.Name, svcIfcSetName)
			nsiKey1 := eventuallyNodeNSIKey("nsi-rep-node1")
			nsiKey2 := eventuallyNodeNSIKey("nsi-rep-node2")
			// The conditions of an entry as the sfc-controller writes them.
			ready := metav1.Condition{Type: string(conditions.TypeReady), Status: metav1.ConditionTrue, Reason: string(conditions.ReasonSuccess)}
			notReady := metav1.Condition{Type: string(conditions.TypeReady), Status: metav1.ConditionFalse, Reason: string(conditions.ReasonError)}
			present := metav1.Condition{Type: string(dpuservicev1.RepresentorPresent), Status: metav1.ConditionTrue, Reason: string(conditions.ReasonSuccess)}
			missing := metav1.Condition{Type: string(dpuservicev1.RepresentorPresent), Status: metav1.ConditionFalse, Reason: string(conditions.ReasonPending)}
			notChecked := metav1.Condition{Type: string(dpuservicev1.RepresentorPresent), Status: metav1.ConditionFalse, Reason: string(conditions.ReasonError)}

			By("Waiting for the NSI entries to appear")
			for _, nsiKey := range []client.ObjectKey{nsiKey1, nsiKey2} {
				Eventually(func(g Gomega) {
					nsi := &dpuservicev1.NodeServiceInterfaces{}
					g.Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
					g.Expect(nsi.Spec.Interfaces).To(ContainElement(HaveField("Name", entryName)))
				}, timeout*3, interval).Should(Succeed())
			}

			By("Expecting RepresentorsPresent to be Unknown while the entries do not report the condition")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.ServiceInterfaceSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sis), got)).To(Succeed())
				g.Expect(conditions.Get(got, conditions.TypeReady)).To(HaveField("Status", metav1.ConditionFalse))
				g.Expect(conditions.Get(got, dpuservicev1.ConditionRepresentorsPresent)).To(And(
					HaveField("Status", metav1.ConditionUnknown),
					HaveField("Reason", string(conditions.ReasonPending)),
					HaveField("Message", And(
						ContainSubstring("is not reported for the interfaces"),
						ContainSubstring(nsiKey1.Name),
						ContainSubstring(nsiKey2.Name),
					)),
				))
			}, timeout*3, interval).Should(Succeed())

			By("Reporting a missing VF representor on node2 while both entries are Ready")
			patchEntryConditions(ctx, nsiKey1, entryName, ready, present)
			patchEntryConditions(ctx, nsiKey2, entryName, ready, missing)
			Eventually(func(g Gomega) {
				got := &dpuservicev1.ServiceInterfaceSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sis), got)).To(Succeed())
				g.Expect(conditions.Get(got, conditions.TypeReady)).To(HaveField("Status", metav1.ConditionTrue))
				g.Expect(conditions.Get(got, dpuservicev1.ConditionRepresentorsPresent)).To(And(
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonPending)),
					HaveField("Message", And(
						ContainSubstring("A VF representor does not exist yet for the interfaces"),
						ContainSubstring(nsiKey2.Name),
						Not(ContainSubstring(nsiKey1.Name)),
					)),
				))
			}, timeout*3, interval).Should(Succeed())

			By("Reporting that the representor on node2 appeared, which does not change Ready of the entry")
			patchEntryConditions(ctx, nsiKey2, entryName, ready, present)
			Eventually(func(g Gomega) {
				got := &dpuservicev1.ServiceInterfaceSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sis), got)).To(Succeed())
				g.Expect(conditions.Get(got, conditions.TypeReady)).To(HaveField("Status", metav1.ConditionTrue))
				g.Expect(conditions.Get(got, dpuservicev1.ConditionRepresentorsPresent)).To(And(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Reason", string(conditions.ReasonSuccess)),
					HaveField("Message", BeEmpty()),
				))
			}, timeout*3, interval).Should(Succeed())

			By("Reporting a missing VF representor on node1 and another failure on node2, with both entries not Ready")
			patchEntryConditions(ctx, nsiKey1, entryName, notReady, missing)
			patchEntryConditions(ctx, nsiKey2, entryName, notReady, notChecked)
			Eventually(func(g Gomega) {
				got := &dpuservicev1.ServiceInterfaceSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sis), got)).To(Succeed())
				g.Expect(conditions.Get(got, conditions.TypeReady)).To(HaveField("Status", metav1.ConditionFalse))
				g.Expect(conditions.Get(got, dpuservicev1.ConditionRepresentorsPresent)).To(And(
					HaveField("Status", metav1.ConditionFalse),
					HaveField("Reason", string(conditions.ReasonError)),
					HaveField("Message", And(
						ContainSubstring("Representor check failed for the interfaces:\n* NodeServiceInterfaces "+nsiKey2.Name+", entry "+entryName),
						ContainSubstring("A VF representor does not exist yet for the interfaces:\n* NodeServiceInterfaces "+nsiKey1.Name+", entry "+entryName),
					)),
				))
			}, timeout*3, interval).Should(Succeed())
		})

		It("should report RepresentorsPresent as False with the reason Error when the NodeServiceInterfaces cannot be read", func() {
			// A failed read must not have the reason Pending: the object one level up reports a source that is False
			// with another reason than Error as a VF representor that does not exist yet.
			failingClient := interceptor.NewClient(fake.NewClientBuilder().WithScheme(testClient.Scheme()).Build(), interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return errors.New("list failed for testing")
				},
			})
			set := &dpuservicev1.ServiceInterfaceSet{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "set",
					Namespace: "default",
				},
			}
			r := &ServiceInterfaceSetReconciler{Client: failingClient}

			Expect(r.updateSummaryNSI(ctx, set)).To(MatchError(ContainSubstring("list failed for testing")))

			Expect(conditions.Get(set, dpuservicev1.ConditionRepresentorsPresent)).To(And(
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", string(conditions.ReasonError)),
				HaveField("Message", ContainSubstring("list failed for testing")),
			))
		})

		It("should isolate field managers and only delete the NSI when the last entry is removed", func() {
			By("Creating 1 node selected by both Set-A and Set-B")
			matchLabels := map[string]string{"role": "nsi-multi-fm"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "nsi-multi-fm-node", matchLabels))

			By("Creating a second namespace for Set-B")
			testNSB := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-nsi-b-"}}
			Expect(testClient.Create(ctx, testNSB)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNSB)

			entryNameA := interfaceEntryName(testNS.Name, svcIfcSetName)
			entryNameB := interfaceEntryName(testNSB.Name, svcIfcSetName)
			nsi := &dpuservicev1.NodeServiceInterfaces{}

			By("Creating Set-A and waiting for the NSI to be created at generation 1")
			setA := createServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			cleanupObjects = append(cleanupObjects, setA)
			nsiKey := eventuallyNodeNSIKey("nsi-multi-fm-node")
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
				g.Expect(nsi.Spec.Interfaces).To(ContainElement(HaveField("Name", entryNameA)))
			}, timeout*3, interval).Should(Succeed())
			Expect(nsi.Generation).To(Equal(int64(1)), "NSI should be created at generation 1")
			Expect(nsi.GetEntryStatus(entryNameA)).To(BeNil(), "Set-A entry should have no status conditions yet")

			By("Marking Set-A's entry as Ready and verifying the condition")
			setEntryReady(nsi, entryNameA)
			nsi.SetGroupVersionKind(dpuservicev1.NodeServiceInterfacesGroupVersionKind)
			nsi.SetManagedFields(nil)
			Expect(testClient.Status().Patch(ctx, nsi, client.Apply, client.ForceOwnership, client.FieldOwner("test-sfc"))).To(Succeed())
			assertConditionCurrent(nsiKey, entryNameA, conditions.TypeReady)

			By("Creating Set-B and waiting for its entry — NSI generation must increment to 2")
			setB := createServiceInterfaceSet(ctx, testNSB.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			cleanupObjects = append(cleanupObjects, setB)
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
				names := make([]string, 0, len(nsi.Spec.Interfaces))
				for _, e := range nsi.Spec.Interfaces {
					names = append(names, e.Name)
				}
				g.Expect(names).To(ContainElements(entryNameA, entryNameB))
			}, timeout*3, interval).Should(Succeed())
			Expect(nsi.Generation).To(Equal(int64(2)), "adding Set-B's entry must bump NSI to generation 2")
			Expect(nsi.GetEntryStatus(entryNameB)).To(BeNil(), "Set-B entry should have no status conditions yet")

			By("Marking Set-B's entry as Ready and verifying the condition")
			setEntryReady(nsi, entryNameB)
			nsi.SetGroupVersionKind(dpuservicev1.NodeServiceInterfacesGroupVersionKind)
			nsi.SetManagedFields(nil)
			Expect(testClient.Status().Patch(ctx, nsi, client.Apply, client.ForceOwnership, client.FieldOwner("test-sfc"))).To(Succeed())
			assertConditionCurrent(nsiKey, entryNameB, conditions.TypeReady)

			By("Deleting Set-A and waiting for its entry to become Terminating — generation must increase beyond 2")
			Expect(testClient.Delete(ctx, setA)).To(Succeed())
			Eventually(func(g Gomega) {
				got := &dpuservicev1.NodeServiceInterfaces{}
				g.Expect(testClient.Get(ctx, nsiKey, got)).To(Succeed())
				g.Expect(got.Spec.Interfaces).To(ContainElement(And(
					HaveField("Name", entryNameA),
					HaveField("Terminating", BeTrue()),
				)), "Set-A entry should be Terminating")
				nsi = got.DeepCopy()
			}, timeout*3, interval).Should(Succeed())
			Expect(nsi.Generation).To(Equal(int64(3)), "marking Set-A Terminating must bump generation to 3")

			By("Verifying the NSI stays at generation 3 — Set-A's entry must not be removed before ResourceReleased is set")
			Consistently(func(g Gomega) {
				got := &dpuservicev1.NodeServiceInterfaces{}
				g.Expect(testClient.Get(ctx, nsiKey, got)).To(Succeed())
				g.Expect(got.Generation).To(Equal(int64(3)), "NSI generation must not advance before ResourceReleased")
				g.Expect(got.Spec.Interfaces).To(ContainElement(And(
					HaveField("Name", entryNameA),
					HaveField("Terminating", BeTrue()),
				)), "Set-A's entry should remain Terminating until ResourceReleased is set")
			}, 5*time.Second, interval).Should(Succeed())

			By("Releasing Set-A's entry")
			setEntryResourceReleased(nsi, entryNameA)
			nsi.SetGroupVersionKind(dpuservicev1.NodeServiceInterfacesGroupVersionKind)
			nsi.SetManagedFields(nil)
			Expect(testClient.Status().Patch(ctx, nsi, client.Apply, client.ForceOwnership, client.FieldOwner("test-sfc"))).To(Succeed())

			By("Expecting Set-A's entry to be removed while Set-B's entry is preserved — generation must increase")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.NodeServiceInterfaces{}
				g.Expect(testClient.Get(ctx, nsiKey, got)).To(Succeed())
				names := make([]string, 0, len(got.Spec.Interfaces))
				for _, e := range got.Spec.Interfaces {
					names = append(names, e.Name)
				}
				g.Expect(names).NotTo(ContainElement(entryNameA), "Set-A's entry should be removed")
				g.Expect(names).To(ContainElement(entryNameB), "Set-B's entry should remain")
				nsi = got.DeepCopy()
			}, timeout*3, interval).Should(Succeed())
			Expect(nsi.Generation).To(Equal(int64(4)), "removing Set-A's entry must bump generation to 4")

			By("Verifying Set-A is fully deleted — its finalizer was released")
			Eventually(func(g Gomega) {
				err := testClient.Get(ctx, client.ObjectKeyFromObject(setA), &dpuservicev1.ServiceInterfaceSet{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "Set-A should be fully deleted")
			}, timeout*5, interval).Should(Succeed())

			By("Deleting Set-B and waiting for its entry — the last one — to become Terminating — generation must increase")
			Expect(testClient.Delete(ctx, setB)).To(Succeed())
			Eventually(func(g Gomega) {
				got := &dpuservicev1.NodeServiceInterfaces{}
				g.Expect(testClient.Get(ctx, nsiKey, got)).To(Succeed())
				g.Expect(got.Spec.Interfaces).To(ContainElement(And(
					HaveField("Name", entryNameB),
					HaveField("Terminating", BeTrue()),
				)), "Set-B entry should be Terminating")
				nsi = got.DeepCopy()
			}, timeout*3, interval).Should(Succeed())
			Expect(nsi.Generation).To(Equal(int64(5)), "marking Set-B Terminating must bump generation to 5")

			By("Verifying the NSI stays at generation 5 — Set-B's entry must not be removed before ResourceReleased is set")
			Consistently(func(g Gomega) {
				got := &dpuservicev1.NodeServiceInterfaces{}
				g.Expect(testClient.Get(ctx, nsiKey, got)).To(Succeed())
				g.Expect(got.Generation).To(Equal(int64(5)), "NSI generation must not advance before ResourceReleased")
				g.Expect(got.Spec.Interfaces).To(ContainElement(And(
					HaveField("Name", entryNameB),
					HaveField("Terminating", BeTrue()),
				)), "Set-B's entry should remain Terminating until ResourceReleased is set")
			}, 5*time.Second, interval).Should(Succeed())

			By("Releasing Set-B's entry — the last one")
			setEntryResourceReleased(nsi, entryNameB)
			nsi.SetGroupVersionKind(dpuservicev1.NodeServiceInterfacesGroupVersionKind)
			nsi.SetManagedFields(nil)
			Expect(testClient.Status().Patch(ctx, nsi, client.Apply, client.ForceOwnership, client.FieldOwner("test-sfc"))).To(Succeed())

			By("Expecting the NSI to be deleted now that it has no remaining entries")
			Eventually(func(g Gomega) {
				err := testClient.Get(ctx, nsiKey, &dpuservicev1.NodeServiceInterfaces{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "NSI should be deleted after its last entry is removed")
			}, timeout*3, interval).Should(Succeed())
		})

		It("should drop the per-set field managers of an older release on the next write", func() {
			matchLabels := map[string]string{"role": "nsi-upgrade"}
			nodeName := "nsi-upgrade-node"
			cleanupObjects = append(cleanupObjects, createNode(ctx, nodeName, matchLabels))
			sis := createServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			cleanupObjects = append(cleanupObjects, sis)
			entryName := interfaceEntryName(testNS.Name, svcIfcSetName)
			nsiKey := eventuallyNodeNSIKey(nodeName)

			By("Applying the entry with a per-set field manager, as an older release did")
			nsi := &dpuservicev1.NodeServiceInterfaces{}
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
				g.Expect(nsi.Spec.Interfaces).To(ConsistOf(HaveField("Name", entryName)))
			}, timeout*3, interval).Should(Succeed())
			legacy := &dpuservicev1.NodeServiceInterfaces{
				ObjectMeta: metav1.ObjectMeta{Name: nsiKey.Name, Namespace: nsiKey.Namespace},
				Spec:       nsi.Spec,
			}
			legacy.SetGroupVersionKind(dpuservicev1.NodeServiceInterfacesGroupVersionKind)
			legacyManager := legacyNSIFieldManagerPrefix + testNS.Name + "_" + svcIfcSetName
			Expect(testClient.Patch(ctx, legacy, client.Apply, client.ForceOwnership, client.FieldOwner(legacyManager))).To(Succeed())

			// The controller only drops the field managers it finds in its cache. A write from a cache that does
			// not hold the older release's field manager yet would keep it. testClient reads from that cache.
			By("Waiting until the cache of the controller holds the older release's field manager")
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
				g.Expect(fieldManagers(nsi)).To(ContainElement(legacyManager))
			}, timeout*3, interval).Should(Succeed())

			By("Changing the set so its entry is written again")
			got := &dpuservicev1.ServiceInterfaceSet{}
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sis), got)).To(Succeed())
			updated := got.DeepCopy()
			updated.Spec.Template.Labels = mergeMaps(updated.Spec.Template.Labels, map[string]string{"upgraded": "true"})
			Expect(testClient.Patch(ctx, updated, client.MergeFrom(got))).To(Succeed())

			By("Expecting the entry updated in place and the older release's field manager gone")
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
				g.Expect(nsi.Spec.Interfaces).To(ConsistOf(And(
					HaveField("Name", entryName),
					HaveField("Labels", HaveKeyWithValue("upgraded", "true")),
				)))
				g.Expect(fieldManagers(nsi)).NotTo(ContainElement(legacyManager))
			}, timeout*3, interval).Should(Succeed())
		})

		It("should not create duplicate entries when the same field manager reconciles multiple times", func() {
			By("Creating 1 matching node")
			matchLabels := map[string]string{"role": "nsi-idem"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "nsi-idem-node", matchLabels))

			By("Creating a ServiceInterfaceSet")
			sis := createServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			cleanupObjects = append(cleanupObjects, sis)

			entryName := interfaceEntryName(testNS.Name, svcIfcSetName)
			nsiKey := eventuallyNodeNSIKey("nsi-idem-node")

			By("Waiting for exactly one NSI entry to be created")
			Eventually(func(g Gomega) {
				nsi := &dpuservicev1.NodeServiceInterfaces{}
				g.Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
				count := 0
				for _, e := range nsi.Spec.Interfaces {
					if e.Name == entryName {
						count++
					}
				}
				g.Expect(count).To(Equal(1), "there should be exactly one entry for this SIS")
			}, timeout*3, interval).Should(Succeed())

			By("Triggering additional reconcile cycles by annotating the ServiceInterfaceSet")
			for i := range 3 {
				got := &dpuservicev1.ServiceInterfaceSet{}
				Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sis), got)).To(Succeed())
				updated := got.DeepCopy()
				if updated.Annotations == nil {
					updated.Annotations = map[string]string{}
				}
				updated.Annotations["test-reconcile-trigger"] = fmt.Sprintf("%d", i)
				Expect(testClient.Patch(ctx, updated, client.MergeFrom(got))).To(Succeed())
				time.Sleep(2 * interval)
			}

			By("Verifying the NSI always has exactly one entry for this ServiceInterfaceSet (SSA is idempotent)")
			Consistently(func(g Gomega) {
				nsi := &dpuservicev1.NodeServiceInterfaces{}
				g.Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
				count := 0
				for _, e := range nsi.Spec.Interfaces {
					if e.Name == entryName {
						count++
					}
				}
				g.Expect(count).To(Equal(1), "entry should appear exactly once even after multiple reconciles")
			}, 5*time.Second, interval).Should(Succeed())
		})
	})

	Context("When migrating a legacy SFC ServiceInterfaceSet", func() {
		var (
			cleanupObjects []client.Object
			testNS         *corev1.Namespace
		)
		BeforeEach(func() {
			cleanupObjects = []client.Object{}
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-nsi-mig-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)
		})
		AfterEach(func() {
			Expect(cleanupNSIPathTestResources(ctx, testClient, cleanupObjects)).To(Succeed())
		})

		It("should create NSI first, wait for Ready, then delete legacy ServiceInterface children", func() {
			By("Creating a matching node")
			matchLabels := map[string]string{"role": "nsi-mig"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "nsi-mig-node1", matchLabels))

			By("Seeding a legacy ServiceInterface child before the set exists (pre-upgrade state)")
			sis := getServiceInterfaceSet(testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			setServiceInterfaceSetModeLegacy(sis)
			cleanupObjects = append(cleanupObjects, seedLegacyServiceInterface(ctx, sis, "legacy-child", "nsi-mig-node1"))

			By("Creating the SFC ServiceInterfaceSet pre-stamped legacy")
			Expect(testClient.Create(ctx, sis)).To(Succeed())
			cleanupObjects = append(cleanupObjects, sis)

			By("Expecting annotation flipped to nsi")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.ServiceInterfaceSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sis), got)).To(Succeed())
				g.Expect(got.Annotations).To(HaveKeyWithValue(interfaceModeAnnotation, interfaceModeNSI))
			}, timeout*3, interval).Should(Succeed())

			entryName := interfaceEntryName(testNS.Name, sis.Name)
			nsiKey := eventuallyNodeNSIKey("nsi-mig-node1")

			By("Expecting an NSI entry for the node while legacy SI still exists")
			var nsi dpuservicev1.NodeServiceInterfaces
			Eventually(func(g Gomega) {
				g.Expect(testClient.Get(ctx, nsiKey, &nsi)).To(Succeed())
				g.Expect(nsi.Spec.Interfaces).To(ContainElement(HaveField("Name", entryName)))
			}, timeout*3, interval).Should(Succeed())

			Consistently(func(g Gomega) {
				list := &dpuservicev1.ServiceInterfaceList{}
				g.Expect(testClient.List(ctx, list, client.InNamespace(testNS.Name), client.MatchingLabels{
					ServiceInterfaceSetNameLabel:      sis.Name,
					ServiceInterfaceSetNamespaceLabel: sis.Namespace,
				})).To(Succeed())
				g.Expect(list.Items).NotTo(BeEmpty())
			}, time.Second, interval).Should(Succeed())

			By("Marking the NSI entry Ready")
			markEntryReady(ctx, nsiKey, entryName)

			By("Expecting legacy ServiceInterface children deleted after Ready")
			Eventually(func(g Gomega) {
				g.Expect(legacyChildNames(ctx, g, sis)).To(BeEmpty())
			}, timeout*3, interval).Should(Succeed())
		})

		It("should delete the legacy ServiceInterface of a node as soon as that node's entry is Ready", func() {
			By("Creating two matching nodes")
			matchLabels := map[string]string{"role": "nsi-mig-per-node"}
			cleanupObjects = append(cleanupObjects,
				createNode(ctx, "nsi-mig-per-node1", matchLabels),
				createNode(ctx, "nsi-mig-per-node2", matchLabels))

			By("Seeding one legacy ServiceInterface child per node before the set exists")
			sis := getServiceInterfaceSet(testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			setServiceInterfaceSetModeLegacy(sis)
			cleanupObjects = append(cleanupObjects,
				seedLegacyServiceInterface(ctx, sis, "legacy-child-1", "nsi-mig-per-node1"),
				seedLegacyServiceInterface(ctx, sis, "legacy-child-2", "nsi-mig-per-node2"))

			By("Creating the SFC ServiceInterfaceSet pre-stamped legacy")
			Expect(testClient.Create(ctx, sis)).To(Succeed())
			cleanupObjects = append(cleanupObjects, sis)

			entryName := interfaceEntryName(testNS.Name, sis.Name)
			nsiKey1 := eventuallyNodeNSIKey("nsi-mig-per-node1")
			nsiKey2 := eventuallyNodeNSIKey("nsi-mig-per-node2")

			By("Expecting an NSI entry on both nodes")
			Eventually(func(g Gomega) {
				for _, key := range []client.ObjectKey{nsiKey1, nsiKey2} {
					nsi := &dpuservicev1.NodeServiceInterfaces{}
					g.Expect(testClient.Get(ctx, key, nsi)).To(Succeed())
					g.Expect(nsi.Spec.Interfaces).To(ContainElement(HaveField("Name", entryName)))
				}
			}, timeout*3, interval).Should(Succeed())

			By("Marking only the first node's entry Ready")
			markEntryReady(ctx, nsiKey1, entryName)

			By("Expecting the first node's legacy child deleted while the second node's is kept")
			Eventually(func(g Gomega) {
				g.Expect(legacyChildNames(ctx, g, sis)).To(ConsistOf("legacy-child-2"))
			}, timeout*3, interval).Should(Succeed())
			Consistently(func(g Gomega) {
				g.Expect(legacyChildNames(ctx, g, sis)).To(ConsistOf("legacy-child-2"))
			}, time.Second, interval).Should(Succeed())

			By("Marking the second node's entry Ready")
			markEntryReady(ctx, nsiKey2, entryName)

			By("Expecting the second node's legacy child deleted too")
			Eventually(func(g Gomega) {
				g.Expect(legacyChildNames(ctx, g, sis)).To(BeEmpty())
			}, timeout*3, interval).Should(Succeed())
		})

		It("should delete a legacy ServiceInterface whose node has no NSI entry", func() {
			By("Creating one matching node and one node outside the selector")
			matchLabels := map[string]string{"role": "nsi-mig-orphan"}
			cleanupObjects = append(cleanupObjects,
				createNode(ctx, "nsi-mig-orphan-in", matchLabels),
				createNode(ctx, "nsi-mig-orphan-out", map[string]string{"role": "other"}))

			By("Seeding a legacy ServiceInterface on both nodes")
			sis := getServiceInterfaceSet(testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
			setServiceInterfaceSetModeLegacy(sis)
			cleanupObjects = append(cleanupObjects,
				seedLegacyServiceInterface(ctx, sis, "legacy-child-in", "nsi-mig-orphan-in"),
				seedLegacyServiceInterface(ctx, sis, "legacy-child-out", "nsi-mig-orphan-out"))

			By("Creating the SFC ServiceInterfaceSet pre-stamped legacy")
			Expect(testClient.Create(ctx, sis)).To(Succeed())
			cleanupObjects = append(cleanupObjects, sis)

			By("Expecting the unmatched node's child deleted without waiting for an NSI entry")
			Eventually(func(g Gomega) {
				g.Expect(legacyChildNames(ctx, g, sis)).To(ConsistOf("legacy-child-in"))
			}, timeout*3, interval).Should(Succeed())
			Consistently(func(g Gomega) {
				g.Expect(legacyChildNames(ctx, g, sis)).To(ConsistOf("legacy-child-in"))
			}, time.Second, interval).Should(Succeed())

			entryName := interfaceEntryName(testNS.Name, sis.Name)
			nsiKey := eventuallyNodeNSIKey("nsi-mig-orphan-in")

			By("Marking the selected node's entry Ready")
			Eventually(func(g Gomega) {
				nsi := &dpuservicev1.NodeServiceInterfaces{}
				g.Expect(testClient.Get(ctx, nsiKey, nsi)).To(Succeed())
				g.Expect(nsi.Spec.Interfaces).To(ContainElement(HaveField("Name", entryName)))
			}, timeout*3, interval).Should(Succeed())
			markEntryReady(ctx, nsiKey, entryName)

			By("Expecting the selected node's legacy child deleted after Ready")
			Eventually(func(g Gomega) {
				g.Expect(legacyChildNames(ctx, g, sis)).To(BeEmpty())
			}, timeout*3, interval).Should(Succeed())
		})
	})

	Context("When reconciling a legacy VPC ServiceInterfaceSet", func() {
		var (
			cleanupObjects []client.Object
			testNS         *corev1.Namespace
		)
		BeforeEach(func() {
			cleanupObjects = []client.Object{}
			testNS = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "testns-nsi-vpc-"}}
			Expect(testClient.Create(ctx, testNS)).To(Succeed())
			DeferCleanup(testClient.Delete, ctx, testNS)
		})
		AfterEach(func() {
			Expect(cleanupNSIPathTestResources(ctx, testClient, cleanupObjects)).To(Succeed())
			DeferCleanup(cleanServiceInterfaces, testNS.Name)
		})

		It("does not migrate VPC ServiceInterfaceSets stamped legacy", func() {
			By("Creating a matching node")
			matchLabels := map[string]string{"role": "nsi-vpc"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "nsi-vpc-node1", matchLabels))

			By("Creating a VPC ServiceInterfaceSet stamped legacy with an SI child")
			sis := createLegacyTypedServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels},
				dpuservicev1.InterfaceTypeVF, ptr.To("myvnet"))
			cleanupObjects = append(cleanupObjects, sis)

			Eventually(func(g Gomega) {
				list := &dpuservicev1.ServiceInterfaceList{}
				g.Expect(testClient.List(ctx, list, client.InNamespace(testNS.Name), client.MatchingLabels{
					ServiceInterfaceSetNameLabel:      sis.Name,
					ServiceInterfaceSetNamespaceLabel: sis.Namespace,
				})).To(Succeed())
				g.Expect(list.Items).To(HaveLen(1))
			}, timeout*3, interval).Should(Succeed())

			By("Expecting annotation to stay legacy")
			Consistently(func(g Gomega) {
				got := &dpuservicev1.ServiceInterfaceSet{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sis), got)).To(Succeed())
				g.Expect(got.Annotations).To(HaveKeyWithValue(interfaceModeAnnotation, interfaceModeLegacy))
			}, 5*time.Second, interval).Should(Succeed())

			By("Expecting the ServiceInterface child to remain")
			Consistently(func(g Gomega) {
				list := &dpuservicev1.ServiceInterfaceList{}
				g.Expect(testClient.List(ctx, list, client.InNamespace(testNS.Name), client.MatchingLabels{
					ServiceInterfaceSetNameLabel:      sis.Name,
					ServiceInterfaceSetNamespaceLabel: sis.Namespace,
				})).To(Succeed())
				g.Expect(list.Items).To(HaveLen(1))
			}, 5*time.Second, interval).Should(Succeed())

			By("Expecting no SFC NSI entry for the set")
			entryName := interfaceEntryName(testNS.Name, sis.Name)
			Consistently(func(g Gomega) {
				for _, nsi := range nodeNSIs(g, "nsi-vpc-node1") {
					for _, e := range nsi.Spec.Interfaces {
						g.Expect(e.Name).NotTo(Equal(entryName))
					}
				}
			}, 5*time.Second, interval).Should(Succeed())
		})

		DescribeTable("should report RepresentorsPresent as Unknown for a VPC ServiceInterfaceSet, whose representors are not checked",
			func(mode string) {
				By("Creating a matching node and a VPC ServiceInterfaceSet")
				matchLabels := map[string]string{"role": "nsi-vpc"}
				cleanupObjects = append(cleanupObjects, createNode(ctx, "nsi-vpc-node1", matchLabels))
				sis := serviceInterfaceSpec(testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels})
				sis.Spec.Template.Spec = getTypedTestServiceInterfaceSpec(dpuservicev1.InterfaceTypeVF, ptr.To("myvnet"))
				if mode == interfaceModeLegacy {
					setServiceInterfaceSetModeLegacy(sis)
				}
				Expect(testClient.Create(ctx, sis)).To(Succeed())
				cleanupObjects = append(cleanupObjects, sis)

				By("Expecting RepresentorsPresent to be Unknown, because its interface does not report whether the representor exists")
				Eventually(func(g Gomega) {
					got := &dpuservicev1.ServiceInterfaceSet{}
					g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(sis), got)).To(Succeed())
					g.Expect(got.Annotations).To(HaveKeyWithValue(interfaceModeAnnotation, mode))
					g.Expect(got.Status.NumberApplied).To(BeEquivalentTo(1))
					g.Expect(conditions.Get(got, dpuservicev1.ConditionRepresentorsPresent)).To(And(
						HaveField("Status", metav1.ConditionUnknown),
						HaveField("Reason", string(conditions.ReasonPending)),
						HaveField("Message", "The representor of an interface with a virtualNetwork is not checked."),
					))
				}, timeout*3, interval).Should(Succeed())
			},
			Entry("in legacy mode", interfaceModeLegacy),
			Entry("in NSI mode", interfaceModeNSI),
		)

		It("should not patch legacy ServiceInterfaces that are already up to date", func() {
			matchLabels := map[string]string{"role": "nsi-vpc"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "nsi-vpc-node1", matchLabels))
			sis := createLegacyTypedServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels},
				dpuservicev1.InterfaceTypeVF, ptr.To("myvnet"))
			cleanupObjects = append(cleanupObjects, sis)

			By("Waiting for the ServiceInterface to be created")
			Eventually(func(g Gomega) {
				g.Expect(legacyChildNames(ctx, g, sis)).To(HaveLen(1))
			}, timeout*3, interval).Should(Succeed())

			By("Reconciling again and expecting no ServiceInterface PATCH")
			var childPatches []string
			c, err := client.NewWithWatch(cfg, client.Options{Scheme: testClient.Scheme(), Cache: &client.CacheOptions{Reader: testClient}})
			Expect(err).NotTo(HaveOccurred())
			r := &ServiceInterfaceSetReconciler{
				Client: interceptor.NewClient(c, interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, ok := obj.(*dpuservicev1.ServiceInterfaceSet); !ok {
							childPatches = append(childPatches, client.ObjectKeyFromObject(obj).String())
						}
						return c.Patch(ctx, obj, patch, opts...)
					},
				}),
				Scheme: testClient.Scheme(),
			}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: sis.Namespace, Name: sis.Name}}
			Eventually(func(g Gomega) {
				childPatches = nil
				_, err := r.Reconcile(ctx, req)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(childPatches).To(BeEmpty())
			}, timeout, interval).Should(Succeed())
		})

		It("should restore a legacy ServiceInterface that drifted from the template", func() {
			matchLabels := map[string]string{"role": "nsi-vpc"}
			cleanupObjects = append(cleanupObjects, createNode(ctx, "nsi-vpc-node1", matchLabels))
			sis := createLegacyTypedServiceInterfaceSet(ctx, testNS.Name, &metav1.LabelSelector{MatchLabels: matchLabels},
				dpuservicev1.InterfaceTypeVF, ptr.To("myvnet"))
			cleanupObjects = append(cleanupObjects, sis)

			By("Waiting for the ServiceInterface to be created")
			var si *dpuservicev1.ServiceInterface
			Eventually(func(g Gomega) {
				var err error
				si, err = getServiceInterfaceForNode(ctx, testClient, sis, "nsi-vpc-node1")
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(si).NotTo(BeNil())
			}, timeout*3, interval).Should(Succeed())

			By("Removing a template label and changing the spec of the ServiceInterface")
			drifted := si.DeepCopy()
			delete(drifted.Labels, "color")
			drifted.Spec.VF.VFID = 7
			Expect(testClient.Patch(ctx, drifted, client.MergeFrom(si))).To(Succeed())

			By("Expecting the controller to restore the ServiceInterface")
			Eventually(func(g Gomega) {
				got := &dpuservicev1.ServiceInterface{}
				g.Expect(testClient.Get(ctx, client.ObjectKeyFromObject(si), got)).To(Succeed())
				g.Expect(got.Labels).To(HaveKeyWithValue("color", "blue"))
				g.Expect(got.Spec.VF).NotTo(BeNil())
				g.Expect(got.Spec.VF.VFID).To(Equal(0))
			}, timeout*3, interval).Should(Succeed())
		})
	})
})
