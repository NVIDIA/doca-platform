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

package bfcfg

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"os"
	"strings"
	"text/template"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	provisioningconstants "github.com/nvidia/doca-platform/internal/provisioning/constants"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/cloudinit"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	"github.com/Masterminds/sprig/v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	// MaxBFSize is the maximum size of the bf.cfg file is expanded to 128k since DOCA 2.8
	MaxBFSize     = 1024 * 128
	MaxTrustedSfs = 10

	// TemplateLabel is the label that identifies a ConfigMap as a dynamic bf.cfg template.
	// ConfigMaps with this label set to "true" are candidates for dynamic template resolution.
	TemplateLabel = cutil.DPUProvisioningPrefix + "bfcfg-template"

	// TemplateBFBNameAnnotation is the annotation on a bf.cfg template ConfigMap specifying the target BFB name.
	TemplateBFBNameAnnotation = cutil.DPUProvisioningPrefix + "bfcfg-template-bfb-name"

	// TemplateBFBNamespaceAnnotation is the annotation on a bf.cfg template ConfigMap specifying the target BFB namespace.
	TemplateBFBNamespaceAnnotation = cutil.DPUProvisioningPrefix + "bfcfg-template-bfb-namespace"

	// TemplateClusterNameAnnotation is the annotation on a bf.cfg template ConfigMap specifying the target DPUCluster name.
	TemplateClusterNameAnnotation = cutil.DPUProvisioningPrefix + "bfcfg-template-cluster-name"

	// TemplateClusterNamespaceAnnotation is the annotation on a bf.cfg template ConfigMap specifying the target DPUCluster namespace.
	TemplateClusterNamespaceAnnotation = cutil.DPUProvisioningPrefix + "bfcfg-template-cluster-namespace"

	// TemplateDPUFlavorNameAnnotation is the annotation on a bf.cfg template ConfigMap specifying the target DPUFlavor name.
	TemplateDPUFlavorNameAnnotation = cutil.DPUProvisioningPrefix + "bfcfg-template-dpuflavor-name"

	// TemplateDPUFlavorNamespaceAnnotation is the annotation on a bf.cfg template ConfigMap specifying the target DPUFlavor namespace.
	TemplateDPUFlavorNamespaceAnnotation = cutil.DPUProvisioningPrefix + "bfcfg-template-dpuflavor-namespace"
)

var (
	//go:embed bf.cfg.template
	DefaultBFCFGTemplateData []byte
	// ConfigMapDataKey is the key in the configmap where the bfb.cfg.template is stored if overwritten.
	ConfigMapDataKey = "BF_CFG_TEMPLATE"
)

// getTemplateData returns the bf.cfg template content based on the DPFOperatorConfig settings.
// If spec.provisioningController.bfCFGTemplateConfigMap is set it will try to mount a configMap as a volume in the provisioning controller. This behavior is deprecated.
// If spec.provisioningController.enableDynamicBFCFGTemplates is set it will retrieve a configMap with a custom template.
// By default it will return the default template data which is embedded in the controller.
func getTemplateData(ctx context.Context, controllerCtx *util.ControllerContext, dpfOperatorConfig *operatorv1.DPFOperatorConfig, dpu *provisioningv1.DPU) (templateData []byte, isDefault bool, err error) {
	provisioningConfig := dpfOperatorConfig.Spec.ProvisioningController

	// This behavior is deprecated and will be removed in a future release.
	//nolint:staticcheck // Intentionally using deprecated field for backward compatibility
	if provisioningConfig != nil && provisioningConfig.BFCFGTemplateConfigMap != nil {
		data, err := os.ReadFile(controllerCtx.Options.BFCFGTemplateFile)
		if err != nil {
			return nil, false, fmt.Errorf("reading bf.cfg template file %v: %w", provisioningConfig.BFCFGTemplateConfigMap, err)
		}
		return data, false, nil
	}

	if provisioningConfig != nil && provisioningConfig.EnableDynamicBFCFGTemplates {
		data, err := getTemplateDataFromConfigMap(ctx, controllerCtx.Client, dpfOperatorConfig.Namespace,
			ptr.Deref(dpu.Spec.BFB, ""), dpu.Namespace,
			dpu.Spec.Cluster.Name, dpu.Spec.Cluster.Namespace,
			dpu.Spec.DPUFlavor, dpu.Namespace)
		if err != nil {
			return nil, false, fmt.Errorf("resolving dynamic bf.cfg template: %w", err)
		}
		return data, false, nil
	}

	return nil, true, nil
}

