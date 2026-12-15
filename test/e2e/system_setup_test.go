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
	"strings"
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDPUProvisionTimeoutText(t *testing.T) {
	dpus := []provisioningv1.DPU{{
		ObjectMeta: metav1.ObjectMeta{
			Name: "dpu-0",
		},
		Status: provisioningv1.DPUStatus{
			Phase: provisioningv1.DPUClusterConfig,
			Conditions: []metav1.Condition{{
				Type:   string(provisioningv1.DPUCondDPUClusterReady),
				Status: metav1.ConditionFalse,
			}},
		},
	}}

	// RegisterTestingT configures the package Eventually. InterceptGomegaFailure
	// then catches the timeout instead of failing the test.
	RegisterTestingT(t)
	err := InterceptGomegaFailure(func() {
		Eventually(func(g Gomega) {
			g.Expect(dpus).To(HaveLen(2), "%s", dpuProvisionFailure(1, dpus))
		}).WithTimeout(30 * time.Millisecond).WithPolling(5 * time.Millisecond).Should(Succeed())
	})
	if err == nil {
		t.Fatal("expected the DPU wait to time out")
	}
	text := err.Error()
	for _, want := range []string{
		"Timed out after",
		"observed node count 1",
		string(provisioningv1.DPUClusterConfig),
		string(provisioningv1.DPUCondDPUClusterReady),
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("failure text %q missing %q", text, want)
		}
	}
}

func TestDPUProvisionFailureWithoutCondition(t *testing.T) {
	text := dpuProvisionFailure(0, []provisioningv1.DPU{{
		ObjectMeta: metav1.ObjectMeta{
			Name: "dpu-0",
		},
		Status: provisioningv1.DPUStatus{
			Phase: provisioningv1.DPUClusterConfig,
		},
	}})
	if !strings.Contains(text, "no false condition was observed") {
		t.Fatalf("failure text %q", text)
	}
	if strings.Contains(text, "is False") {
		t.Fatalf("failure text names a false condition that was not observed: %q", text)
	}
}

func TestDPUProvisionFailureReadyUnknown(t *testing.T) {
	text := dpuProvisionFailure(1, []provisioningv1.DPU{{
		ObjectMeta: metav1.ObjectMeta{
			Name: "dpu-0",
		},
		Status: provisioningv1.DPUStatus{
			Phase: provisioningv1.DPUClusterConfig,
			Conditions: []metav1.Condition{{
				Type:   string(provisioningv1.DPUCondReady),
				Status: metav1.ConditionUnknown,
			}},
		},
	}})
	for _, want := range []string{
		"observed node count 1",
		string(provisioningv1.DPUClusterConfig),
		"no false condition was observed",
		"status=Unknown",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("failure text %q missing %q", text, want)
		}
	}
	if strings.Contains(text, "is False") {
		t.Fatalf("failure text names a false condition that was not observed: %q", text)
	}
}

func TestDPUProvisionFailureSkipsProvisioned(t *testing.T) {
	text := dpuProvisionFailure(1, []provisioningv1.DPU{{
		ObjectMeta: metav1.ObjectMeta{
			Name: "dpu-0",
		},
		Status: provisioningv1.DPUStatus{
			Phase: provisioningv1.DPUClusterConfig,
			Conditions: []metav1.Condition{
				{
					Type:   string(provisioningv1.DPUCondProvisioned),
					Status: metav1.ConditionFalse,
				},
				{
					Type:   string(provisioningv1.DPUCondDPUClusterReady),
					Status: metav1.ConditionFalse,
				},
			},
		},
	}})
	want := "condition " + string(provisioningv1.DPUCondDPUClusterReady) + " is False"
	if !strings.Contains(text, want) {
		t.Fatalf("failure text %q missing %q", text, want)
	}
	if strings.Contains(text, "condition "+string(provisioningv1.DPUCondProvisioned)) {
		t.Fatalf("failure text names the Provisioned condition as the cause: %q", text)
	}
}

func TestDPUProvisionFailureEmptyList(t *testing.T) {
	text := dpuProvisionFailure(0, nil)
	if !strings.Contains(text, "no DPU was observed") {
		t.Fatalf("failure text %q", text)
	}
	if strings.Contains(text, "phase none") || strings.Contains(text, "is False") {
		t.Fatalf("failure text invents a phase or a false condition: %q", text)
	}
}

func TestDPUProvisionFailureAllReady(t *testing.T) {
	text := dpuProvisionFailure(1, []provisioningv1.DPU{{
		ObjectMeta: metav1.ObjectMeta{
			Name: "dpu-0",
		},
		Status: provisioningv1.DPUStatus{
			Phase: provisioningv1.DPUReady,
		},
	}})
	if !strings.Contains(text, "DPU phase "+string(provisioningv1.DPUReady)) {
		t.Fatalf("failure text %q", text)
	}
	if strings.Contains(text, "phase none") || strings.Contains(text, "is False") {
		t.Fatalf("failure text invents a phase or a false condition: %q", text)
	}
}

func TestDPUReadinessTimeoutText(t *testing.T) {
	dpus := []provisioningv1.DPU{{
		ObjectMeta: metav1.ObjectMeta{
			Name: "dpu-0",
		},
		Status: provisioningv1.DPUStatus{
			Phase: provisioningv1.DPUClusterConfig,
			Conditions: []metav1.Condition{{
				Type:   string(provisioningv1.DPUCondDPUClusterReady),
				Status: metav1.ConditionFalse,
			}},
		},
	}}

	RegisterTestingT(t)
	err := InterceptGomegaFailure(func() {
		Eventually(func(g Gomega) {
			readyErr := dpusReady(nil, dpus, len(dpus))
			g.Expect(readyErr).To(Succeed(), "%s", dpuProvisionFailure(len(dpus), dpus))
		}).WithTimeout(30 * time.Millisecond).WithPolling(5 * time.Millisecond).Should(Succeed())
	})
	if err == nil {
		t.Fatal("expected the DPU readiness wait to time out")
	}
	text := err.Error()
	for _, want := range []string{
		"Timed out after",
		"DPU dpu-0 is not ready",
		"observed node count 1",
		string(provisioningv1.DPUClusterConfig),
		"condition " + string(provisioningv1.DPUCondDPUClusterReady) + " is False",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("failure text %q missing %q", text, want)
		}
	}
}
