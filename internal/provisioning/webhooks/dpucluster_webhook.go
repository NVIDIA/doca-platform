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
	"fmt"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	kamajiv1 "github.com/nvidia/doca-platform/third_party/forked/github.com/clastix/kamaji/api/v1alpha1"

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
// unavailable webhook must not block a DPUCluster from being created.
// +kubebuilder:webhook:path=/validate-provisioning-dpu-nvidia-com-v1alpha1-dpucluster,mutating=false,failurePolicy=ignore,sideEffects=None,groups=provisioning.dpu.nvidia.com,resources=dpuclusters,verbs=create,versions=v1alpha1,name=vdpucluster.kb.io,admissionReviewVersions=v1
// +kubebuilder:rbac:groups=kamaji.clastix.io,resources=datastores,verbs=get

// DPUCluster implements a webhook for the DPUCluster object.
type DPUCluster struct {
	// Reader must read from the API server, not from a cache: a DPUCluster created just before
	// may not be in a cache yet, and the warning would be missed.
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

// ValidateCreate rejects a new DPUCluster whose spec.dataStore does not exist, and warns when the Kamaji DataStore
// of the new DPUCluster is already used by other DPUClusters.
func (r *DPUCluster) ValidateCreate(ctx context.Context, obj runtime.Object) (admission.Warnings, error) {
	dpuCluster, ok := obj.(*provisioningv1.DPUCluster)
	if !ok {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("invalid object type expected DPUCluster got %s", obj.GetObjectKind().GroupVersionKind().String()))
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

// ValidateUpdate implements webhook.Validator so a webhook will be registered for the type
func (r *DPUCluster) ValidateUpdate(_ context.Context, _, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}

// ValidateDelete implements webhook.Validator so a webhook will be registered for the type
func (r *DPUCluster) ValidateDelete(_ context.Context, _ runtime.Object) (admission.Warnings, error) {
	return nil, nil
}
