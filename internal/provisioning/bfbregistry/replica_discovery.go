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
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Replicas are the registry Pods of the node-local layout, each list sorted by name.
type Replicas struct {
	// Serving are the Pods that can receive client traffic and whose node is alive.
	Serving []corev1.Pod
	// Reachable are the Pods that can receive uploads. Every serving replica is also reachable.
	Reachable []corev1.Pod
}

// IsReachableReplica reports whether pod is running, has an IP, and is not being deleted.
func IsReachableReplica(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning && pod.Status.PodIP != ""
}

// IsServingReplica reports whether pod is reachable and Ready, and node, the node of the Pod, is
// Ready. A Pod on a failed node keeps reporting Ready until the node is marked NotReady and the
// node lifecycle controller updates the Pod, so the node is checked as well. node is nil when the
// node does not exist.
func IsServingReplica(pod *corev1.Pod, node *corev1.Node) bool {
	if !IsReachableReplica(pod) || node == nil || node.Name != pod.Spec.NodeName {
		return false
	}
	return podReady(pod) && nodeReady(node)
}

// ListReplicas lists the registry Pods in namespace and classifies them.
func ListReplicas(ctx context.Context, c client.Reader, namespace string) (*Replicas, error) {
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels(RegistryPodLabels())); err != nil {
		return nil, fmt.Errorf("list bfb-registry Pods: %w", err)
	}
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int { return strings.Compare(a.Name, b.Name) })

	replicas := &Replicas{}
	nodes := map[string]*corev1.Node{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !IsReachableReplica(pod) {
			continue
		}
		replicas.Reachable = append(replicas.Reachable, *pod)

		nodeName := pod.Spec.NodeName
		node, seen := nodes[nodeName]
		if !seen && nodeName != "" {
			node = &corev1.Node{}
			if err := c.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
				if !apierrors.IsNotFound(err) {
					return nil, fmt.Errorf("get Node %s of bfb-registry Pod %s: %w", nodeName, pod.Name, err)
				}
				node = nil
			}
			nodes[nodeName] = node
		}
		if IsServingReplica(pod, node) {
			replicas.Serving = append(replicas.Serving, *pod)
		}
	}
	return replicas, nil
}

func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func nodeReady(node *corev1.Node) bool {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