type BFCFGData struct {
	cloudinit.Params
	BFGCFGParams []string
}

func GenerateBFConfigWithParams(ctx context.Context, controllerContext *util.ControllerContext, dpu *provisioningv1.DPU, flavor *provisioningv1.DPUFlavor, params cloudinit.Params, dpfOperatorConfig operatorv1.DPFOperatorConfig) ([]byte, error) {
	logger := log.FromContext(ctx)
	templateData, isDefault, err := getTemplateData(ctx, controllerContext, &dpfOperatorConfig, dpu)
	if err != nil {
		return nil, err
	}

	// Custom templates still use the legacy Generate path, which renders
	// cloud-init content inline via the template itself. This keeps the
	// cloud-init extraction transparent to third-party custom templates.
	var buf []byte
	if isDefault {
		buf, err = generateDefault(flavor, params)
	} else {
		buf, err = Generate(flavor, params, templateData)
	}
	if err != nil {
		return nil, err
	}
	if buf == nil {
		return nil, fmt.Errorf("failed bf.cfg creation due to buffer issue")
	}

	// If the size check should not be skipped validate the bf.cfg is under MaxBFSize.
	// TODO: Remove this once the underlying check in the BFB install scripts is removed.
	// ref: https://github.com/Mellanox/bfb-build/blob/a6b6fcc115b0c7a525ba5516292f5ded7c187a16/common/install.env/common#L947
	if _, ok := flavor.Annotations[cutil.SkipBFCFGSizeCheck]; !ok && len(buf) > MaxBFSize {
		return nil, fmt.Errorf("bf.cfg for %s size (%d) exceeds the maximum limit (%d)", dpu.Name, len(buf), MaxBFSize)
	}
	logger.V(3).Info(fmt.Sprintf("bf.cfg for %s has len: %d data: %s", dpu.Name, len(buf), string(buf)))

	return buf, nil
}

// Generate renders a bf.cfg from a custom template. The caller must ensure
// flavor fields have already been applied to params (e.g. via ResolveParams).
func Generate(flavor *provisioningv1.DPUFlavor, params cloudinit.Params, templateData []byte) ([]byte, error) {
	if params.NICDeviceCount <= 0 {
		params.NICDeviceCount = provisioningconstants.DefaultNICDeviceCount
	}
	config := &BFCFGData{
		Params:       params,
		BFGCFGParams: bfcfgParams(flavor),
	}

	bfbCFGTemplate, err := template.New("").Funcs(sprig.FuncMap()).Parse(string(templateData))
	if err != nil {
		return nil, fmt.Errorf("parsing bf.cfg template: %w", err)
	}
	buf := bytes.NewBuffer(nil)
	if err := bfbCFGTemplate.Execute(buf, config); err != nil {
		return nil, fmt.Errorf("execute bfbCFGTemplate failed, err: %v", err)
	}
	if buf.Bytes() == nil {
		return nil, fmt.Errorf("bfbCFGTemplate execution failed, err %v", fmt.Errorf("template data byte buffer was nil"))
	}
	return buf.Bytes(), nil
}

type defaultBFCFGData struct {
	BFGCFGParams     []string
	RedfishInterface bool
	OOBNetwork       bool
	CloudInitFiles   []cloudinit.File
	// IPFamilyPolicy is cloudinit.Params.IPFamilyPolicy: set only for IPv6 and DualStack DPUs.
	IPFamilyPolicy string
}

