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

package webhooks

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	dpfutils "github.com/nvidia/doca-platform/internal/utils"
	kamajiv1 "github.com/nvidia/doca-platform/third_party/forked/github.com/clastix/kamaji/api/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// The checks are best effort: Kamaji still rejects a TenantControlPlane with a missing DataStore, so an
// unavailable webhook must not block a DPUCluster from being created. The IP family checks follow the
// same policy; the DPUCluster CRD rules check each cluster's own fields either way.
// +kubebuilder:webhook:path=/validate-provisioning-dpu-nvidia-com-v1alpha1-dpucluster,mutating=false,failurePolicy=ignore,sideEffects=None,groups=provisioning.dpu.nvidia.com,resources=dpuclusters,verbs=create;update,versions=v1alpha1,name=vdpucluster.kb.io,admissionReviewVersions=v1
// +kubebuilder:rbac:groups=kamaji.clastix.io,resources=datastores,verbs=get

// DPUCluster implements a webhook for the DPUCluster object. It checks what the DPUCluster CRD rules
// can't, because it needs other objects:
//   - on create, that the cluster has the IP family of ipFamilyPolicy in DPFOperatorConfig, and that
//     the vip of a DualStack cluster is an IPv4 address;
//   - on create and when maxNodes changes, that maxNodes fits flannel.podCIDRv6 in an IPv6 or
//     DualStack cluster, and also flannel.podCIDR in a DualStack cluster;
//   - on create of a Kamaji cluster, that spec.dataStore exists, with a warning when the DataStore is
//     already used by other Kamaji DPUClusters.
//
// The family fields are immutable (CRD rules), so their checks run on create only.
type DPUCluster struct {
	// Reader must read from the API server, not from a cache: a DPUCluster or DPFOperatorConfig
	// created just before may not be in a cache yet, and a check or warning would be missed.
	Reader client.Reader
}

var _ webhook.CustomValidator = &DPUCluster{}

var dpuclusterlog = logf.Log.WithName("dpucluster-resource")

// SetupWebhookWithManager will setup the manager to manage the webhooks
func (r *DPUCluster) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr).
		For(&provisioningv1.DPUCluster{}).
		WithValidator(r).
		Complete()
}

// ValidateCreate checks a new DPUCluster against DPFOperatorConfig, rejects a new Kamaji DPUCluster whose
// spec.dataStore does not exist, and warns when the Kamaji DataStore of the new DPUCluster is already used
// by other DPUClusters.
func (r *DPUCluster) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	dpuCluster, ok := obj.(*provisioningv1.DPUCluster)
	if !ok {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("invalid object type expected DPUCluster got %s", obj.GetObjectKind().GroupVersionKind().String()))
	}
	dpuclusterlog.V(4).Info("validate create", "namespace", dpuCluster.Namespace, "name", dpuCluster.Name)
	config, err := r.dpfOperatorConfig(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateClusterIPFamily(dpuCluster, config); err != nil {
		return nil, err
	}
	if err := validateMaxNodes(dpuCluster, config); err != nil {
		return nil, err
	}

	if dpuCluster.Spec.Type != string(provisioningv1.KamajiCluster) {
		return nil, nil
	}

	if err := r.validateDataStoreExists(ctx, dpuCluster); err != nil {
		return nil, err
	}

	dataStore := dpuCluster.DataStoreName()
	var dpuClusters provisioningv1.DPUClusterList
	if err := r.Reader.List(ctx, &dpuClusters); err != nil {
		dpuclusterlog.Error(err, "failed to list DPUClusters, skipping the shared DataStore check", "name", dpuCluster.Name)
		return nil, nil
	}

	sharing := 0
	for i := range dpuClusters.Items {
		dc := &dpuClusters.Items[i]
		if dc.Spec.Type != string(provisioningv1.KamajiCluster) || dc.DataStoreName() != dataStore {
			continue
		}
		if dc.Namespace == dpuCluster.Namespace && dc.Name == dpuCluster.Name {
			continue
		}
		sharing++
	}
	if sharing == 0 {
		return nil, nil
	}

	// The caller may not be allowed to read the other DPUClusters, so only their count is returned.
	return admission.Warnings{fmt.Sprintf(
		"DataStore %q is also used by %d other Kamaji DPUCluster(s). One DataStore per Kamaji DPUCluster is recommended: "+
			"a shared etcd can work at small scale, but is not ideal for production deployments. Set spec.dataStore to a dedicated DataStore",
		dataStore, sharing)}, nil
}

// validateDataStoreExists returns an error when spec.dataStore is set to a DataStore that does not exist. The
// DataStore cannot be changed later, so the DPUCluster would otherwise stay in Creating until it is recreated.
func (r *DPUCluster) validateDataStoreExists(ctx context.Context, dpuCluster *provisioningv1.DPUCluster) error {
	if dpuCluster.Spec.DataStore == "" {
		return nil
	}
	dataStore := &metav1.PartialObjectMetadata{}
	dataStore.SetGroupVersionKind(kamajiv1.GroupVersion.WithKind("DataStore"))
	err := r.Reader.Get(ctx, client.ObjectKey{Name: dpuCluster.Spec.DataStore}, dataStore)
	if apierrors.IsNotFound(err) {
		return apierrors.NewInvalid(schema.GroupKind{Group: cutil.ProvisioningGroupName, Kind: "DPUCluster"}, dpuCluster.Name,
			field.ErrorList{field.NotFound(field.NewPath("spec", "dataStore"), dpuCluster.Spec.DataStore)})
	}
	if err != nil {
		dpuclusterlog.Error(err, "failed to get DataStore, skipping the DataStore existence check", "name", dpuCluster.Name, "dataStore", dpuCluster.Spec.DataStore)
	}
	return nil
}

