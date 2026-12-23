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

package crdupgrade_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// newDefaults lists, per kind, the fields that the current CRDs default and the previous
// release's CRDs didn't, with the value an object stored by the previous release reads back
// with. A commit that adds a defaulted field to one of these kinds adds it here. Write numbers
// as int64.
var newDefaults = map[string]map[string]any{}

// probeField is a test-only top-level field added to every current CRD. A strict request that
// sets it fails with an unknown-field error until the API server serves the current schema,
// which shows when the upgrade has taken effect.
const probeField = "crdUpgradeTestProbe"

// upgradeLabel is the label the test writes through the current Go types.
const upgradeLabel = "crd-upgrade-test"

var _ = Describe("CRD upgrade from the previous release", Ordered, func() {
	// stored holds each object as the API server stored it with the previous release's CRDs.
	var stored []*unstructured.Unstructured
	// emptyVIP is a DPUCluster the previous release stored with an empty keepalived.vip, which its
	// schema allowed. The current Go types drop the empty value on a full update, as the
	// controllers' finalizer writes do, so it is kept out of stored, whose spec values must all
	// survive.
	var emptyVIP *unstructured.Unstructured

	BeforeAll(func() {
		By("creating objects with the previous release's CRDs")
		objects := readObjects(filepath.Join("testdata", "previous-release-objects.yaml"))
		// The previous schema accepted unmasked and invalid pod ranges. New
		// validation must not prevent metadata or status writes to those objects.
		for i, podCIDR := range []string{"10.244.0.1/14", "legacy-invalid-cidr", "10.244.0.0/014"} {
			legacy := objects[0].DeepCopy()
			legacy.SetName(fmt.Sprintf("legacy-flannel-%d", i))
			Expect(unstructured.SetNestedField(legacy.Object, podCIDR, "spec", "flannel", "podCIDR")).To(Succeed())
			objects = append(objects, legacy)
		}
		var legacyVIP *unstructured.Unstructured
		for _, obj := range objects {
			if obj.GetKind() == "DPUCluster" && obj.GetName() == "dpu-cplane-tenant1" {
				legacyVIP = obj.DeepCopy()
				legacyVIP.SetName("legacy-empty-vip")
				Expect(unstructured.SetNestedField(legacyVIP.Object, "", "spec", "clusterEndpoint", "keepalived", "vip")).To(Succeed())
			}
		}
		Expect(legacyVIP).NotTo(BeNil())
		createNamespaces(objects)
		for _, obj := range objects {
			stored = append(stored, createAsStored(obj))
		}
		emptyVIP = createAsStored(legacyVIP)

		By("installing the current CRDs")
		installCurrentCRDs(stored)
	})

	It("reads every object unchanged, apart from the new defaults", func() {
		for _, old := range stored {
			Expect(changes(old, read(old), newDefaults[old.GetKind()])).To(BeEmpty(), keyOf(old))
		}
	})

	It("accepts a label written through the current Go types, and keeps every spec value", func() {
		for _, old := range stored {
			obj, err := testClient.Scheme().New(old.GroupVersionKind())
			Expect(err).NotTo(HaveOccurred(), keyOf(old))
			typed, ok := obj.(client.Object)
			Expect(ok).To(BeTrue(), keyOf(old))
			Expect(testClient.Get(ctx, client.ObjectKeyFromObject(old), typed)).To(Succeed(), keyOf(old))

			labels := typed.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels[upgradeLabel] = "true"
			typed.SetLabels(labels)
			Expect(testClient.Update(ctx, typed)).To(Succeed(), keyOf(old))

			Expect(lostValues(old, read(old), "spec")).To(BeEmpty(), keyOf(old))
		}
	})

	It("accepts a status update", func() {
		for _, old := range stored {
			current := read(old)
			changeStatus(current)
			Expect(testClient.Status().Update(ctx, current)).To(Succeed(), keyOf(old))
		}
	})

	It("accepts a full update of a DPUCluster stored with an empty vip", func() {
		obj, err := testClient.Scheme().New(emptyVIP.GroupVersionKind())
		Expect(err).NotTo(HaveOccurred())
		typed, ok := obj.(client.Object)
		Expect(ok).To(BeTrue())
		Expect(testClient.Get(ctx, client.ObjectKeyFromObject(emptyVIP), typed)).To(Succeed())
		typed.SetLabels(map[string]string{upgradeLabel: "true"})
		Expect(testClient.Update(ctx, typed)).To(Succeed())
	})

	It("preserves unchanged legacy pod ranges but validates replacements", func() {
		for _, name := range []string{"legacy-flannel-0", "legacy-flannel-2"} {
			current := &unstructured.Unstructured{}
			current.SetAPIVersion("operator.dpu.nvidia.com/v1alpha1")
			current.SetKind("DPFOperatorConfig")
			Expect(testClient.Get(ctx, client.ObjectKey{Namespace: "zero-trust", Name: name}, current)).To(Succeed())
			Expect(unstructured.SetNestedField(current.Object, int64(1400), "spec", "networking", "controlPlaneMTU")).To(Succeed())
			Expect(testClient.Update(ctx, current)).To(Succeed())

			Expect(unstructured.SetNestedField(current.Object, "10.244.0.2/14", "spec", "flannel", "podCIDR")).To(Succeed())
			Expect(testClient.Update(ctx, current)).To(MatchError(ContainSubstring("canonical IPv4 CIDR")))
			Expect(unstructured.SetNestedField(current.Object, "10.244.0.0/14", "spec", "flannel", "podCIDR")).To(Succeed())
			Expect(testClient.Update(ctx, current)).To(Succeed())
			for _, invalid := range []string{"10.244.0.1/14", "10.244.0.0/014"} {
				Expect(unstructured.SetNestedField(current.Object, invalid, "spec", "flannel", "podCIDR")).To(Succeed())
				Expect(testClient.Update(ctx, current)).To(MatchError(ContainSubstring("canonical IPv4 CIDR")))
			}
		}
	})
})

