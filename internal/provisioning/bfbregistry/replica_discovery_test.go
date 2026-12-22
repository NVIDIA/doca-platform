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

package bfbregistry

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const replicaNamespace = "dpf-operator-system"

type podOption func(*corev1.Pod)

func notReady(pod *corev1.Pod) {
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
}

func pending(pod *corev1.Pod) { pod.Status.Phase = corev1.PodPending }

func noIP(pod *corev1.Pod) { pod.Status.PodIP = "" }

func deleting(pod *corev1.Pod) {
	pod.DeletionTimestamp = ptr.To(metav1.Now())
	pod.Finalizers = []string{"test/keep"}
}

func registryPod(name, nodeName string, opts ...podOption) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: replicaNamespace, Labels: RegistryPodLabels()},
		Spec:       corev1.PodSpec{NodeName: nodeName},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			PodIP:      "10.0.0.1",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
	for _, opt := range opts {
		opt(pod)
	}
	return pod
}

func node(name string, status corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}},
	}
}

func names(pods []corev1.Pod) []string {
	result := make([]string, 0, len(pods))
	for _, pod := range pods {
		result = append(result, pod.Name)
	}
	return result
}

var _ = Describe("Replicas", func() {
	DescribeTable("IsReachableReplica",
		func(pod *corev1.Pod, expected bool) {
			Expect(IsReachableReplica(pod)).To(Equal(expected))
		},
		Entry("a running Pod with an IP", registryPod("p", "n"), true),
		Entry("a running Pod that is not Ready", registryPod("p", "n", notReady), true),
		Entry("a pending Pod", registryPod("p", "n", pending), false),
		Entry("a Pod without an IP", registryPod("p", "n", noIP), false),
		Entry("a Pod being deleted", registryPod("p", "n", deleting), false),
	)

	DescribeTable("IsServingReplica",
		func(pod *corev1.Pod, n *corev1.Node, expected bool) {
			Expect(IsServingReplica(pod, n)).To(Equal(expected))
		},
		Entry("a Ready Pod on a Ready node", registryPod("p", "n"), node("n", corev1.ConditionTrue), true),
		Entry("a Pod that is not Ready", registryPod("p", "n", notReady), node("n", corev1.ConditionTrue), false),
		Entry("a Pod without a Ready condition", registryPod("p", "n", func(p *corev1.Pod) { p.Status.Conditions = nil }), node("n", corev1.ConditionTrue), false),
		Entry("a Ready Pod on a NotReady node", registryPod("p", "n"), node("n", corev1.ConditionFalse), false),
		Entry("a Ready Pod on a node in an unknown state", registryPod("p", "n"), node("n", corev1.ConditionUnknown), false),
		Entry("a Ready Pod whose node does not exist", registryPod("p", "n"), nil, false),
		Entry("a Ready Pod and another node", registryPod("p", "n"), node("other", corev1.ConditionTrue), false),
		Entry("a Ready Pod being deleted", registryPod("p", "n", deleting), node("n", corev1.ConditionTrue), false),
		Entry("a Ready Pod without an IP", registryPod("p", "n", noIP), node("n", corev1.ConditionTrue), false),
	)

	Context("ListReplicas", func() {
		var scheme *runtime.Scheme

		BeforeEach(func() {
			scheme = runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
		})

		It("classifies the registry Pods and sorts them by name", func() {
			otherPod := registryPod("bfb-registry-other", "n1")
			otherPod.Labels = map[string]string{"app": "other"}
			otherNamespacePod := registryPod("bfb-registry-ns", "n1")
			otherNamespacePod.Namespace = "other"

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				node("n1", corev1.ConditionTrue),
				node("n2", corev1.ConditionFalse),
				node("n3", corev1.ConditionTrue),
				registryPod("bfb-registry-c", "n3"),
				registryPod("bfb-registry-a", "n1"),
				registryPod("bfb-registry-b", "n2"),
				registryPod("bfb-registry-d", "n3", notReady),
				registryPod("bfb-registry-e", "n1", pending),
				registryPod("bfb-registry-f", "n1", deleting),
				registryPod("bfb-registry-g", "gone"),
				otherPod,
				otherNamespacePod,
			).Build()

			replicas, err := ListReplicas(context.Background(), c, replicaNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(names(replicas.Serving)).To(Equal([]string{"bfb-registry-a", "bfb-registry-c"}))
			Expect(names(replicas.Reachable)).To(Equal([]string{
				"bfb-registry-a", "bfb-registry-b", "bfb-registry-c", "bfb-registry-d", "bfb-registry-g",
			}))
		})

		It("returns no replicas when there is no registry Pod", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).Build()
			replicas, err := ListReplicas(context.Background(), c, replicaNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(replicas.Serving).To(BeEmpty())
			Expect(replicas.Reachable).To(BeEmpty())
		})

		It("returns an error when a node cannot be read", func() {
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(registryPod("bfb-registry-a", "n1")).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*corev1.Node); ok {
							return errors.New("boom")
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			_, err := ListReplicas(context.Background(), c, replicaNamespace)
			Expect(err).To(MatchError(ContainSubstring("boom")))
		})

		It("reads each node once", func() {
			gets := 0
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(node("n1", corev1.ConditionTrue), registryPod("bfb-registry-a", "n1"), registryPod("bfb-registry-b", "n1")).
				WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*corev1.Node); ok {
							gets++
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}).Build()
			replicas, err := ListReplicas(context.Background(), c, replicaNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(replicas.Serving).To(HaveLen(2))
			Expect(gets).To(Equal(1))
		})
	})
})
