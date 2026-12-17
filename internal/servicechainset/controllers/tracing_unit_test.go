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
	"testing"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/internal/utils/tracing"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testTraceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

// tracedReconcileContext turns tracing on for the test and returns the context of a reconcile whose
// object arrived with testTraceparent.
func tracedReconcileContext(t *testing.T) context.Context {
	t.Helper()
	t.Cleanup(tracing.EnableForTest())
	parent := &dpuservicev1.ServiceChainSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "parent",
			Namespace:   "ns",
			Annotations: map[string]string{tracing.TraceParentAnnotation: testTraceparent},
		},
	}
	ctx, endSpan := tracing.ReconcileSpan(context.Background(), "test", parent)
	endSpan(nil)
	return ctx
}

// tracingTestClient returns a fake client with the node index the ServiceChainSet reconciler lists by.
func tracingTestClient(t *testing.T) client.Client {
	t.Helper()
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(dpuservicev1.AddToScheme(scheme)).To(Succeed())
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithIndex(&dpuservicev1.ServiceChain{}, nodeFieldKey, func(o client.Object) []string {
			return []string{*o.(*dpuservicev1.ServiceChain).Spec.Node}
		}).
		Build()
}

func TestServiceChainSetCreateOrUpdateChildPropagatesTraceContext(t *testing.T) {
	g := NewWithT(t)
	c := tracingTestClient(t)
	r := &ServiceChainSetReconciler{Client: c}
	set := &dpuservicev1.ServiceChainSet{ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "ns"}}

	g.Expect(r.createOrUpdateChild(tracedReconcileContext(t), set, "node-1")).To(Succeed())

	serviceChains := &dpuservicev1.ServiceChainList{}
	g.Expect(c.List(context.Background(), serviceChains, client.InNamespace("ns"))).To(Succeed())
	g.Expect(serviceChains.Items).To(HaveLen(1))
	g.Expect(serviceChains.Items[0].Annotations).To(HaveKeyWithValue(tracing.GeneratedTraceParentAnnotation, testTraceparent))
}

func TestServiceChainSetCreateOrUpdateChildWritesNoTraceContextWithoutUpstream(t *testing.T) {
	t.Cleanup(tracing.EnableForTest())
	g := NewWithT(t)
	c := tracingTestClient(t)
	r := &ServiceChainSetReconciler{Client: c}
	set := &dpuservicev1.ServiceChainSet{ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "ns"}}

	g.Expect(r.createOrUpdateChild(context.Background(), set, "node-1")).To(Succeed())

	serviceChains := &dpuservicev1.ServiceChainList{}
	g.Expect(c.List(context.Background(), serviceChains, client.InNamespace("ns"))).To(Succeed())
	g.Expect(serviceChains.Items).To(HaveLen(1))
	g.Expect(serviceChains.Items[0].Annotations).ToNot(HaveKey(tracing.GeneratedTraceParentAnnotation))
}

func TestTraceNSIWriteTrigger(t *testing.T) {
	entry := func(name, label string) dpuservicev1.InterfaceEntry {
		return dpuservicev1.InterfaceEntry{Name: name, Labels: map[string]string{"l": label}}
	}
	setA := &dpuservicev1.ServiceInterfaceSet{ObjectMeta: metav1.ObjectMeta{Name: "a"}}
	setB := &dpuservicev1.ServiceInterfaceSet{ObjectMeta: metav1.ObjectMeta{Name: "b"}}
	setsByEntry := map[string]*dpuservicev1.ServiceInterfaceSet{"ns_a": setA, "ns_b": setB}
	old := []dpuservicev1.InterfaceEntry{entry("ns_a", "1"), entry("ns_b", "1")}

	tests := []struct {
		name string
		next []dpuservicev1.InterfaceEntry
		want *dpuservicev1.ServiceInterfaceSet
	}{
		{name: "nothing changed", next: old},
		{name: "a changed entry", next: []dpuservicev1.InterfaceEntry{entry("ns_a", "1"), entry("ns_b", "2")}, want: setB},
		{name: "a removed entry", next: []dpuservicev1.InterfaceEntry{entry("ns_b", "1")}, want: setA},
		{name: "the first changed entry by name", next: []dpuservicev1.InterfaceEntry{entry("ns_a", "2"), entry("ns_b", "2")}, want: setA},
		{name: "a new entry of a set that is gone", next: []dpuservicev1.InterfaceEntry{entry("ns_a", "1"), entry("ns_b", "1"), entry("ns_gone", "1")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(traceNSIWriteTrigger(old, tt.next, setsByEntry)).To(BeIdenticalTo(tt.want))
		})
	}
}

func TestTraceInjectIntoNSIPropagatesTraceContextOfTheSet(t *testing.T) {
	t.Cleanup(tracing.EnableForTest())
	g := NewWithT(t)
	set := &dpuservicev1.ServiceInterfaceSet{ObjectMeta: metav1.ObjectMeta{
		Name:        "set",
		Annotations: map[string]string{tracing.GeneratedTraceParentAnnotation: testTraceparent},
	}}
	nsi := &dpuservicev1.NodeServiceInterfaces{}

	traceInjectIntoNSI(nsi, set)

	g.Expect(nsi.Annotations).To(HaveKeyWithValue(tracing.GeneratedTraceParentAnnotation, testTraceparent))
}

func TestTraceInjectIntoNSIRemovesTheTraceOfAnEarlierChangeWithoutTrigger(t *testing.T) {
	t.Cleanup(tracing.EnableForTest())
	g := NewWithT(t)
	nsi := &dpuservicev1.NodeServiceInterfaces{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{tracing.GeneratedTraceParentAnnotation: testTraceparent, "other": "kept"},
	}}

	traceInjectIntoNSI(nsi, nil)

	g.Expect(nsi.Annotations).To(Equal(map[string]string{"other": "kept"}))
}

func TestTraceNSIPatch(t *testing.T) {
	nsi := &dpuservicev1.NodeServiceInterfaces{ObjectMeta: metav1.ObjectMeta{
		Annotations: map[string]string{tracing.GeneratedTraceParentAnnotation: testTraceparent},
	}}

	t.Run("tracing off keeps the trace of a consumer", func(t *testing.T) {
		NewWithT(t).Expect(traceNSIPatch(nsi)).To(Equal(map[string]any{
			tracing.GeneratedTraceParentAnnotation: testTraceparent,
			tracing.GeneratedTraceStateAnnotation:  nil,
		}))
	})

	t.Run("tracing on removes all others", func(t *testing.T) {
		t.Cleanup(tracing.EnableForTest())
		NewWithT(t).Expect(traceNSIPatch(nsi)).To(Equal(map[string]any{
			tracing.TraceParentAnnotation:          nil,
			tracing.TraceStateAnnotation:           nil,
			tracing.GeneratedTraceParentAnnotation: testTraceparent,
			tracing.GeneratedTraceStateAnnotation:  nil,
		}))
	})
}
