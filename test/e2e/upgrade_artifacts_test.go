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
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// upgradeArtifactsFile returns the on-disk path for the snapshot identified
// by key. Files live one level above artifactsDir so all phases in a run
// share the same parent and later phases can read earlier ones.
func upgradeArtifactsFile(key string) string {
	return filepath.Join(artifactsDir, "..", "upgrade-artifacts-"+key+".json")
}

// artifactWait settles the live cluster before a snapshot is captured —
// typically blocking until the hop has converged, so the file records its end
// state rather than a moment mid-flight.
type artifactWait func(ctx context.Context)

// artifactCheck checks a property of an upgrade hop that identity comparison
// cannot express, for example inventory continuity across a kind the hop
// migrates. It sees the raw snapshots, before any normalize rewrites them.
type artifactCheck func(before, after []map[string]interface{})

// artifactNormalize rewrites both snapshots so identity comparison can run
type artifactNormalize func(before, after *[]map[string]interface{})

// artifactCapture is how a phase takes a snapshot. Waits run even when this
// capture has no comparison: the file on disk still has to be the end state.
type artifactCapture struct {
	waits []artifactWait
}

// artifactCompare is how a phase compares two snapshots. Empty checks and
// normalizes means field-for-field identity on every captured kind.
type artifactCompare struct {
	checks     []artifactCheck
	normalizes []artifactNormalize
}

