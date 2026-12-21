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

package main

import (
	"bytes"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// TestTenantServiceReadPermissions checks the rendered controller's Service access.
func TestTenantServiceReadPermissions(t *testing.T) {
	helm, err := exec.LookPath(filepath.Join("..", "..", "..", "hack", "tools", "bin", "helm"))
	if err != nil {
		helm, err = exec.LookPath("helm")
		if err != nil {
			t.Skip("helm is required to render the shipped storage permissions; run make helm")
		}
	}
	output, err := exec.CommandContext(t.Context(), helm, "template", "rbac-test",
		"../../../dpuservices/storage/chart", "--namespace", "storage-system",
		"--set", "host.snapHostController.enabled=true",
		"--set", "host.snapHostController.config.targetNamespace=dpu-storage",
		"--show-only", "templates/host_snap-host-controller.yaml").CombinedOutput()
	if err != nil {
		t.Fatalf("render storage chart: %v\n%s", err, output)
	}
	deployment := &appsv1.Deployment{}
	role := &rbacv1.ClusterRole{}
	binding := &rbacv1.ClusterRoleBinding{}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), 4096)
	for {
		var object unstructured.Unstructured
		if err := decoder.Decode(&object); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("decode rendered storage manifest: %v", err)
		}
		var target interface{}
		switch object.GetKind() {
		case "Deployment":
			target = deployment
		case "ClusterRole":
			target = role
		case "ClusterRoleBinding":
			target = binding
		default:
			continue
		}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, target); err != nil {
			t.Fatalf("decode %s: %v", object.GetKind(), err)
		}
	}
	if role.Name == "" || binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != role.Name {
		t.Fatal("storage controller must bind its rendered ClusterRole")
	}
	if !slices.ContainsFunc(binding.Subjects, func(subject rbacv1.Subject) bool {
		return subject.Kind == "ServiceAccount" && subject.Namespace == "storage-system" &&
			subject.Name == deployment.Spec.Template.Spec.ServiceAccountName
	}) {
		t.Fatal("storage role is not bound to the controller's service account")
	}
	for _, verb := range []string{"get", "list", "watch"} {
		if !slices.ContainsFunc(role.Rules, func(rule rbacv1.PolicyRule) bool {
			return slices.Contains(rule.APIGroups, "") && slices.Contains(rule.Resources, "services") &&
				slices.Contains(rule.Verbs, verb) && len(rule.ResourceNames) == 0
		}) {
			t.Errorf("storage controller cannot %s management Services for Kamaji endpoint discovery", verb)
		}
	}
}