// generateDefault builds a bf.cfg by first rendering cloud-init files through
// the cloudinit package, then embedding them into the default bf.cfg template.
func generateDefault(flavor *provisioningv1.DPUFlavor, params cloudinit.Params) ([]byte, error) {
	networkCfg := cloudinit.GenerateNetworkCfg()
	userData, err := cloudinit.GenerateUserData(params)
	if err != nil {
		return nil, fmt.Errorf("generating cloud-init user-data: %w", err)
	}

	// Cloud-init files are written inside bfb_modify_os() in bf.cfg, where
	// the target root filesystem is mounted at /mnt.
	networkCfg.Path = "/mnt" + networkCfg.Path
	userData.Path = "/mnt" + userData.Path

	data := &defaultBFCFGData{
		BFGCFGParams:     bfcfgParams(flavor),
		RedfishInterface: params.RedfishInterface,
		OOBNetwork:       params.OOBNetwork,
		CloudInitFiles:   []cloudinit.File{networkCfg, userData},
		IPFamilyPolicy:   params.IPFamilyPolicy,
	}

	tmpl, err := template.New("").Funcs(sprig.FuncMap()).Parse(string(DefaultBFCFGTemplateData))
	if err != nil {
		return nil, fmt.Errorf("parsing default bf.cfg template: %w", err)
	}
	buf := bytes.NewBuffer(nil)
	if err := tmpl.Execute(buf, data); err != nil {
		return nil, fmt.Errorf("executing default bf.cfg template: %w", err)
	}
	return buf.Bytes(), nil
}

func bfcfgParams(flavor *provisioningv1.DPUFlavor) []string {
	var ret []string
	for _, param := range flavor.Spec.BFCfgParameters {
		// Password hashes may contain '=' (e.g. "$6$rounds=656000$..."), so split on the first one only.
		key, _, found := strings.Cut(param, "=")
		if found && strings.TrimSpace(key) == "ubuntu_PASSWORD" {
			continue
		}
		ret = append(ret, param)
	}
	return ret
}

// getTemplateDataFromConfigMap discovers a bf.cfg template ConfigMap by listing ConfigMaps
// with the well-known label and filtering by annotation values for the given BFB, DPUCluster, and DPUFlavor.
// It returns an error if there is not exactly one matching ConfigMap for the given parameters.
func getTemplateDataFromConfigMap(ctx context.Context, c client.Client, namespace, bfbName, bfbNamespace, clusterName, clusterNamespace, dpuFlavorName, dpuFlavorNamespace string) ([]byte, error) {
	selector := labels.SelectorFromSet(labels.Set{
		TemplateLabel: "true",
	})

	// Use PartialObjectMetadataList to fetch only metadata (efficient label-based discovery).
	metadataList := &metav1.PartialObjectMetadataList{}
	metadataList.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "",
		Version: "v1",
		Kind:    "ConfigMapList",
	})
	if err := c.List(ctx, metadataList, &client.ListOptions{
		Namespace:     namespace,
		LabelSelector: selector,
	}); err != nil {
		return nil, fmt.Errorf("listing bf.cfg template ConfigMaps: %w", err)
	}

	// Filter by annotations.
	// Annotations are used here because label values are limited to 64 characters. BFB and DPUCluster names could exceed this limit.
	var matches []metav1.PartialObjectMetadata
	for i := range metadataList.Items {
		item := &metadataList.Items[i]
		annotations := item.GetAnnotations()
		if annotations[TemplateBFBNameAnnotation] == bfbName &&
			annotations[TemplateBFBNamespaceAnnotation] == bfbNamespace &&
			annotations[TemplateClusterNameAnnotation] == clusterName &&
			annotations[TemplateClusterNamespaceAnnotation] == clusterNamespace &&
			annotations[TemplateDPUFlavorNameAnnotation] == dpuFlavorName &&
			annotations[TemplateDPUFlavorNamespaceAnnotation] == dpuFlavorNamespace {
			matches = append(matches, *item)
		}
	}

	if len(matches) != 1 {
		return nil, fmt.Errorf("found %d bf.cfg template ConfigMaps matching BFB %s/%s, DPUCluster %s/%s, and DPUFlavor %s/%s; exactly one is required",
			len(matches), bfbNamespace, bfbName, clusterNamespace, clusterName, dpuFlavorNamespace, dpuFlavorName)
	}
	// Fetch the full ConfigMap to get the data.
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{
		Namespace: namespace,
		Name:      matches[0].Name,
	}, cm); err != nil {
		return nil, fmt.Errorf("getting bf.cfg template ConfigMap %q: %w", matches[0].Name, err)
	}

	templateData, ok := cm.Data[ConfigMapDataKey]
	if !ok {
		return nil, fmt.Errorf("bf.cfg template ConfigMap %q is missing required key %q", cm.Name, ConfigMapDataKey)
	}

	return []byte(templateData), nil
}
