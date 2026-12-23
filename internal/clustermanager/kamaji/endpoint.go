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

package nvidia

import (
	"context"
	"errors"
	"fmt"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// familyUnavailableError is the API server refusing the API Service of a DPU cluster because the
// management cluster doesn't serve one of the Service's IP families.
type familyUnavailableError struct {
	err error
}

// Error returns the message of the API server's error.
func (e *familyUnavailableError) Error() string { return e.err.Error() }

// Unwrap returns the API server's error, so that errors.As and apierrors find it.
func (e *familyUnavailableError) Unwrap() error { return e.err }

// isFamilyNotServed reports whether err is the API server refusing a Service because the cluster
// isn't configured for one of its IP families, for example "spec.ipFamilies[0]: Invalid value:
// "IPv6": not configured on this cluster". DPF builds the Service itself, so an invalid IP family
// field can't mean anything else.
func isFamilyNotServed(err error) bool {
	var status apierrors.APIStatus
	if !apierrors.IsInvalid(err) || !errors.As(err, &status) || status.Status().Details == nil {
		return false
	}
	for _, cause := range status.Status().Details.Causes {
		if cause.Field == "spec.ipFamilyPolicy" || strings.HasPrefix(cause.Field, "spec.ipFamilies") {
			return true
		}
	}
	return false
}

// endpointReadyCondition reports whether the management cluster serves the IP families of the
// cluster. The API server refuses the API Service of an IPv6 or DualStack cluster otherwise, and
// nothing else is created for the cluster until it accepts the Service; the reconcile error retries
// it. An IPv4 cluster's Service asks for no family, so the API server never refuses it for that
// reason, and its condition is True once the Service exists. Nil leaves the condition as it is.
func (cm *clusterHandler) endpointReadyCondition(ctx context.Context, dc *provisioningv1.DPUCluster, reconcileErr error) *metav1.Condition {
	families := dc.Spec.IPFamilies()
	if familyErr := (*familyUnavailableError)(nil); errors.As(reconcileErr, &familyErr) {
		err := fmt.Errorf("the management cluster doesn't serve the IP families %v of this DPU cluster: %w", families, familyErr)
		return cutil.NewCondition(string(provisioningv1.ConditionEndpointReady), err, provisioningv1.ReasonFamilyUnavailable, "")
	}
	// The Service exists once the management cluster has accepted the cluster's families. Any other
	// failure says nothing about them.
	if err := cm.Client.Get(ctx, kamajiTCPName(dc), &corev1.Service{}); err != nil {
		return nil
	}
	return cutil.NewCondition(string(provisioningv1.ConditionEndpointReady), nil, "FamiliesServed", "")
}
