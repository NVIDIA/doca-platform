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
	"flag"
	"reflect"
	"strings"
	"testing"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	internalutils "github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/test/e2e/cleanup"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// TestReadExistingOperatorConfig checks that reuse reads without changing the installed config.
func TestReadExistingOperatorConfig(t *testing.T) {
	s := runtime.NewScheme()
	if err := operatorv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	existing := &operatorv1.DPFOperatorConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      configName,
			Namespace: dpfOperatorSystemNamespace,
			Labels:    map[string]string{"owner": "lab"},
		},
		Spec: operatorv1.DPFOperatorConfigSpec{
			DeploymentMode: operatorv1.DeploymentModeZeroTrust,
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(existing).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
			t.Fatal("reuse must not create resources")
			return nil
		},
		Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
			t.Fatal("reuse must not update resources")
			return nil
		},
		Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
			t.Fatal("reuse must not delete resources")
			return nil
		},
	}).Build()
	got, err := internalutils.GetDPFOperatorConfig(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Spec, existing.Spec) || !reflect.DeepEqual(got.Labels, existing.Labels) {
		t.Fatal("reuse changed the installed configuration")
	}
	// An unchanged configuration must retain its absent policy; runtime code supplies IPv4.
	if got.Spec.Networking != nil || got.Spec.Networking.GetIPFamilyPolicy() != operatorv1.IPFamilyPolicyIPv4 {
		t.Fatal("reuse must not default stored fields")
	}
}

// TestReuseDoesNotRequireProvisioningCredentials checks reuse flag validation without provisioning.
func TestReuseDoesNotRequireProvisioningCredentials(t *testing.T) {
	g := NewWithT(t)
	labelFilter := flag.Lookup("ginkgo.label-filter")
	g.Expect(labelFilter).NotTo(BeNil())
	savedFilter := labelFilter.Value.String()
	t.Cleanup(func() {
		g.Expect(labelFilter.Value.Set(savedFilter)).To(Succeed())
	})
	g.Expect(labelFilter.Value.Set(Domain.ZeroTrust)).To(Succeed())

	savedConf, savedFlags := conf, cleanupFlags
	t.Cleanup(func() { conf, cleanupFlags = savedConf, savedFlags })
	cleanupFlags = &cleanup.CleanupFlags{}
	conf = &config{ReuseExistingCluster: true}
	validateFlags()
	if !reuseExistingDeployment() {
		t.Fatal("reuse config did not select the shared reuse path")
	}
	conf.ReuseExistingCluster = false
	g.Expect(validateFlags).To(PanicWith(ContainSubstring("ZeroTrust requires `nodeRebootConfigMap`")))
}

// TestReuseRejectsStaleCleanup prevents reuse from deleting the installed deployment.
func TestReuseRejectsStaleCleanup(t *testing.T) {
	savedConf, savedFlags := conf, cleanupFlags
	t.Cleanup(func() { conf, cleanupFlags = savedConf, savedFlags })
	conf = &config{ReuseExistingCluster: true}
	cleanupFlags = &cleanup.CleanupFlags{CleanupStale: true}
	defer func() {
		failure := recover()
		message, ok := failure.(string)
		if !ok || !strings.Contains(message, "e2e.cleanup.stale") {
			t.Fatalf("expected stale-cleanup rejection, got %v", failure)
		}
	}()
	validateFlags()
}
