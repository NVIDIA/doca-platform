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

package inventory

import (
	"fmt"
	"maps"
	"slices"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	bfbRegistryAgentName      = "registry-agent"
	bfbRegistryBFBVolumeName  = "bfb"
	bfbRegistryCAVolumeName   = "ca-trust-bundle"
	bfbRegistryHTTPSPortName  = "https"
	bfbRegistryUploadPortName = "upload"
	bfbRegistryUploadPortEnv  = "NGINX_UPLOAD_PORT"
	bfbRegistryUploadConfPath = "/nginx/upload.conf.template"
	bfbRegistryCADirFlag      = "-ca-dir"
)

// editRegistryObjs returns the bfb-registry objects of the embedded manifest with the edits of the
// Operator applied.
//
// The Operator owns the ConfigMap, the Service and the server Certificate in every mode, so that
// they do not depend on which Pod serves the registry. The registry Pods are a DaemonSet in both
// layouts, which is not emitted while the registry is disabled. The ServiceAccount, its RBAC and
// the client Certificate of the provisioning controller are only emitted for the node-local
// layout.
func (p *provisioningControllerObjects) editRegistryObjs(vars Variables, labelsToAdd map[string]string) ([]*unstructured.Unstructured, error) {
	objs := make([]*unstructured.Unstructured, 0, len(p.bfbRegistryObjects))
	for i := range p.bfbRegistryObjects {
		if !bfbRegistryObjectEmitted(p.bfbRegistryObjects[i], vars) {
			continue
		}
		objs = append(objs, p.bfbRegistryObjects[i].DeepCopy())
	}
	// LabelsEdit mutates the map it is given; clone so shared-storage objects keep
	// only the ApplySet / component labels, not ConfigMap labels copied in-place.
	err := NewEdits().
		AddForAll(NamespaceEdit(vars.Namespace), LabelsEdit(maps.Clone(labelsToAdd))).
		AddForKind(ServiceKind, bfbRegistryServiceEdit(vars)).
		AddForKind(CertificateKind, bfbRegistryCertificateEdit(vars), p.holdLeafIssuerEdit(vars)).
		AddForKindS(DaemonSetKind,
			ImagePullSecretsEditForDaemonSetEdit(vars.ImagePullSecrets...),
			NodeAffinityEdit(&controlPlaneNodeAffinity),
			TolerationsEdit(controlPlaneTolerations),
			bfbRegistryDaemonSetEdit(vars)).
		Apply(objs)
	if err != nil {
		return nil, err
	}
	return objs, nil
}

// bfbRegistryObjectEmitted reports whether obj of the bfb-registry manifest is part of the desired
// inventory for vars.
func bfbRegistryObjectEmitted(obj *unstructured.Unstructured, vars Variables) bool {
	switch ObjectKind(obj.GetKind()) {
	case DaemonSetKind:
		return !BFBRegistryDisabled(vars)
	case ServiceAccountKind, ClusterRoleKind, ClusterRoleBindingKind, RoleKind, RoleBindingKind,
		ValidatingAdmissionPolicyKind, ValidatingAdmissionPolicyBindingKind:
		return BFBRegistryNodeLocal(vars)
	case CertificateKind:
		return obj.GetName() != bfbregistry.ClientCertName || BFBRegistryNodeLocal(vars)
	default:
		return true
	}
}

// bfbRegistryServiceEdit sets the IP families of the Service (see bfbRegistryServiceFamilies), and
// carries the NodePort of a previous release over to it. A Service created by an earlier release
// is owned by the provisioning controller Pod that was leader, so it is garbage collected when that
// Pod goes away, and the Operator creates it again. The port it had is written into the cloud-init
// of every DPU provisioned meanwhile and has to stay.
func bfbRegistryServiceEdit(vars Variables) UnstructuredEdit {
	return func(obj *unstructured.Unstructured) error {
		if policy, families, ok := bfbRegistryServiceFamilies(vars); ok {
			names := make([]string, 0, len(families))
			for _, family := range families {
				names = append(names, string(family))
			}
			if err := unstructured.SetNestedField(obj.Object, string(policy), "spec", "ipFamilyPolicy"); err != nil {
				return fmt.Errorf("set ipFamilyPolicy of Service %s: %w", obj.GetName(), err)
			}
			if err := unstructured.SetNestedStringSlice(obj.Object, names, "spec", "ipFamilies"); err != nil {
				return fmt.Errorf("set ipFamilies of Service %s: %w", obj.GetName(), err)
			}
		}
		nodePort := vars.DPFProvisioningController.BFBRegistryNodePort
		if nodePort == 0 {
			return nil
		}
		ports, found, err := unstructured.NestedSlice(obj.Object, "spec", "ports")
		if err != nil {
			return fmt.Errorf("read ports of Service %s: %w", obj.GetName(), err)
		}
		if !found {
			return fmt.Errorf("service %s has no ports", obj.GetName())
		}
		for i := range ports {
			port, ok := ports[i].(map[string]interface{})
			if !ok || port["name"] != bfbRegistryHTTPSPortName {
				continue
			}
			port["nodePort"] = int64(nodePort)
		}
		return unstructured.SetNestedSlice(obj.Object, ports, "spec", "ports")
	}
}