// ValidateUpdate checks maxNodes when it changes. Every other update passes without reading
// anything, so that the controllers can always change finalizers and finish deleting a cluster.
func (r *DPUCluster) ValidateUpdate(ctx context.Context, oldObj, newObj runtime.Object) (admission.Warnings, error) {
	oldCluster, ok := oldObj.(*provisioningv1.DPUCluster)
	if !ok {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("expected a DPUCluster but got a %T", oldObj))
	}
	dpuCluster, ok := newObj.(*provisioningv1.DPUCluster)
	if !ok {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("expected a DPUCluster but got a %T", newObj))
	}
	if dpuCluster.Spec.MaxNodes == oldCluster.Spec.MaxNodes {
		return nil, nil
	}
	dpuclusterlog.V(4).Info("validate update", "namespace", dpuCluster.Namespace, "name", dpuCluster.Name)
	config, err := r.dpfOperatorConfig(ctx)
	if err != nil {
		return nil, err
	}
	return nil, validateMaxNodes(dpuCluster, config)
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (r *DPUCluster) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

// dpfOperatorConfig returns the DPFOperatorConfig, or nil when there is none yet: DPF then has no
// ipFamilyPolicy, which counts as IPv4. Any other failure is an internal error.
func (r *DPUCluster) dpfOperatorConfig(ctx context.Context) (*operatorv1.DPFOperatorConfig, error) {
	config, err := dpfutils.GetDPFOperatorConfig(ctx, r.Reader)
	if errors.Is(err, dpfutils.ErrDPFOperatorConfigNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, apierrors.NewInternalError(err)
	}
	return config, nil
}

// validateClusterIPFamily checks that a new cluster has the family of the policy, and that the
// vip of a DualStack cluster is an IPv4 address.
func validateClusterIPFamily(cluster *provisioningv1.DPUCluster, config *operatorv1.DPFOperatorConfig) error {
	policy := operatorv1.IPFamilyPolicyIPv4
	if config != nil {
		policy = config.Spec.Networking.GetIPFamilyPolicy()
	}
	families := cluster.Spec.IPFamilies()
	v4, v6 := corev1.IPv4Protocol, corev1.IPv6Protocol
	switch policy {
	case operatorv1.IPFamilyPolicyIPv6:
		if !slices.Equal(families, []corev1.IPFamily{v6}) {
			return errors.New("ipFamilyPolicy IPv6 requires an IPv6 DPU cluster: set serviceCIDRv6, without serviceCIDR")
		}
	case operatorv1.IPFamilyPolicyDualStack:
		if !slices.Equal(families, []corev1.IPFamily{v6, v4}) {
			return errors.New("ipFamilyPolicy DualStack requires a DualStack DPU cluster: set serviceCIDRv6 and serviceCIDR")
		}
		if endpoint := cluster.Spec.ClusterEndpoint; endpoint != nil && endpoint.Keepalived != nil {
			vip, err := netip.ParseAddr(endpoint.Keepalived.VIP)
			if err != nil || !vip.Is4() || vip.String() != endpoint.Keepalived.VIP || !vip.IsGlobalUnicast() {
				return errors.New("keepalived.vip of a DualStack DPU cluster must be a canonical global or private IPv4 address")
			}
		}
	default:
		if !slices.Equal(families, []corev1.IPFamily{v4}) {
			return errors.New("ipFamilyPolicy IPv4 doesn't allow serviceCIDRv6")
		}
	}
	return nil
}

// validateMaxNodes checks that the maxNodes of an IPv6 or DualStack cluster fits its pod ranges:
// flannel.podCIDRv6, which gives each node a /64, and in DualStack also flannel.podCIDR, which
// gives each node a /24. These are the default node range sizes of the DPU cluster's controller
// manager, which DPF doesn't change.
func validateMaxNodes(cluster *provisioningv1.DPUCluster, config *operatorv1.DPFOperatorConfig) error {
	if cluster.Spec.ServiceCIDRv6 == "" || config == nil || config.Spec.Flannel == nil {
		return nil
	}
	flannel := config.Spec.Flannel
	if err := validateMaxNodesInRange(cluster.Spec.MaxNodes, "flannel.podCIDRv6", flannel.PodCIDRv6, 64); err != nil {
		return err
	}
	if cluster.Spec.ServiceCIDR == "" {
		return nil
	}
	return validateMaxNodesInRange(cluster.Spec.MaxNodes, "flannel.podCIDR", flannel.PodCIDR, 24)
}

// validateMaxNodesInRange checks that maxNodes nodes fit podCIDR at one /nodeBits each: /64 for
// IPv6, /24 for IPv4. A range that is unset, or not of that family, is left to the DPFOperatorConfig
// rules.
func validateMaxNodesInRange(maxNodes int, field string, podCIDR *string, nodeBits int) error {
	if podCIDR == nil {
		return nil
	}
	prefix, err := netip.ParsePrefix(*podCIDR)
	if err != nil || prefix.Addr().Is6() != (nodeBits > 32) {
		return nil
	}
	nodes := 0
	if prefix.Bits() <= nodeBits {
		nodes = 1 << (nodeBits - prefix.Bits())
	}
	if maxNodes > nodes {
		return fmt.Errorf("maxNodes %d doesn't fit %s %s, which has room for %d nodes (one /%d each)",
			maxNodes, field, *podCIDR, nodes, nodeBits)
	}
	return nil
}