// collectArtifacts writes a snapshot of all tracked objects (DPUs,
// DPUDeployment-owned DPUServices, DPUServiceChains, DPUSets,
// DPUServiceInterfaces, plus DPU-cluster-side ServiceChains, ServiceInterfaces,
// and service Pods) to filePath as JSON.
func collectArtifacts(filePath string) {
	By("Collecting artifacts to: " + filePath)
	Expect(os.MkdirAll(filepath.Dir(filePath), 0755)).To(Succeed())

	allArtifacts := make([]map[string]interface{}, 0)

	By("Capturing DPU artifacts")
	dpuList := &provisioningv1.DPUList{}
	Expect(input.client.List(ctx, dpuList, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
	allArtifacts = append(allArtifacts, extractArtifacts(ToClientObjectSlice(dpuList.Items))...)

	By("Capturing DPUService artifacts with owned-by-dpudeployment label")
	dpuServiceList := &dpuservicev1.DPUServiceList{}
	Expect(input.client.List(ctx, dpuServiceList,
		client.InNamespace(dpfOperatorSystemNamespace),
		client.HasLabels{dpuservicev1.ParentDPUDeploymentNameLabel})).To(Succeed())
	allArtifacts = append(allArtifacts, extractArtifacts(ToClientObjectSlice(dpuServiceList.Items))...)

	By("Capturing DPUServiceChain artifacts")
	dpuServiceChainList := &dpuservicev1.DPUServiceChainList{}
	Expect(input.client.List(ctx, dpuServiceChainList, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
	allArtifacts = append(allArtifacts, extractArtifacts(ToClientObjectSlice(dpuServiceChainList.Items))...)

	By("Capturing DPUSet artifacts")
	dpuSetList := &provisioningv1.DPUSetList{}
	Expect(input.client.List(ctx, dpuSetList, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
	allArtifacts = append(allArtifacts, extractArtifacts(ToClientObjectSlice(dpuSetList.Items))...)

	By("Capturing DPUServiceInterface artifacts")
	dpuServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
	Expect(input.client.List(ctx, dpuServiceInterfaceList, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
	allArtifacts = append(allArtifacts, extractArtifacts(ToClientObjectSlice(dpuServiceInterfaceList.Items))...)

	By("Capturing ServiceChain artifacts from DPU cluster")
	serviceChainList := &dpuservicev1.ServiceChainList{}
	Expect(dpuClusterClient[0].List(ctx, serviceChainList)).To(Succeed())
	allArtifacts = append(allArtifacts, extractArtifacts(ToClientObjectSlice(serviceChainList.Items))...)

	By("Capturing ServiceInterface artifacts from DPU cluster")
	serviceInterfaceList := &dpuservicev1.ServiceInterfaceList{}
	Expect(dpuClusterClient[0].List(ctx, serviceInterfaceList)).To(Succeed())
	allArtifacts = append(allArtifacts, extractArtifacts(ToClientObjectSlice(serviceInterfaceList.Items))...)

	By("Capturing NodeServiceInterfaces artifacts from DPU cluster")
	// Tolerate an install-phase release that does not serve this kind.
	nodeServiceInterfaceList := &dpuservicev1.NodeServiceInterfacesList{}
	switch err := dpuClusterClient[0].List(ctx, nodeServiceInterfaceList); {
	case err == nil:
		allArtifacts = append(allArtifacts, extractArtifacts(ToClientObjectSlice(nodeServiceInterfaceList.Items))...)
	case meta.IsNoMatchError(err) || apierrors.IsNotFound(err):
		By("Skipping NodeServiceInterfaces: kind not served by this release")
	default:
		Expect(err).ToNot(HaveOccurred())
	}

	By("Capturing Pod artifacts from DPU cluster with service label but not system component label")
	podList := &corev1.PodList{}
	hasServiceLabelReq, reqErr := labels.NewRequirement(dpuservicev1.DPFServiceIDLabelKey, selection.Exists, nil)
	Expect(reqErr).ToNot(HaveOccurred())
	notSystemComponentReq, reqErr := labels.NewRequirement(operatorv1.DPFComponentLabelKey, selection.DoesNotExist, nil)
	Expect(reqErr).ToNot(HaveOccurred())
	podSelector := labels.NewSelector().Add(*hasServiceLabelReq, *notSystemComponentReq)
	Expect(dpuClusterClient[0].List(ctx, podList, &client.MatchingLabelsSelector{Selector: podSelector})).To(Succeed())
	allArtifacts = append(allArtifacts, extractArtifacts(ToClientObjectSlice(podList.Items))...)

	artifactData, err := json.MarshalIndent(allArtifacts, "", "  ")
	Expect(err).ToNot(HaveOccurred())

	By("Writing artifacts to: " + filePath)
	Expect(os.WriteFile(filePath, artifactData, 0644)).To(Succeed())
}

// getArtifacts reads a snapshot previously written by collectArtifacts.
func getArtifacts(filePath string) []map[string]interface{} {
	By("Reading artifacts from: " + filePath)
	data, err := os.ReadFile(filePath)
	Expect(err).ToNot(HaveOccurred())

	var artifacts []map[string]interface{}
	Expect(json.Unmarshal(data, &artifacts)).To(Succeed())
	return artifacts
}

// compareArtifactSnapshots asserts the two prepared snapshots match (modulo
// sorting). The phaseDescription is used in assertion messages.
func compareArtifactSnapshots(prev, curr []map[string]interface{}, phaseDescription string) {
	Expect(curr).To(HaveLen(len(prev)),
		"Number of tracked objects should be unchanged after %s upgrade", phaseDescription)
	sort.Slice(prev, func(i, j int) bool { return fmt.Sprintf("%v", prev[i]) < fmt.Sprintf("%v", prev[j]) })
	sort.Slice(curr, func(i, j int) bool { return fmt.Sprintf("%v", curr[i]) < fmt.Sprintf("%v", curr[j]) })
	Expect(curr).To(BeComparableTo(prev),
		"Object artifacts should be identical — no reprovisioning expected during %s upgrade", phaseDescription)
}

// normalizeDPUSetApplyOnLabelChange excuses the DPUSet change made by dropping the deprecated
// applyOnLabelChange CRD default. A stored false is no longer re-stamped, so the field is absent after the
// upgrade and the DPUSet generation is bumped with it. Readers treat absent and false the same, so an absent
// field is read as false. The generation is excused only when the rest of the spec is otherwise identical,
// so any other DPUSet change still fails the comparison.
func normalizeDPUSetApplyOnLabelChange(before, after *[]map[string]any) {
	beforeByName := map[string]map[string]any{}
	for _, a := range *before {
		if a["kind"] == "DPUSet" {
			beforeByName[fmt.Sprint(a["name"])] = a
		}
	}
	for _, a := range *after {
		if a["kind"] != "DPUSet" {
			continue
		}
		b, ok := beforeByName[fmt.Sprint(a["name"])]
		if !ok {
			continue
		}
		// NoCopy returns the live map, so the write below lands in the snapshot.
		nodeEffectOf := func(obj map[string]any) map[string]any {
			v, found, err := unstructured.NestedFieldNoCopy(obj, "spec", "dpuTemplate", "spec", "nodeEffect")
			if err != nil || !found {
				return nil
			}
			m, _ := v.(map[string]any)
			return m
		}
		beforeNodeEffect := nodeEffectOf(b)
		afterNodeEffect := nodeEffectOf(a)
		if beforeNodeEffect == nil || afterNodeEffect == nil {
			continue
		}
		// Only a stored false is excused. A stored true, or any other value, must still match exactly.
		if v, set := beforeNodeEffect["applyOnLabelChange"]; !set || v != false {
			continue
		}
		// Only a dropped field is excused. A field still present is compared as-is, so a generation bump
		// without the field being dropped still fails.
		if _, set := afterNodeEffect["applyOnLabelChange"]; set {
			continue
		}
		afterNodeEffect["applyOnLabelChange"] = false
		if reflect.DeepEqual(b["spec"], a["spec"]) {
			a["generation"] = b["generation"]
		}
	}
}

// ToClientObjectSlice converts a slice of concrete Kubernetes objects to []client.Object.
// T is the value type (e.g., DPU), but *T must implement client.Object.
func ToClientObjectSlice[T any](in []T) []client.Object {
	out := make([]client.Object, len(in))
	for i := range in {
		out[i] = any(&in[i]).(client.Object)
	}
	return out
}

// extractArtifacts extracts the GVK, name, namespace, UID, generation, and
// spec of each object — the stable subset we care about for upgrade
// comparison. All other fields (status, volatile metadata) are excluded.
// GVK is resolved via the scheme because List calls do not populate TypeMeta
// on individual items.
func extractArtifacts(objects []client.Object) []map[string]interface{} {
	artifacts := make([]map[string]interface{}, 0, len(objects))
	for _, obj := range objects {
		data, err := json.Marshal(obj)
		Expect(err).ToNot(HaveOccurred())
		var m map[string]interface{}
		Expect(json.Unmarshal(data, &m)).To(Succeed())
		// Resolve GVK from the scheme — TypeMeta is not set on items from List calls.
		gvks, _, err := scheme.Scheme.ObjectKinds(obj)
		Expect(err).ToNot(HaveOccurred())
		Expect(gvks).ToNot(BeEmpty())
		artifact := map[string]interface{}{
			"apiVersion": gvks[0].GroupVersion().String(),
			"kind":       gvks[0].Kind,
			"name":       obj.GetName(),
			"namespace":  obj.GetNamespace(),
			"uid":        string(obj.GetUID()),
			"generation": obj.GetGeneration(),
			"spec":       m["spec"],
		}
		artifacts = append(artifacts, artifact)
	}
	return artifacts
}