// bfbRegistryCertificateEdit sets the names and addresses the clients connect to on the server
// Certificate.
func bfbRegistryCertificateEdit(vars Variables) UnstructuredEdit {
	return func(obj *unstructured.Unstructured) error {
		if obj.GetName() != bfbregistry.ServerCertSecretName {
			return nil
		}
		// The IPv4 values first, so that a deployment without IPv6 keeps its SANs.
		vips := []string{ptr.Deref(vars.KubernetesAPIServerVIP, ""), ptr.Deref(vars.KubernetesAPIServerVIPv6, "")}
		var loadBalancers []string
		if registry := vars.DPFProvisioningController.Registry; registry != nil {
			loadBalancers = []string{ptr.Deref(registry.LoadBalancerAddress, ""), ptr.Deref(registry.LoadBalancerAddressv6, "")}
		}
		dnsNames, ipAddresses := bfbregistry.ServerCertSANs(vars.Namespace, vips, loadBalancers)
		if err := unstructured.SetNestedStringSlice(obj.Object, dnsNames, "spec", "dnsNames"); err != nil {
			return fmt.Errorf("set dnsNames of Certificate %s: %w", obj.GetName(), err)
		}
		if len(ipAddresses) == 0 {
			unstructured.RemoveNestedField(obj.Object, "spec", "ipAddresses")
			return nil
		}
		if err := unstructured.SetNestedStringSlice(obj.Object, ipAddresses, "spec", "ipAddresses"); err != nil {
			return fmt.Errorf("set ipAddresses of Certificate %s: %w", obj.GetName(), err)
		}
		return nil
	}
}

// bfbRegistryDaemonSetEdit sets the images and listeners on the registry DaemonSet. The manifest is the
// node-local layout, which also gets the name of the CA trust bundle ConfigMap. The shared-volume
// layout only mounts the BFB PVC read-only, without the registry-agent, the upload server and the
// identity they need.
func bfbRegistryDaemonSetEdit(vars Variables) StructuredEdit {
	return func(obj client.Object) error {
		ds, ok := obj.(*appsv1.DaemonSet)
		if !ok {
			return fmt.Errorf("unexpected object %s. expected DaemonSet", obj.GetObjectKind().GroupVersionKind())
		}
		image := vars.Images[operatorv1.BFBRegistryName.String()]
		if image == "" {
			return fmt.Errorf("image for %q not found in variables", operatorv1.BFBRegistryName)
		}
		podSpec := &ds.Spec.Template.Spec
		for i := range podSpec.InitContainers {
			podSpec.InitContainers[i].Image = image
		}
		for i := range podSpec.Containers {
			c := &podSpec.Containers[i]
			c.Image = image
			if c.Name != bfbregistry.PodName || !bfbRegistryListensOnIPv6(vars) {
				continue
			}
			// Keep the manifest's startup script unchanged for IPv4. For IPv6, write
			// separate listen directives so uploads stay on the mTLS-only server.
			if len(c.Command) != 3 || c.Command[0] != "/bin/sh" || c.Command[1] != "-c" {
				return fmt.Errorf("expected a shell command for the %s container", c.Name)
			}
			listeners := `echo "listen [::]:${NGINX_HTTPS_PORT} ssl ipv6only=on;" > /nginx/listen-ipv6.conf && `
			if BFBRegistryNodeLocal(vars) {
				listeners += `echo "listen [::]:${NGINX_UPLOAD_PORT} ssl ipv6only=on;" > /nginx/listen-upload-ipv6.conf && `
			}
			c.Command[2] = listeners + c.Command[2]
		}

		if vars.DPFProvisioningController.BFBRegistryLayout != BFBRegistryLayoutSharedVolume {
			name := vars.CATrustBundleConfigMapName
			if name == "" {
				name = operatorv1.DefaultCATrustBundleConfigMapName
			}
			for i := range podSpec.Volumes {
				if podSpec.Volumes[i].Name == bfbRegistryCAVolumeName && podSpec.Volumes[i].ConfigMap != nil {
					podSpec.Volumes[i].ConfigMap.Name = name
				}
			}
			return nil
		}

		claim := vars.DPFProvisioningController.BFBRegistryVolumeClaim
		if claim == "" {
			return fmt.Errorf("the registry DaemonSet needs the name of the BFB PVC")
		}
		// Set rather than cleared: the API server keeps the deprecated serviceAccount field of a
		// node-local DaemonSet and copies it back into an empty serviceAccountName.
		podSpec.ServiceAccountName = "default"
		podSpec.InitContainers = nil
		podSpec.Containers = slices.DeleteFunc(podSpec.Containers, func(c corev1.Container) bool {
			return c.Name == bfbRegistryAgentName
		})
		for i := range podSpec.Containers {
			c := &podSpec.Containers[i]
			c.Env = slices.DeleteFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == bfbRegistryUploadPortEnv })
			c.Ports = slices.DeleteFunc(c.Ports, func(p corev1.ContainerPort) bool { return p.Name == bfbRegistryUploadPortName })
			c.VolumeMounts = slices.DeleteFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool {
				return m.Name == bfbRegistryCAVolumeName || m.MountPath == bfbRegistryUploadConfPath
			})
			for j := range c.VolumeMounts {
				if c.VolumeMounts[j].Name == bfbRegistryBFBVolumeName {
					c.VolumeMounts[j].ReadOnly = true
				}
			}
			if k := slices.Index(c.Command, bfbRegistryCADirFlag); k >= 0 && k+1 < len(c.Command) {
				c.Command = slices.Delete(c.Command, k, k+2)
			}
		}
		podSpec.Volumes = slices.DeleteFunc(podSpec.Volumes, func(v corev1.Volume) bool {
			return v.Name == bfbRegistryCAVolumeName
		})
		for i := range podSpec.Volumes {
			if podSpec.Volumes[i].Name == bfbRegistryBFBVolumeName {
				podSpec.Volumes[i].VolumeSource = corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim, ReadOnly: true},
				}
			}
		}
		return nil
	}
}

