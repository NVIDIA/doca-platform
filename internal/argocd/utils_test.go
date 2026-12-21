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

package argocd

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/dpucluster"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestNewArgoCDClusterSecretEndpoint checks Service endpoints and preserved credentials.
func TestNewArgoCDClusterSecretEndpoint(t *testing.T) {
	for _, tt := range []struct {
		name           string
		clusterType    string
		external       string
		want           string
		missingService bool
	}{
		{
			name:        "Kamaji IPv4 VIP",
			clusterType: "kamaji",
			external:    "https://192.0.2.10:30367",
			want:        "https://tenant.management.svc:6443",
		},
		{
			name:        "Kamaji IPv6 VIP",
			clusterType: "kamaji",
			external:    "https://[2001:db8::10]:30367",
			want:        "https://tenant.management.svc:6443",
		},
		{
			name:           "static IPv4",
			clusterType:    "static",
			external:       "https://192.0.2.10:6443",
			want:           "https://192.0.2.10:6443",
			missingService: true,
		},
		{
			name:           "static IPv6",
			clusterType:    "static",
			external:       "https://[2001:db8::10]:6443",
			want:           "https://[2001:db8::10]:6443",
			missingService: true,
		},
		{
			name:           "Kamaji Service not ready",
			clusterType:    "kamaji",
			external:       "https://192.0.2.10:30367",
			missingService: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := context.Background()
			cluster := &provisioningv1.DPUCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "tenant",
					Namespace: "management",
				},
				Spec: provisioningv1.DPUClusterSpec{
					Type:       tt.clusterType,
					Kubeconfig: "admin",
				},
			}
			kubeconfig := &api.Config{
				Clusters: map[string]*api.Cluster{"tenant": {
					Server:                   tt.external,
					CertificateAuthorityData: []byte("ca"),
					TLSServerName:            "tenant.management.svc",
				}},
				AuthInfos: map[string]*api.AuthInfo{"admin": {
					ClientCertificateData: []byte("cert"),
					ClientKeyData:         []byte("key"),
				}},
				Contexts: map[string]*api.Context{"admin": {
					Cluster:  "tenant",
					AuthInfo: "admin",
				}},
				CurrentContext: "admin",
			}
			data, err := clientcmd.Write(*kubeconfig)
			g.Expect(err).NotTo(HaveOccurred())
			objects := []client.Object{&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "admin",
					Namespace: "management",
				},
				Data: map[string][]byte{"super-admin.conf": data},
			}}
			if !tt.missingService {
				objects = append(objects, &corev1.Service{
					ObjectMeta: cluster.ObjectMeta,
					Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{
						Name:     "kube-apiserver",
						Protocol: corev1.ProtocolTCP,
						Port:     6443,
						NodePort: 30367,
					}}},
				})
			}
			c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(objects...).Build()
			config := dpucluster.NewConfig(c, cluster)
			secret, err := NewArgoCDClusterSecret(ctx, kubeconfig, "argocd", config)
			if tt.want == "" {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(string(secret.Data["server"])).To(Equal(tt.want))
			var credentials struct {
				TLSClientConfig struct {
					CAData     []byte
					KeyData    []byte
					CertData   []byte
					ServerName string
					Insecure   bool
				}
			}
			g.Expect(json.Unmarshal(secret.Data["config"], &credentials)).To(Succeed())
			g.Expect(credentials.TLSClientConfig.CAData).To(Equal([]byte("ca")))
			g.Expect(credentials.TLSClientConfig.KeyData).To(Equal([]byte("key")))
			g.Expect(credentials.TLSClientConfig.CertData).To(Equal([]byte("cert")))
			g.Expect(credentials.TLSClientConfig.ServerName).To(Equal("tenant.management.svc"))
			g.Expect(credentials.TLSClientConfig.Insecure).To(BeFalse())
			g.Expect(kubeconfig.Clusters["tenant"].Server).To(Equal(tt.external))
		})
	}
}

func Test_GetApplicationName(t *testing.T) {
	t.Run("returns the plain concatenation when within the DNS-1035 label limit", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(GetApplicationName("my-cluster", "hbn-7ncp8")).To(Equal("my-cluster-hbn-7ncp8"))
	})

	t.Run("bounds the name to the DNS-1035 label limit when it would overflow", func(t *testing.T) {
		g := NewWithT(t)
		clusterName := strings.Repeat("a", 60)
		dpuServiceName := strings.Repeat("b", 30)

		name := GetApplicationName(clusterName, dpuServiceName)
		g.Expect(len(name)).To(BeNumerically("<=", validation.DNS1035LabelMaxLength))
		// The result must remain a valid DNS-1035 label so it can be used as a Service name.
		g.Expect(validation.IsDNS1035Label(name)).To(BeEmpty())
	})

	t.Run("is deterministic for the same inputs", func(t *testing.T) {
		g := NewWithT(t)
		clusterName := strings.Repeat("a", 60)
		dpuServiceName := strings.Repeat("b", 30)

		g.Expect(GetApplicationName(clusterName, dpuServiceName)).
			To(Equal(GetApplicationName(clusterName, dpuServiceName)))
	})

	t.Run("produces different names for different inputs that share a truncated prefix", func(t *testing.T) {
		g := NewWithT(t)
		clusterName := strings.Repeat("a", 60)

		g.Expect(GetApplicationName(clusterName, "service-one")).
			NotTo(Equal(GetApplicationName(clusterName, "service-two")))
	})
}

func Test_NewAppProject(t *testing.T) {
	// This causes scale issues in case other objects not managed by ArgoCD are constantly updated in the same namespace
	t.Run("does not enable orphaned resources monitoring", func(t *testing.T) {
		g := NewWithT(t)
		project := NewAppProject("argocd", AppProjectNameDPU, nil, "dpf-operator-system")

		// A non-nil value, even an empty one, enables monitoring in ArgoCD.
		g.Expect(project.Spec.OrphanedResources).To(BeNil())

		raw, err := json.Marshal(project)
		g.Expect(err).ToNot(HaveOccurred())
		g.Expect(string(raw)).ToNot(ContainSubstring("orphanedResources"))
	})
}
