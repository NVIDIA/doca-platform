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

package controllers

import (
	"errors"
	"testing"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
)

func TestRepresentorsPresentObserverSetCondition(t *testing.T) {
	missingCluster := &provisioningv1.DPUCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "missing"}}
	otherCluster := &provisioningv1.DPUCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "other"}}
	notFoundErr := apierrors.NewNotFound(schema.GroupResource{Group: dpuservicev1.GroupVersion.Group, Resource: "servicechainsets"}, "chain")
	readErr := errors.New("connection refused")

	tests := []struct {
		name string
		// otherStatus is the status of the RepresentorsPresent condition of the ServiceChainSet in the other DPU
		// cluster. The ServiceChainSet is not observed if it is empty.
		otherStatus metav1.ConditionStatus
		// err is the error of reading the objects from the DPU clusters.
		err         error
		wantStatus  metav1.ConditionStatus
		wantReason  conditions.ConditionReason
		wantMessage string
	}{
		{
			name:        "Unknown if the object does not exist in a DPU cluster",
			err:         kerrors.NewAggregate([]error{notFoundErr}),
			wantStatus:  metav1.ConditionUnknown,
			wantReason:  conditions.ReasonPending,
			wantMessage: "Whether the representors exist is not reported in the DPU clusters:\n* Cluster: ns/missing",
		},
		{
			name:        "Unknown if the object does not exist in a DPU cluster and another DPU cluster reports True",
			otherStatus: metav1.ConditionTrue,
			err:         kerrors.NewAggregate([]error{notFoundErr}),
			wantStatus:  metav1.ConditionUnknown,
			wantReason:  conditions.ReasonPending,
			wantMessage: "Whether the representors exist is not reported in the DPU clusters:\n* Cluster: ns/missing",
		},
		{
			name:        "False if the object does not exist in a DPU cluster and another DPU cluster reports False",
			otherStatus: metav1.ConditionFalse,
			err:         kerrors.NewAggregate([]error{notFoundErr}),
			wantStatus:  metav1.ConditionFalse,
			wantReason:  conditions.ReasonPending,
			wantMessage: "A VF representor does not exist yet in the DPU clusters:\n* Cluster: ns/other\n  ServiceChainSet: ns/chain\n" +
				"It appears once the VF is created on the host.",
		},
		{
			name:        "False with the reason Error if the objects of another DPU cluster cannot be read",
			err:         kerrors.NewAggregate([]error{notFoundErr, readErr}),
			wantStatus:  metav1.ConditionFalse,
			wantReason:  conditions.ReasonError,
			wantMessage: "Error occurred: connection refused",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			observer := &representorsPresentObserver{}
			observer.observeObjectsNotFoundInDPUCluster(missingCluster, notFoundErr)
			if tt.otherStatus != "" {
				serviceChainSet := &dpuservicev1.ServiceChainSet{
					TypeMeta:   metav1.TypeMeta{APIVersion: dpuservicev1.GroupVersion.String(), Kind: dpuservicev1.ServiceChainSetKind},
					ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "chain"},
				}
				serviceChainSet.Status.Conditions = []metav1.Condition{{
					Type:   string(dpuservicev1.ConditionRepresentorsPresent),
					Status: tt.otherStatus,
					Reason: string(conditions.ReasonPending),
				}}
				content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(serviceChainSet)
				g.Expect(err).ToNot(HaveOccurred())
				g.Expect(observer.observeObjectsInDPUCluster(otherCluster, []unstructured.Unstructured{{Object: content}})).To(Succeed())
			}

			dpuServiceChain := &dpuservicev1.DPUServiceChain{}
			observer.setCondition(dpuServiceChain, tt.err)

			g.Expect(dpuServiceChain.Status.Conditions).To(ConsistOf(And(
				HaveField("Type", string(dpuservicev1.ConditionRepresentorsPresent)),
				HaveField("Status", tt.wantStatus),
				HaveField("Reason", string(tt.wantReason)),
				HaveField("Message", tt.wantMessage),
			)))
		})
	}
}