// bfbRegistryServiceFamilies returns the IP family policy and the IP families of the bfb-registry
// Service, preferred first, and whether the Operator sets them. In Zero Trust the Service serves
// the DPUs in their family and the BMCs:
//   - IPv6: [IPv6], or [IPv6, IPv4] when kubernetesAPIServerVIP or registry.loadBalancerAddress is
//     set, because the BMCs reached over IPv4 then download through it;
//   - DualStack: [IPv6, IPv4].
//
// IPv4 and Host-Trusted leave the families to the cluster, as before. The policy can't change
// after DPFOperatorConfig is created, and deleting DPFOperatorConfig deletes the Service, so a
// Service never has to move to other families.
func bfbRegistryServiceFamilies(vars Variables) (corev1.IPFamilyPolicy, []corev1.IPFamily, bool) {
	if vars.DPFProvisioningController.DeploymentMode != operatorv1.DeploymentModeZeroTrust {
		return "", nil, false
	}
	v4, v6 := corev1.IPv4Protocol, corev1.IPv6Protocol
	switch vars.Networking.IPFamilyPolicy {
	case operatorv1.IPFamilyPolicyIPv6:
		if ptr.Deref(vars.KubernetesAPIServerVIP, "") != "" || ptr.Deref(registryLoadBalancerAddress(vars), "") != "" {
			return corev1.IPFamilyPolicyRequireDualStack, []corev1.IPFamily{v6, v4}, true
		}
		return corev1.IPFamilyPolicySingleStack, []corev1.IPFamily{v6}, true
	case operatorv1.IPFamilyPolicyDualStack:
		return corev1.IPFamilyPolicyRequireDualStack, []corev1.IPFamily{v6, v4}, true
	}
	return "", nil, false
}

// registryLoadBalancerAddress returns registry.loadBalancerAddress, the registry address of the IPv4
// clients behind a load balancer, or nil when it isn't set.
func registryLoadBalancerAddress(vars Variables) *string {
	if vars.DPFProvisioningController.Registry == nil {
		return nil
	}
	return vars.DPFProvisioningController.Registry.LoadBalancerAddress
}

// bfbRegistryListensOnIPv6 tells whether the registry Pods listen on IPv6 as well: whenever their
// Service has IPv6, that is with ipFamilyPolicy IPv6 and DualStack in Zero Trust.
func bfbRegistryListensOnIPv6(vars Variables) bool {
	_, families, ok := bfbRegistryServiceFamilies(vars)
	return ok && slices.Contains(families, corev1.IPv6Protocol)
}
