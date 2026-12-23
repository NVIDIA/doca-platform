/*
Copyright 2025 NVIDIA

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

package inventory

import (
	"context"
	_ "embed"
	"fmt"
	"maps"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/digest"
	operatorutils "github.com/nvidia/doca-platform/internal/operator/utils"
	"github.com/nvidia/doca-platform/internal/release"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ Component = &dpuServicePerDPUClusterObjects{}

// dpuServicePerDPUClusterObjects contains objects that are used to generate per dpucluster manifests.
// dpuServicePerDPUClusterObjects objects should be immutable after Parse()
type dpuServicePerDPUClusterObjects struct {
	data []byte
	// templateDPUService is the template DPUService that will be used to generate:
	// 1. A RBAC/CRDs DPUService (non-in-cluster) for deploying RBAC and CRDs
	// 2. Per-cluster DPUServices (in-cluster) for each DPUCluster
	templateDPUService fromDPUService
	// dpuServiceCredentialsRequest is the template credentials request for the DPUService that will be instantiated per DPUCluster.
	dpuServiceCredentialsRequest *unstructured.Unstructured
	// componentName is the name used for the component label
	componentName operatorv1.ComponentName
	// rbacAndCRDsName is the name for the RBAC/CRDs DPUService
	rbacAndCRDsName operatorv1.ComponentName
	// dpuClusterFilterFunc, when set, selects the DPUClusters this component is generated for.
	// Clusters that do not match get no DPUService and no credentials, and are left out of the
	// readiness counts.
	dpuClusterFilterFunc func(*provisioningv1.DPUCluster) bool
	// extraPerDPUClusterEdits, when set, returns additional edits applied to the per-cluster
	// DPUService.
	extraPerDPUClusterEdits func(vars Variables, cluster *provisioningv1.DPUCluster) []StructuredEdit
}

func newServiceChainSetControllerObjects(data []byte) *dpuServicePerDPUClusterObjects {
	return &dpuServicePerDPUClusterObjects{
		data:               data,
		templateDPUService: fromDPUService{name: operatorv1.ServiceSetControllerName},
		componentName:      operatorv1.ServiceSetControllerName,
		rbacAndCRDsName:    operatorv1.ServiceChainSetCRDsName,
		extraPerDPUClusterEdits: func(vars Variables, _ *provisioningv1.DPUCluster) []StructuredEdit {
			return tracingValueEdits(vars, operatorv1.ServiceSetControllerName)
		},
	}
}

func newKubeStateMetricsObjects(data []byte) *dpuServicePerDPUClusterObjects {
	return &dpuServicePerDPUClusterObjects{
		data:               data,
		templateDPUService: fromDPUService{name: operatorv1.KubeStateMetricsName},
		componentName:      operatorv1.KubeStateMetricsName,
		rbacAndCRDsName:    operatorv1.KubeStateMetricsRBACName,
	}
}

func newCoreDNSObjects(data []byte) *dpuServicePerDPUClusterObjects {
	return &dpuServicePerDPUClusterObjects{
		data:                 data,
		templateDPUService:   fromDPUService{name: operatorv1.CoreDNSName},
		componentName:        operatorv1.CoreDNSName,
		rbacAndCRDsName:      operatorv1.CoreDNSRBACName,
		dpuClusterFilterFunc: IsDPUClusterServedByHostDNS,
		extraPerDPUClusterEdits: func(vars Variables, cluster *provisioningv1.DPUCluster) []StructuredEdit {
			edits := []StructuredEdit{}
			// DPU nodes reach this CoreDNS through the keepalived VIP, so it follows keepalived onto
			// the nodes the DPUCluster picked for it rather than any control plane node. One edit
			// per key, because the values are held as unstructured content.
			for key, value := range getCoreDNSNodeSelector(cluster) {
				edits = append(edits, dpuServiceAddValueEdit(value, operatorv1.CoreDNSName.String(), "nodeSelector", key))
			}
			if vars.CoreDNS.UpstreamNameservers != "" {
				edits = append(edits, dpuServiceAddValueEdit(vars.CoreDNS.UpstreamNameservers, operatorv1.CoreDNSName.String(), "upstreamNameservers"))
			}
			return append(edits, coreDNSServiceFamilyEdits(cluster)...)
		},
	}
}

// coreDNSServiceFamilyEdits give the CoreDNS NodePort Service of an IPv6 or DualStack DPU cluster
// the cluster's families, IPv6 first, because kube-proxy opens a NodePort only in the families of
// its Service. The Service of an IPv4 cluster keeps the host cluster default, as before.
func coreDNSServiceFamilyEdits(cluster *provisioningv1.DPUCluster) []StructuredEdit {
	policy, families := cluster.Spec.ServiceIPFamilies()
	if policy == nil {
		return nil
	}
	// A list of interface{}, because the values are held as unstructured content.
	ipFamilies := make([]interface{}, 0, len(families))
	for _, family := range families {
		ipFamilies = append(ipFamilies, string(family))
	}
	return []StructuredEdit{
		dpuServiceAddValueEdit(string(*policy), operatorv1.CoreDNSName.String(), "service", "ipFamilyPolicy"),
		dpuServiceAddValueEdit(ipFamilies, operatorv1.CoreDNSName.String(), "service", "ipFamilies"),
	}
}

// IsDPUClusterServedByHostDNS reports whether a DPUCluster has its DNS served from the host
// cluster. That takes a Kamaji cluster, because the kamaji cluster manager is what points the DPU
// cluster DNS Service at the host, and a keepalived VIP (vip, or vipv6 for an IPv6 or DualStack
// cluster), because that is the address DPU nodes reach the CoreDNS NodePort on. Any other
// DPUCluster keeps serving DNS itself.
func IsDPUClusterServedByHostDNS(cluster *provisioningv1.DPUCluster) bool {
	if cluster.Spec.Type != string(provisioningv1.KamajiCluster) {
		return false
	}
	endpoint := cluster.Spec.ClusterEndpoint
	return endpoint != nil && endpoint.Keepalived != nil && (endpoint.Keepalived.VIP != "" || endpoint.Keepalived.VIPv6 != "")
}

// getCoreDNSNodeSelector returns the nodes the CoreDNS serving a DPUCluster runs on. It is the node
// selector keepalived is deployed with, which is empty unless the DPUCluster narrows the control
// plane nodes its VIP may live on.
func getCoreDNSNodeSelector(cluster *provisioningv1.DPUCluster) map[string]string {
	if !IsDPUClusterServedByHostDNS(cluster) {
		return nil
	}
	return cluster.Spec.ClusterEndpoint.Keepalived.NodeSelector
}

// GetCoreDNSWorkloadLabels returns the labels identifying the host cluster CoreDNS objects serving a
// DPUCluster. The rendered objects carry a hashed name, so they are found by label instead.
func GetCoreDNSWorkloadLabels(clusterName, clusterNamespace string) map[string]string {
	return map[string]string{
		// Set by the chart from the chart name, which matches the component name.
		"app.kubernetes.io/name":                   operatorv1.CoreDNSName.String(),
		provisioningv1.DPUClusterNameLabelKey:      clusterName,
		provisioningv1.DPUClusterNamespaceLabelKey: clusterNamespace,
	}
}

func newNVIPAMObjects(data []byte) *dpuServicePerDPUClusterObjects {
	return &dpuServicePerDPUClusterObjects{
		data:               data,
		templateDPUService: fromDPUService{name: operatorv1.NVIPAMControllerName},
		componentName:      operatorv1.NVIPAMControllerName,
		rbacAndCRDsName:    operatorv1.NVIPAMNodeName,
	}
}

// matchesCluster reports whether this component is generated for the given DPUCluster. Components
// without a filter are generated for all of them.
func (p *dpuServicePerDPUClusterObjects) matchesCluster(cluster *provisioningv1.DPUCluster) bool {
	return p.dpuClusterFilterFunc == nil || p.dpuClusterFilterFunc(cluster)
}

// matchingClusterCount returns how many of the given DPUClusters this component is generated for.
func (p *dpuServicePerDPUClusterObjects) matchingClusterCount(dpuClusters []provisioningv1.DPUCluster) int {
	count := 0
	for i := range dpuClusters {
		if p.matchesCluster(&dpuClusters[i]) {
			count++
		}
	}
	return count
}

func (p *dpuServicePerDPUClusterObjects) Name() operatorv1.ComponentName {
	return p.componentName
}

// Parse parses the data into the relevant fields of the struct and performs some basic validations.
func (p *dpuServicePerDPUClusterObjects) Parse() (err error) {
	if p.data == nil {
		return fmt.Errorf("dpuServicePerDPUClusterObjects.data can not be empty")
	}

	p.templateDPUService.dpuService, p.dpuServiceCredentialsRequest, err = parseDPUServiceAndCredentialRequest(p.data, p.componentName)
	if err != nil {
		return err
	}

	return nil
}

// parseDPUServiceAndCredentialRequest converts the embedded manifests of a component into the
// template DPUService and the template DPUServiceCredentialRequest it instantiates per DPUCluster.
// The manifests must contain exactly one of each. Namespaces and CustomResourceDefinitions are
// skipped, as the operator should not deploy those resources.
func parseDPUServiceAndCredentialRequest(data []byte, componentName operatorv1.ComponentName) (*unstructured.Unstructured, *unstructured.Unstructured, error) {
	objs, err := operatorutils.BytesToUnstructured(data)
	if err != nil {
		return nil, nil, fmt.Errorf("error while converting %s manifests to objects: %w", componentName.String(), err)
	} else if len(objs) == 0 {
		return nil, nil, fmt.Errorf("no objects found in %s manifests", componentName.String())
	}

	var dpuService, credentialRequest *unstructured.Unstructured
	for _, obj := range objs {
		switch obj.GetKind() {
		// Exclude Namespace and CustomResourceDefinition as the operator should not deploy these resources.
		case string(NamespaceKind), string(CustomResourceDefinitionKind):
			continue
		case dpuservicev1.DPUServiceKind:
			if dpuService != nil {
				return nil, nil, fmt.Errorf("manifests should contain exactly one DPUService, found more than 1")
			}
			dpuService = obj
		case dpuservicev1.DPUServiceCredentialRequestKind:
			if credentialRequest != nil {
				return nil, nil, fmt.Errorf("manifests should contain exactly one DPUServiceCredentialsRequest, found more than 1")
			}
			credentialRequest = obj
		default:
			return nil, nil, fmt.Errorf("unexpected type of object detected %v", obj.GetKind())
		}
	}

	if dpuService == nil {
		return nil, nil, fmt.Errorf("manifests must contain a DPUService")
	}

	if credentialRequest == nil {
		return nil, nil, fmt.Errorf("manifests must contain a DPUServiceCredentialsRequest")
	}

	return dpuService, credentialRequest, nil
}

// GenerateManifests applies edits and returns objects
func (p *dpuServicePerDPUClusterObjects) GenerateManifests(_ context.Context, vars Variables) ([]client.Object, error) {
	if ok := vars.DisableSystemComponents[p.Name()]; ok {
		return []client.Object{}, nil
	}

	labelsToAdd := map[string]string{
		operatorv1.DPFComponentLabelKey: p.Name().String(),
		release.DPFVersionLabelKey:      release.DPFVersion(),
		applysetPartOfLabel:             ApplySetID(vars.Namespace, p),
	}

	objs := make([]*unstructured.Unstructured, 0)

	// Build the list of service accounts for all DPUClusters that the RBACAndCRDs DPUService should grant access to.
	// This is in the form of what e.g. the ServiceChainSetController chart expects. These service accounts are created by
	// the DPUServiceCredentialRequest we create below for each DPUCluster.
	serviceAccounts := make([]types.NamespacedName, 0, len(vars.DPUClusters))

	// Generate an in-cluster DPUService and DPUServiceCredentialsRequest for each DPUCluster
	for _, cluster := range vars.DPUClusters {
		if !p.matchesCluster(cluster.Cluster) {
			continue
		}
		// Create copy the labels
		labelsToAddCopy := make(map[string]string)
		maps.Copy(labelsToAddCopy, labelsToAdd)
		labelsToAddCopy[provisioningv1.DPUClusterNameLabelKey] = cluster.Cluster.Name
		labelsToAddCopy[provisioningv1.DPUClusterNamespaceLabelKey] = cluster.Cluster.Namespace
		// We hash the DPUCluster name and namespace to keep the name short and within the 63 character limit
		hashedClusterNameNamespace := digest.Short(digest.FromObjects(cluster.Cluster.Name, cluster.Cluster.Namespace), 10)
		secretName := fmt.Sprintf("%s-credentials-%s", p.componentName.String(), hashedClusterNameNamespace)
		serviceAccountName := fmt.Sprintf("%s-%s", p.componentName.String(), hashedClusterNameNamespace)

		// Create a DPUService per cluster
		dpuServicePerClusterCopy, err := p.generatePerClusterDPUService(vars, cluster.Cluster, labelsToAddCopy, hashedClusterNameNamespace, secretName, serviceAccountName)
		if err != nil {
			return nil, err
		}

		objs = append(objs, dpuServicePerClusterCopy)

		// Create a DPUServiceCredentialRequest per cluster. Both the ServiceAccount and the
		// Secret it produces live in the DPF operator namespace, as the consumer of the
		// credentials is the per-cluster DPUService generated above.
		clusterCredReqCopy, err := generateCredentialRequestForCluster(p.dpuServiceCredentialsRequest, credentialRequestTarget{
			namespace:                  vars.Namespace,
			hashedClusterNameNamespace: hashedClusterNameNamespace,
			clusterName:                cluster.Cluster.Name,
			clusterNamespace:           cluster.Cluster.Namespace,
			serviceAccountName:         serviceAccountName,
			secretName:                 secretName,
			secretNamespace:            vars.Namespace,
		}, labelsToAddCopy)
		if err != nil {
			return nil, err
		}

		objs = append(objs, clusterCredReqCopy)

		// Add service account for this cluster to the list
		serviceAccounts = append(serviceAccounts, types.NamespacedName{
			Name:      serviceAccountName,
			Namespace: vars.Namespace,
		})
	}

	// Generate the RBAC and CRDs DPUService after all per-cluster services are created
	rbacAndCRDsDPUServiceCopy, err := p.generateRBACAndCRDsDPUService(vars, labelsToAdd, serviceAccounts)
	if err != nil {
		return nil, err
	}

	objs = append(objs, rbacAndCRDsDPUServiceCopy)

	// return as Objects
	ret := []client.Object{}
	for i := range objs {
		ret = append(ret, objs[i])
	}

	return ret, nil
}

// generateRBACAndCRDsDPUService generates the RBAC and CRDs DPUService with appropriate edits applied
func (p *dpuServicePerDPUClusterObjects) generateRBACAndCRDsDPUService(vars Variables, labelsToAdd map[string]string, serviceAccounts []types.NamespacedName) (*unstructured.Unstructured, error) {
	// Generate the RBAC and CRDs DPUService
	rbacAndCRDsDPUServiceCopy, err := p.templateDPUService.applyDPUServiceEdits(vars, labelsToAdd)
	if err != nil {
		return nil, fmt.Errorf("failed to apply RBAC and CRDs related DPUService edits: %w", err)
	}

	// Adjust the name of the DPUService to match the RBAC and CRDs DPUService name
	rbacAndCRDsDPUServiceCopy.SetName(p.rbacAndCRDsName.String())

	// Add additional values required by the RBAC and CRDs DPUService
	dpuServiceEdits := NewEdits()
	edits := rbacAndCRDEdits(p.componentName.String(), serviceAccounts)

	for _, edit := range edits {
		dpuServiceEdits.AddForKindS(DPUServiceKind, edit)
	}

	// Apply the edits.
	if err := dpuServiceEdits.Apply([]*unstructured.Unstructured{rbacAndCRDsDPUServiceCopy}); err != nil {
		return nil, err
	}

	return rbacAndCRDsDPUServiceCopy, nil
}

// generatePerClusterDPUService generates a per-cluster DPUService with appropriate edits applied
func (p *dpuServicePerDPUClusterObjects) generatePerClusterDPUService(vars Variables, cluster *provisioningv1.DPUCluster, labelsToAdd map[string]string, hashedClusterNameNamespace string, secretName string, serviceAccountName string) (*unstructured.Unstructured, error) {
	// Create a DPUService per cluster and apply the standard edits
	dpuServicePerClusterCopy, err := p.templateDPUService.applyDPUServiceEdits(vars, labelsToAdd)
	if err != nil {
		return nil, fmt.Errorf("failed to apply controller related DPUService edits: %w", err)
	}

	// Adjust the name of the DPUService to include the hashed DPUCluster name and namespace.
	dpuServicePerClusterCopy.SetName(fmt.Sprintf("%s-%s", dpuServicePerClusterCopy.GetName(), hashedClusterNameNamespace))

	saLabels := map[string]string{}
	if p.dpuServiceCredentialsRequest != nil {
		saLabels = map[string]string{
			dpuservicev1.CredentialRequestNameLabelKey:                fmt.Sprintf("%s-%s", p.dpuServiceCredentialsRequest.GetName(), hashedClusterNameNamespace),
			dpuservicev1.CredentialRequestNamespaceLabelKey:           vars.Namespace,
			dpuservicev1.DPUServiceCredentialRequestManagedByLabelKey: dpuservicev1.DPUServiceCredentialRequestManagedByLabelValue,
		}
	}

	dpuServiceEdits := NewEdits()
	edits := perClusterEdits(p.componentName.String(), secretName, serviceAccountName, saLabels)
	if p.extraPerDPUClusterEdits != nil {
		edits = append(edits, p.extraPerDPUClusterEdits(vars, cluster)...)
	}

	for _, edit := range edits {
		dpuServiceEdits.AddForKindS(DPUServiceKind, edit)
	}

	// Add DPUCluster name and namespace labels to the per-dpucluster DPUServices.
	for _, key := range []string{provisioningv1.DPUClusterNameLabelKey, provisioningv1.DPUClusterNamespaceLabelKey} {
		if value, ok := labelsToAdd[key]; ok {
			dpuServiceEdits.AddForKindS(DPUServiceKind, dpuServiceSetServiceDaemonSetLabelEdit(key, value))
		}
	}

	// Apply the edits.
	if err := dpuServiceEdits.Apply([]*unstructured.Unstructured{dpuServicePerClusterCopy}); err != nil {
		return nil, err
	}

	return dpuServicePerClusterCopy, nil
}

// credentialRequestTarget describes what a generated DPUServiceCredentialRequest points at.
type credentialRequestTarget struct {
	// namespace is the namespace the DPUServiceCredentialRequest itself is created in, which is
	// the DPF operator namespace.
	namespace string
	// hashedClusterNameNamespace is appended to the name of the template object to keep the
	// generated name unique per DPUCluster.
	hashedClusterNameNamespace string
	// clusterName and clusterNamespace identify the DPUCluster the ServiceAccount is created in.
	clusterName      string
	clusterNamespace string
	// serviceAccountName is the name of the ServiceAccount created in that DPUCluster. It is
	// created in namespace, the same namespace the request lives in.
	serviceAccountName string
	// secretName and secretNamespace identify the Secret the token is written to. That Secret is
	// always created in the management cluster, but not necessarily in namespace.
	secretName      string
	secretNamespace string
}

// generateCredentialRequestForCluster copies the template DPUServiceCredentialRequest and points it
// at a single DPUCluster.
func generateCredentialRequestForCluster(template *unstructured.Unstructured, target credentialRequestTarget, labelsToAdd map[string]string) (*unstructured.Unstructured, error) {
	// Create DPUServiceCredentialsRequest copy
	clusterCredReqCopy := template.DeepCopy()
	originalCredReqName := clusterCredReqCopy.GetName()
	clusterCredReqCopy.SetName(fmt.Sprintf("%s-%s", originalCredReqName, target.hashedClusterNameNamespace))

	// Apply edits to DPUServiceCredentialsRequest
	if err := NewEdits().
		AddForAll(NamespaceEdit(target.namespace)).
		AddForAll(LabelsEdit(labelsToAdd)).
		AddForAll(dpuServiceCredentialsRequestSetServiceAccountEdit(target.serviceAccountName, target.namespace)).
		AddForAll(dpuServiceCredentialsRequestSetTargetClusterEdit(target.clusterName, target.clusterNamespace)).
		AddForAll(dpuServiceCredentialsRequestSetSecretEdit(target.secretName, target.secretNamespace)).
		Apply([]*unstructured.Unstructured{clusterCredReqCopy}); err != nil {
		return nil, fmt.Errorf("failed to apply edits for cluster %s DPUServiceCredentialsRequest: %w", target.clusterName, err)
	}

	return clusterCredReqCopy, nil
}

// dpuServiceCredentialsRequestSetServiceAccountEdit sets the serviceAccount field in the DPUServiceCredentialsRequest spec
func dpuServiceCredentialsRequestSetServiceAccountEdit(name, namespace string) UnstructuredEdit {
	return func(obj *unstructured.Unstructured) error {
		// Validate we're dealing with the correct type
		if obj.GetKind() != dpuservicev1.DPUServiceCredentialRequestKind {
			return fmt.Errorf("unexpected object kind %s, expected DPUServiceCredentialRequest", obj.GetKind())
		}
		if err := unstructured.SetNestedField(obj.UnstructuredContent(), name, "spec", "serviceAccount", "name"); err != nil {
			return fmt.Errorf("error while setting serviceAccount name: %w", err)
		}
		if err := unstructured.SetNestedField(obj.UnstructuredContent(), namespace, "spec", "serviceAccount", "namespace"); err != nil {
			return fmt.Errorf("error while setting serviceAccount namespace: %w", err)
		}
		return nil
	}
}

// dpuServiceCredentialsRequestSetTargetClusterEdit sets the targetCluster field in the DPUServiceCredentialsRequest spec
func dpuServiceCredentialsRequestSetTargetClusterEdit(name, namespace string) UnstructuredEdit {
	return func(obj *unstructured.Unstructured) error {
		// Validate we're dealing with the correct type
		if obj.GetKind() != dpuservicev1.DPUServiceCredentialRequestKind {
			return fmt.Errorf("unexpected object kind %s, expected DPUServiceCredentialRequest", obj.GetKind())
		}
		if err := unstructured.SetNestedField(obj.UnstructuredContent(), name, "spec", "targetCluster", "name"); err != nil {
			return fmt.Errorf("error while setting targetCluster name: %w", err)
		}
		if err := unstructured.SetNestedField(obj.UnstructuredContent(), namespace, "spec", "targetCluster", "namespace"); err != nil {
			return fmt.Errorf("error while setting targetCluster namespace: %w", err)
		}
		return nil
	}
}

// dpuServiceCredentialsRequestSetSecretEdit sets the secret field in the DPUServiceCredentialsRequest spec
func dpuServiceCredentialsRequestSetSecretEdit(name, namespace string) UnstructuredEdit {
	return func(obj *unstructured.Unstructured) error {
		// Validate we're dealing with the correct type
		if obj.GetKind() != dpuservicev1.DPUServiceCredentialRequestKind {
			return fmt.Errorf("unexpected object kind %s, expected DPUServiceCredentialRequest", obj.GetKind())
		}
		if err := unstructured.SetNestedField(obj.UnstructuredContent(), name, "spec", "secret", "name"); err != nil {
			return fmt.Errorf("error while setting secret name: %w", err)
		}
		if err := unstructured.SetNestedField(obj.UnstructuredContent(), namespace, "spec", "secret", "namespace"); err != nil {
			return fmt.Errorf("error while setting secret namespace: %w", err)
		}
		return nil
	}
}

// areDPUServicesReady checks whether the DPUServices are ready. Based on the versionValidation input passed,
// this function also checks if the DPUServices are matching the DPF version.
// It also verifies that the expected count of DPUServices (1 RBAC/CRDs + N per-cluster) matches the actual count.
func (p *dpuServicePerDPUClusterObjects) areDPUServicesReady(ctx context.Context, c client.Client, namespace string, dpuClusterCount int, versionValidation bool) []error {
	var errs []error

	// List all DPUServices with our component label
	dpuServiceList := &dpuservicev1.DPUServiceList{}
	if err := c.List(ctx, dpuServiceList,
		client.InNamespace(namespace),
		client.MatchingLabels{operatorv1.DPFComponentLabelKey: p.Name().String()}); err != nil {
		errs = append(errs, fmt.Errorf("failed to list DPUServices: %w", err))
		return errs
	}

	// Verify we have the expected number of DPUServices (1 RBAC/CRDs + N per-cluster)
	expectedDPUServiceCount := 1 + dpuClusterCount
	if len(dpuServiceList.Items) != expectedDPUServiceCount {
		errs = append(errs, fmt.Errorf("expected %d DPUServices (1 RBAC/CRDs + %d per-cluster), found %d",
			expectedDPUServiceCount, dpuClusterCount, len(dpuServiceList.Items)))
	}

	// Check all DPUServices are ready and optionally validate version
	for _, dpuService := range dpuServiceList.Items {
		if versionValidation {
			if dpuService.GetLabels()[release.DPFVersionLabelKey] != "" && dpuService.GetLabels()[release.DPFVersionLabelKey] != release.DPFVersion() {
				errs = append(errs, fmt.Errorf("DPUService %s/%s has version %s, want %s",
					dpuService.GetNamespace(), dpuService.GetName(), dpuService.GetLabels()[release.DPFVersionLabelKey], release.DPFVersion()))
				continue
			}
		}

		if !conditions.IsTrue(&dpuService, conditions.TypeReady) {
			errs = append(errs, fmt.Errorf("%s related DPUService %s/%s is not ready", p.componentName.String(), namespace, dpuService.GetName()))
		}
	}

	return errs
}

// areDPUServiceCredentialRequestsReady checks whether the DPUServiceCredentialRequests belonging to
// the given component are ready.
// Based on the versionValidation input passed, this function also checks if the DPUServiceCredentialRequests are matching the DPF version.
// It also verifies that the expected count of DPUServiceCredentialRequests (N per-cluster) matches the actual count.
func areDPUServiceCredentialRequestsReady(ctx context.Context, c client.Client, componentName operatorv1.ComponentName, namespace string, expectedClusterCount int, versionValidation bool) []error {
	var errs []error

	// List all DPUServiceCredentialRequests with our component label
	dpuServiceCredentialRequestList := &dpuservicev1.DPUServiceCredentialRequestList{}
	if err := c.List(ctx, dpuServiceCredentialRequestList,
		client.InNamespace(namespace),
		client.MatchingLabels{operatorv1.DPFComponentLabelKey: componentName.String()}); err != nil {
		errs = append(errs, fmt.Errorf("failed to list DPUServiceCredentialRequests: %w", err))
		return errs
	}

	// Verify we have the expected number of DPUServiceCredentialRequests
	if len(dpuServiceCredentialRequestList.Items) != expectedClusterCount {
		errs = append(errs, fmt.Errorf("expected %d DPUServiceCredentialRequests, found %d", expectedClusterCount, len(dpuServiceCredentialRequestList.Items)))
	}

	// Check all DPUServiceCredentialRequests are ready and optionally validate version
	for _, credReq := range dpuServiceCredentialRequestList.Items {
		if versionValidation {
			if credReq.GetLabels()[release.DPFVersionLabelKey] != "" && credReq.GetLabels()[release.DPFVersionLabelKey] != release.DPFVersion() {
				errs = append(errs, fmt.Errorf("DPUServiceCredentialRequest %s/%s has version %s, want %s",
					credReq.GetNamespace(), credReq.GetName(), credReq.GetLabels()[release.DPFVersionLabelKey], release.DPFVersion()))
				continue
			}
		}

		if !conditions.IsTrue(&credReq, conditions.TypeReady) {
			errs = append(errs, fmt.Errorf("%s related DPUServiceCredentialRequest %s/%s is not ready", componentName.String(), namespace, credReq.GetName()))
		}
	}

	return errs
}

// IsReadyForUpgrade reports the readiness of the objects. It returns an error when any of the resources is not
// ready.
func (p *dpuServicePerDPUClusterObjects) IsReadyForUpgrade(ctx context.Context, c client.Client, config *operatorv1.DPFOperatorConfig) error {
	shouldSkip, err := ShouldSkipUpgradeCheck(p.Name(), *config.Status.Version)
	if err != nil {
		return fmt.Errorf("determine if component %s should skip upgrade check: %w", p.Name(), err)
	}
	if shouldSkip {
		return nil
	}

	var errs []error //nolint:prealloc // final size depends on the variadic-spread results below, not known upfront

	// List DPUClusters to determine expected count
	dpuClusterList := &provisioningv1.DPUClusterList{}
	if err := c.List(ctx, dpuClusterList); err != nil {
		return fmt.Errorf("failed to list DPUClusters: %w", err)
	}
	dpuClusterCount := p.matchingClusterCount(dpuClusterList.Items)

	errs = append(errs, p.areDPUServicesReady(ctx, c, config.GetNamespace(), dpuClusterCount, false)...)
	errs = append(errs, areDPUServiceCredentialRequestsReady(ctx, c, p.Name(), config.GetNamespace(), dpuClusterCount, false)...)

	return kerrors.NewAggregate(errs)
}

// IsReady reports the readiness of the objects as well as the version state. It returns
// an error when any of the resources is not ready.
func (p *dpuServicePerDPUClusterObjects) IsReady(ctx context.Context, c client.Client, namespace string) error {
	var errs []error //nolint:prealloc // final size depends on the variadic-spread results below, not known upfront

	// List DPUClusters to determine expected count
	dpuClusterList := &provisioningv1.DPUClusterList{}
	if err := c.List(ctx, dpuClusterList); err != nil {
		return fmt.Errorf("failed to list DPUClusters: %w", err)
	}
	dpuClusterCount := p.matchingClusterCount(dpuClusterList.Items)

	errs = append(errs, p.areDPUServicesReady(ctx, c, namespace, dpuClusterCount, true)...)
	errs = append(errs, areDPUServiceCredentialRequestsReady(ctx, c, p.Name(), namespace, dpuClusterCount, true)...)

	return kerrors.NewAggregate(errs)
}
