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
	"context"
	"errors"
	"testing"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"
	"github.com/nvidia/doca-platform/pkg/dpucluster"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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
				"It appears once the VF is created.",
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

var _ = Describe("Kamaji controller API endpoints", func() {
	It("requires the internal Service and retains deletion finalizers when it is missing", func() {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
		cluster := &provisioningv1.DPUCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "tenant",
				Namespace: "management",
			},
			Spec: provisioningv1.DPUClusterSpec{
				Type:       string(provisioningv1.KamajiCluster),
				Kubeconfig: "admin",
			},
		}
		// The VIP is deliberately unreachable. A Kamaji client must first
		// resolve its management Service rather than attempting that VIP.
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "admin",
				Namespace: "management",
			},
			Data: map[string][]byte{
				"super-admin.conf": []byte(`apiVersion: v1
kind: Config
current-context: admin
contexts:
- name: admin
  context: {cluster: tenant, user: admin}
clusters:
- name: tenant
  cluster: {server: "https://127.0.0.1:1"}
users:
- name: admin
  user: {token: test-token}
`),
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret, cluster).Build()
		config := dpucluster.NewConfig(c, cluster)
		r := &DPUServiceInterfaceReconciler{Client: c}
		parent := &dpuservicev1.DPUServiceInterface{ObjectMeta: metav1.ObjectMeta{
			Name:       "test",
			Namespace:  "default",
			Finalizers: []string{dpuservicev1.DPUServiceInterfaceFinalizer},
		}}
		ctx := context.Background()
		err := applyObjectsInDPUCluster(ctx, r, config, parent)
		Expect(err).To(MatchError(ContainSubstring("Kamaji API Service")))
		_, err = getUnreadyObjectsInDPUCluster(ctx, r, config, parent)
		Expect(err).To(MatchError(ContainSubstring("Kamaji API Service")))
		_, err = deleteObjectsInDPUCluster(ctx, config, r, parent)
		Expect(err).To(MatchError(ContainSubstring("Kamaji API Service")))
		_, err = r.reconcileDelete(ctx, parent)
		Expect(err).To(MatchError(ContainSubstring("Kamaji API Service")))
		Expect(parent.Finalizers).To(ContainElement(dpuservicev1.DPUServiceInterfaceFinalizer))
	})
})
