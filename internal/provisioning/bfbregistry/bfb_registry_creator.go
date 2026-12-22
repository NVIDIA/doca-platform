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
	"os"
	"path/filepath"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	PodName = "bfb-registry"
	// NodePortConfigMapName is the ConfigMap in which earlier releases stored the NodePort of
	// the bfb-registry Service. Their Service was owned by the leader Pod and therefore
	// garbage collected when the leader changed, so the leader kept the port there to create
	// it again with the port that is baked into DPU OS cloud-init. The Service is owned by
	// the DPF Operator now, which only reads the ConfigMap, to carry the port over when it
	// replaces the Service of such a release.
	NodePortConfigMapName = "bfb-registry-nodeport"
	// NodePortConfigMapKey is the key of NodePortConfigMapName holding the https NodePort.
	NodePortConfigMapKey = "https"
	LabelPartOf          = "app.kubernetes.io/part-of"
	LabelDPUComponent    = "dpu.nvidia.com/component"
	LabelValue           = "bfb-registry"
	ContainerPort        = 8082
	// HTTPSContainerPort is the only port the bfb-registry container exposes after the
	// HTTPS migration; the plain-HTTP listener is removed (LLD task 4 §5).
	HTTPSContainerPort = 8443
	BFBHostPath        = "/var/lib/nvidia/dpf/bfb"
	// BMCDiagnosticsDir is the directory of the BFB volume that holds the BMC diagnostics
	// archives. The registry web server must not expose it.
	BMCDiagnosticsDir = "bmc-diagnostics"

	// ServerCertSecretName is the Secret (and Certificate CR) holding the bfb-registry
	// HTTPS server certificate, issued by the platform CA Issuer.
	ServerCertSecretName = "bfb-registry-server-cert"
)

// BFBRoot is where the controller mounts the BFB volume.
var BFBRoot = "/bfb"

// EnsureBMCDiagnosticsDir creates the archive directory as the controller's own user, before any
// Pod mounts it: a missing directory is created by Kubernetes as root, and then the collection
// Jobs cannot write to it. A failure only costs the archives, never the serving of OS images.
func EnsureBMCDiagnosticsDir(ctx context.Context) {
	if err := os.MkdirAll(filepath.Join(BFBRoot, BMCDiagnosticsDir), 0o770); err != nil {
		log.FromContext(ctx).Error(err, "creating the BMC diagnostics directory on the BFB volume")
	}
}

// RegistryPodLabels are the labels of the registry Pods. The bfb-registry Service selects the
// Pods by them.
func RegistryPodLabels() map[string]string {
	return map[string]string{
		LabelPartOf:       LabelValue,
		LabelDPUComponent: LabelValue,
	}
}

// APIServerVIPFromDMSPodEnvs extracts the KUBERNETES_SERVICE_HOST value from the DMS Pod
// environment strings ("KEY=VALUE", built from the provisioning controller's --dms-pod-envs
// flag, which the operator populates from DPFOperatorConfig KubernetesAPIServerVIP). It returns
// "" when the variable is not present. This is the VIP the hostagent/DMS Pod uses to reach the
// bfb-registry NodePort, and the host of the registry address for the Redfish install. The DPF
// Operator puts the same VIP in the SANs of the server certificate.
func APIServerVIPFromDMSPodEnvs(envs []string) string {
	const prefix = "KUBERNETES_SERVICE_HOST="
	for _, e := range envs {
		if strings.HasPrefix(e, prefix) {
			return strings.TrimPrefix(e, prefix)
		}
	}
	return ""
}
