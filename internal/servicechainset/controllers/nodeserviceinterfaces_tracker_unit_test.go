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
	"testing"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestNSITracker(t *testing.T) {
	slice := func(uid string, gen int64) dpuservicev1.NodeServiceInterfaces {
		return dpuservicev1.NodeServiceInterfaces{
			ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid), Generation: gen},
			Spec:       dpuservicev1.NodeServiceInterfacesSpec{Node: "node-1"},
		}
	}

	t.Run("a slice nobody wrote syncs", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		g.Expect(tr.shouldSync(&a)).To(BeTrue())
	})

	t.Run("the written generation does not sync, a later one does", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		tr.update(&a)
		g.Expect(tr.shouldSync(&a)).To(BeFalse())
		changed := slice("a", 2)
		g.Expect(tr.shouldSync(&changed)).To(BeTrue())
	})

	t.Run("a deleted slice syncs again", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		tr.update(&a)
		tr.handleDeletion(&a)
		g.Expect(tr.shouldSync(&a)).To(BeTrue())
		g.Expect(tr.generationsByNode).To(BeEmpty(), "the node is dropped with its last slice")
	})

	t.Run("slices of other nodes are kept apart", func(t *testing.T) {
		g := NewWithT(t)
		var tr nsiTracker
		a := slice("a", 1)
		b := slice("b", 1)
		b.Spec.Node = "node-2"
		tr.update(&a)
		tr.update(&b)
		tr.handleDeletion(&a)
		g.Expect(tr.shouldSync(&b)).To(BeFalse())
	})
}