// readObjects returns the objects of a multi-document YAML file.
func readObjects(path string) []*unstructured.Unstructured {
	f, err := os.Open(path)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = f.Close() }()

	decoder := utilyaml.NewYAMLOrJSONDecoder(f, 4096)
	var objects []*unstructured.Unstructured
	for {
		obj := &unstructured.Unstructured{}
		err := decoder.Decode(&obj.Object)
		if errors.Is(err, io.EOF) {
			break
		}
		Expect(err).NotTo(HaveOccurred(), path)
		if len(obj.Object) > 0 {
			objects = append(objects, obj)
		}
	}
	Expect(objects).NotTo(BeEmpty(), path)
	return objects
}

// createNamespaces creates the namespaces of objects.
func createNamespaces(objects []*unstructured.Unstructured) {
	created := map[string]struct{}{}
	for _, obj := range objects {
		namespace := obj.GetNamespace()
		if _, done := created[namespace]; namespace == "" || done {
			continue
		}
		Expect(testClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
		created[namespace] = struct{}{}
	}
}

// createAsStored creates obj, writes its status block through the status subresource, and
// returns the object as the API server stores it.
func createAsStored(obj *unstructured.Unstructured) *unstructured.Unstructured {
	status, hasStatus, err := unstructured.NestedFieldCopy(obj.Object, "status")
	Expect(err).NotTo(HaveOccurred(), keyOf(obj))
	unstructured.RemoveNestedField(obj.Object, "status")

	Expect(testClient.Create(ctx, obj)).To(Succeed(), keyOf(obj))
	if hasStatus {
		Expect(unstructured.SetNestedField(obj.Object, status, "status")).To(Succeed(), keyOf(obj))
		Expect(testClient.Status().Update(ctx, obj)).To(Succeed(), keyOf(obj))
	}
	return read(obj)
}

// installCurrentCRDs replaces the previous release's CRDs with the current ones, each with
// probeField, and waits until the API server serves the current schema for every kind of objects.
func installCurrentCRDs(objects []*unstructured.Unstructured) {
	options := envtest.CRDInstallOptions{
		Paths:              []string{filepath.Join("..", "..", "deploy", "charts", "dpf-operator", "templates", "crds")},
		ErrorIfPathMissing: true,
	}
	Expect(envtest.ReadCRDFiles(&options)).To(Succeed())
	for _, crd := range options.CRDs {
		addProbeField(crd)
	}
	_, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: options.CRDs})
	Expect(err).NotTo(HaveOccurred())

	probed := map[string]struct{}{}
	for _, obj := range objects {
		if _, done := probed[obj.GetKind()]; done {
			continue
		}
		Eventually(func() error { return probe(obj) }).WithTimeout(30*time.Second).Should(Succeed(), keyOf(obj))
		probed[obj.GetKind()] = struct{}{}
	}
}

// addProbeField adds probeField to the schema of every version of crd.
func addProbeField(crd *apiextensionsv1.CustomResourceDefinition) {
	for i := range crd.Spec.Versions {
		schema := crd.Spec.Versions[i].Schema
		if schema == nil || schema.OpenAPIV3Schema == nil {
			continue
		}
		if schema.OpenAPIV3Schema.Properties == nil {
			schema.OpenAPIV3Schema.Properties = map[string]apiextensionsv1.JSONSchemaProps{}
		}
		schema.OpenAPIV3Schema.Properties[probeField] = apiextensionsv1.JSONSchemaProps{Type: "string"}
	}
}

