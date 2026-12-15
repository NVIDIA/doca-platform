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

package utils

import (
	"errors"
	"slices"
	"testing"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// TestRepresentorsPresentSummary verifies the status, the reason and the message of the RepresentorsPresent
// condition for the combinations of sources.
func TestRepresentorsPresentSummary(t *testing.T) {
	present := &metav1.Condition{Status: metav1.ConditionTrue, Reason: string(conditions.ReasonSuccess)}
	missing := &metav1.Condition{Status: metav1.ConditionFalse, Reason: string(conditions.ReasonPending)}
	failed := &metav1.Condition{Status: metav1.ConditionFalse, Reason: string(conditions.ReasonError)}
	unknown := &metav1.Condition{Status: metav1.ConditionUnknown, Reason: string(conditions.ReasonPending)}

	tests := []struct {
		name string
		// sources are the conditions by the name of their source. A nil condition is one that is not reported.
		sources     map[string]*metav1.Condition
		wantStatus  metav1.ConditionStatus
		wantReason  conditions.ConditionReason
		wantMessage string
	}{
		{
			name:       "True without sources",
			wantStatus: metav1.ConditionTrue,
			wantReason: conditions.ReasonSuccess,
		},
		{
			name:       "True if all sources are True",
			sources:    map[string]*metav1.Condition{"a": present, "b": present},
			wantStatus: metav1.ConditionTrue,
			wantReason: conditions.ReasonSuccess,
		},
		{
			name:        "False with the reason Pending if a representor is missing",
			sources:     map[string]*metav1.Condition{"b": missing, "c": present, "a": missing},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  conditions.ReasonPending,
			wantMessage: "A VF representor does not exist yet in the DPU clusters:\n* a\n* b\nIt appears once the VF is created on the host.",
		},
		{
			name:        "False with the reason Error if a source could not tell",
			sources:     map[string]*metav1.Condition{"a": failed, "b": present},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  conditions.ReasonError,
			wantMessage: "Representor check failed in the DPU clusters:\n* a",
		},
		{
			name:       "the reason Error wins over the reason Pending",
			sources:    map[string]*metav1.Condition{"a": missing, "b": failed},
			wantStatus: metav1.ConditionFalse,
			wantReason: conditions.ReasonError,
			wantMessage: "Representor check failed in the DPU clusters:\n* b\n" +
				"A VF representor does not exist yet in the DPU clusters:\n* a\nIt appears once the VF is created on the host.",
		},
		{
			name:        "Unknown if a source does not report the condition",
			sources:     map[string]*metav1.Condition{"a": nil, "b": present, "c": unknown},
			wantStatus:  metav1.ConditionUnknown,
			wantReason:  conditions.ReasonPending,
			wantMessage: "Whether the representors exist is not reported in the DPU clusters:\n* a\n* c",
		},
		{
			name: "lists at most three sources and says how many more there are",
			sources: map[string]*metav1.Condition{
				"a": missing, "b": missing, "c": missing, "d": missing, "e": missing, "f": missing, "g": missing,
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: conditions.ReasonPending,
			wantMessage: "A VF representor does not exist yet in the DPU clusters:\n* a\n* b\n* c\n... and 4 more\n" +
				"It appears once the VF is created on the host.",
		},
		{
			name:        "lists three sources without saying that there are more",
			sources:     map[string]*metav1.Condition{"a": nil, "b": nil, "c": nil},
			wantStatus:  metav1.ConditionUnknown,
			wantReason:  conditions.ReasonPending,
			wantMessage: "Whether the representors exist is not reported in the DPU clusters:\n* a\n* b\n* c",
		},
		{
			name: "lists at most three failed sources and three missing representors",
			sources: map[string]*metav1.Condition{
				"a": missing, "b": missing, "c": missing, "d": missing, "e": failed, "f": failed, "g": failed, "h": failed, "i": failed,
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: conditions.ReasonError,
			wantMessage: "Representor check failed in the DPU clusters:\n* e\n* f\n* g\n... and 2 more\n" +
				"A VF representor does not exist yet in the DPU clusters:\n* a\n* b\n* c\n... and 1 more\n" +
				"It appears once the VF is created on the host.",
		},
		{
			name:        "False wins over a source that does not report the condition",
			sources:     map[string]*metav1.Condition{"a": nil, "b": missing},
			wantStatus:  metav1.ConditionFalse,
			wantReason:  conditions.ReasonPending,
			wantMessage: "A VF representor does not exist yet in the DPU clusters:\n* b\nIt appears once the VF is created on the host.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			var summary RepresentorsPresentSummary
			for name, condition := range tt.sources {
				summary.Add(name, condition)
			}
			obj := &dpuservicev1.DPUServiceInterface{}
			summary.SetCondition(obj, RepresentorsScopeDPUClusters, nil)

			g.Expect(conditions.Get(obj, dpuservicev1.ConditionRepresentorsPresent)).To(And(
				HaveField("Status", tt.wantStatus),
				HaveField("Reason", string(tt.wantReason)),
				HaveField("Message", tt.wantMessage),
			))
		})
	}
}

// TestRepresentorsPresentSummaryError verifies that a read error sets the condition to False with the reason
// Error, whatever sources were added.
func TestRepresentorsPresentSummaryError(t *testing.T) {
	g := NewWithT(t)
	present := &metav1.Condition{Status: metav1.ConditionTrue, Reason: string(conditions.ReasonSuccess)}
	missing := &metav1.Condition{Status: metav1.ConditionFalse, Reason: string(conditions.ReasonPending)}

	// The error wins over the sources that were added, also over a missing representor.
	var summary RepresentorsPresentSummary
	summary.Add("a", present)
	summary.Add("b", missing)

	obj := &dpuservicev1.ServiceChainSet{}
	summary.SetCondition(obj, RepresentorsScopeDPUClusters, errors.New("read failed for testing"))
	g.Expect(conditions.Get(obj, dpuservicev1.ConditionRepresentorsPresent)).To(And(
		HaveField("Status", metav1.ConditionFalse),
		HaveField("Reason", string(conditions.ReasonError)),
		HaveField("Message", "Error occurred: read failed for testing"),
	))
}

// TestRepresentorsPresentSummaryAddFailed verifies that a source that could not be read sets the condition to
// False with the reason Error.
func TestRepresentorsPresentSummaryAddFailed(t *testing.T) {
	g := NewWithT(t)

	var summary RepresentorsPresentSummary
	summary.Add("a", nil)
	summary.AddFailed("b")

	obj := &dpuservicev1.ServiceChain{}
	summary.SetCondition(obj, RepresentorsScopeInterfaces, nil)
	g.Expect(conditions.Get(obj, dpuservicev1.ConditionRepresentorsPresent)).To(And(
		HaveField("Status", metav1.ConditionFalse),
		HaveField("Reason", string(conditions.ReasonError)),
		HaveField("Message", "Representor check failed for the interfaces:\n* b"),
	))
}

// TestListSources verifies the list of sources in a message: sorted, without duplicates and capped.
func TestListSources(t *testing.T) {
	tests := []struct {
		name  string
		names []string
		want  string
	}{
		{
			name:  "lists the sources sorted by name",
			names: []string{"b", "c", "a"},
			want:  "in the DPU clusters:\n* a\n* b\n* c",
		},
		{
			name:  "lists at most three sources and says how many more there are",
			names: []string{"e", "d", "c", "b", "a"},
			want:  "in the DPU clusters:\n* a\n* b\n* c\n... and 2 more",
		},
		{
			name:  "lists a source once that is given several times",
			names: []string{"a", "a", "a", "a", "b"},
			want:  "in the DPU clusters:\n* a\n* b",
		},
		{
			name:  "does not count a source that is given several times as more sources",
			names: []string{"d", "a", "c", "a", "b", "a"},
			want:  "in the DPU clusters:\n* a\n* b\n* c\n... and 1 more",
		},
		{
			name:  "lists a single source",
			names: []string{"a"},
			want:  "in the DPU clusters:\n* a",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			names := slices.Clone(tt.names)

			g.Expect(listSources("in the DPU clusters", names)).To(Equal(tt.want))
			g.Expect(names).To(Equal(tt.names), "the given names must not be reordered")
		})
	}
}

// TestRepresentorsPresentConditionFromUnstructured verifies that the RepresentorsPresent condition is read from
// the status of an unstructured object.
func TestRepresentorsPresentConditionFromUnstructured(t *testing.T) {
	object := func(conds ...map[string]any) unstructured.Unstructured {
		list := make([]any, 0, len(conds))
		for _, c := range conds {
			list = append(list, c)
		}
		return unstructured.Unstructured{Object: map[string]any{
			"kind":     "ServiceChain",
			"metadata": map[string]any{"name": "chain"},
			"status":   map[string]any{"conditions": list},
		}}
	}
	condition := func(conditionType, status, reason string) map[string]any {
		return map[string]any{"type": conditionType, "status": status, "reason": reason}
	}

	tests := []struct {
		name       string
		obj        unstructured.Unstructured
		wantStatus metav1.ConditionStatus
		wantReason conditions.ConditionReason
	}{
		{
			name:       "reads the RepresentorsPresent condition",
			obj:        object(condition("Ready", "True", "Success"), condition("RepresentorsPresent", "False", "Error")),
			wantStatus: metav1.ConditionFalse,
			wantReason: conditions.ReasonError,
		},
		{
			name:       "an object without the condition is not reported",
			obj:        object(condition("Ready", "True", "Success")),
			wantStatus: metav1.ConditionUnknown,
			wantReason: conditions.ReasonPending,
		},
		{
			name:       "an object without a status is not reported",
			obj:        unstructured.Unstructured{Object: map[string]any{"kind": "ServiceChain"}},
			wantStatus: metav1.ConditionUnknown,
			wantReason: conditions.ReasonPending,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			condition, err := RepresentorsPresentConditionFromUnstructured(tt.obj)
			g.Expect(err).ToNot(HaveOccurred())
			var summary RepresentorsPresentSummary
			summary.Add("chain", condition)
			obj := &dpuservicev1.ServiceChainSet{}
			summary.SetCondition(obj, RepresentorsScopeServiceChains, nil)

			g.Expect(conditions.Get(obj, dpuservicev1.ConditionRepresentorsPresent)).To(And(
				HaveField("Status", tt.wantStatus),
				HaveField("Reason", string(tt.wantReason)),
			))
		})
	}
}