// probe returns nil once the API server serves the kind of obj with the current schema. It
// sends a strict dry-run patch that sets probeField. With the previous schema the patch fails
// with an unknown-field error. With the current schema it succeeds, or the current rules reject
// obj as invalid; the specs then report why. Any other error, for example a timeout, proves
// neither, so the caller tries again.
func probe(obj *unstructured.Unstructured) error {
	patch := client.RawPatch(types.MergePatchType, []byte(fmt.Sprintf(`{%q:"set"}`, probeField)))
	err := testClient.Patch(ctx, obj.DeepCopy(), patch, client.DryRunAll, client.FieldValidation("Strict"))
	switch {
	case err == nil:
		return nil
	case strings.Contains(err.Error(), probeField):
		return err
	case apierrors.IsInvalid(err):
		return nil
	default:
		return err
	}
}

// read returns the object the API server serves for obj.
func read(obj *unstructured.Unstructured) *unstructured.Unstructured {
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(obj.GroupVersionKind())
	Expect(testClient.Get(ctx, client.ObjectKeyFromObject(obj), current)).To(Succeed(), keyOf(obj))
	return current
}

// changes lists every difference between an object read before and after the upgrade, except
// the new fields in allowed, which maps a path to the default value it must have.
func changes(old, current *unstructured.Unstructured, allowed map[string]any) []string {
	oldValues, currentValues := leaves(old.Object), leaves(current.Object)
	var diffs []string
	for path, oldValue := range oldValues {
		currentValue, ok := currentValues[path]
		switch {
		case !ok:
			diffs = append(diffs, fmt.Sprintf("%s: removed, was %v", path, oldValue))
		case !reflect.DeepEqual(currentValue, oldValue):
			diffs = append(diffs, fmt.Sprintf("%s: %v, was %v", path, currentValue, oldValue))
		}
	}
	for path, currentValue := range currentValues {
		if _, ok := oldValues[path]; ok {
			continue
		}
		if want, ok := allowed[path]; ok && reflect.DeepEqual(currentValue, want) {
			continue
		}
		diffs = append(diffs, fmt.Sprintf("%s: %v, new", path, currentValue))
	}
	sort.Strings(diffs)
	return diffs
}

// lostValues lists every value under the top-level field prefix that old has and current
// doesn't have, or has with another value.
func lostValues(old, current *unstructured.Unstructured, prefix string) []string {
	currentValues := leaves(current.Object)
	var lost []string
	for path, oldValue := range leaves(old.Object) {
		if !strings.HasPrefix(path, prefix+".") {
			continue
		}
		if currentValue, ok := currentValues[path]; !ok || !reflect.DeepEqual(currentValue, oldValue) {
			lost = append(lost, fmt.Sprintf("%s: %v, was %v", path, currentValue, oldValue))
		}
	}
	sort.Strings(lost)
	return lost
}

// leaves maps the dotted path of every value in a JSON object to the value. Lists and empty
// objects count as values; they aren't walked.
func leaves(object map[string]any) map[string]any {
	out := map[string]any{}
	var walk func(path string, value any)
	walk = func(path string, value any) {
		fields, ok := value.(map[string]any)
		if !ok || len(fields) == 0 {
			out[path] = value
			return
		}
		for key, child := range fields {
			if path == "" {
				walk(key, child)
			} else {
				walk(path+"."+key, child)
			}
		}
	}
	walk("", object)
	return out
}

// changeStatus makes a small status change of the kind a controller writes: a new condition,
// or, for DPUDiscovery, whose status has no conditions, one more found DPU.
func changeStatus(obj *unstructured.Unstructured) {
	if obj.GetKind() == "DPUDiscovery" {
		found, _, err := unstructured.NestedInt64(obj.Object, "status", "foundDPUs")
		Expect(err).NotTo(HaveOccurred(), keyOf(obj))
		Expect(unstructured.SetNestedField(obj.Object, found+1, "status", "foundDPUs")).To(Succeed(), keyOf(obj))
		return
	}
	conditions, _, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	Expect(err).NotTo(HaveOccurred(), keyOf(obj))
	conditions = append(conditions, map[string]any{
		"type":               "CRDUpgradeTest",
		"status":             string(metav1.ConditionTrue),
		"reason":             "Upgraded",
		"message":            "written after the CRD upgrade",
		"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
	})
	Expect(unstructured.SetNestedSlice(obj.Object, conditions, "status", "conditions")).To(Succeed(), keyOf(obj))
}

// keyOf names obj in failure messages.
func keyOf(obj *unstructured.Unstructured) string {
	return fmt.Sprintf("%s %s/%s", obj.GetKind(), obj.GetNamespace(), obj.GetName())
}
