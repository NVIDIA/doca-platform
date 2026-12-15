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

package dpucluster

import (
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestConfigInClusterEndpoint checks endpoint selection and preserved kubeconfig credentials.
func TestConfigInClusterEndpoint(t *testing.T) {
	for _, tt := range []struct {
		name      string
		kind      string
		external  string
		want      string
		port      int32
		noService bool
		wrongPort bool
		wantErr   bool
	}{
		{
			name:     "Kamaji IPv4 VIP",
			kind:     "kamaji",
			external: "https://192.0.2.10:30367",
			port:     6443,
			want:     "https://tenant.management.svc:6443",
		},
		{
			name:     "Kamaji IPv6 VIP",
			kind:     "kamaji",
			external: "https://[2001:db8::10]:30367",
			port:     30443,
			want:     "https://tenant.management.svc:30443",
		},
		{
			name:      "static IPv4",
			kind:      "static",
			external:  "https://192.0.2.10:6443",
			noService: true,
			want:      "https://192.0.2.10:6443",
		},
		{
			name:      "static IPv6",
			kind:      "static",
			external:  "https://[2001:db8::10]:6443",
			noService: true,
			want:      "https://[2001:db8::10]:6443",
		},
		{
			name:      "missing Service",
			kind:      "kamaji",
			external:  "https://192.0.2.10:30367",
			noService: true,
			wantErr:   true,
		},
		{
			name:      "missing API port",
			kind:      "kamaji",
			external:  "https://192.0.2.10:30367",
			port:      6443,
			wrongPort: true,
			wantErr:   true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			cluster := &provisioningv1.DPUCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "tenant",
					Namespace: "management",
				},
				Spec: provisioningv1.DPUClusterSpec{
					Type:       tt.kind,
					Kubeconfig: "admin",
				},
			}
			raw := api.Config{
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
			data, err := clientcmd.Write(raw)
			g.Expect(err).NotTo(HaveOccurred())
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "admin",
					Namespace: "management",
				},
				Data: map[string][]byte{"super-admin.conf": data},
			}
			objects := []client.Object{secret}
			if !tt.noService {
				portName := "kube-apiserver"
				if tt.wrongPort {
					portName = "metrics"
				}
				objects = append(objects, &corev1.Service{
					ObjectMeta: cluster.ObjectMeta,
					Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{
						{
							Name:     "metrics",
							Protocol: corev1.ProtocolTCP,
							Port:     8080,
						},
						{
							Name:     portName,
							Protocol: corev1.ProtocolTCP,
							Port:     tt.port,
							NodePort: 30367,
						},
					}},
				})
			}
			c := fakeTestEnv.fakeKubeClient(withObjects(objects...))
			config := NewConfig(c, cluster)
			// The default must work without a management Service or API port.
			externalREST, err := config.restConfig(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(externalREST.Host).To(Equal(tt.external))
			override := NewConfig(c, cluster, ClientOptionConfigHost{Host: "https://override:6443"})
			overrideREST, err := override.restConfig(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(overrideREST.Host).To(Equal("https://override:6443"))
			rest, err := config.restConfig(ctx, ClientOptionInClusterEndpoint{Enabled: true})
			if tt.wantErr {
				g.Expect(err).To(HaveOccurred())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(rest.Host).To(Equal(tt.want))
			g.Expect(rest.CAData).To(Equal([]byte("ca")))
			g.Expect(rest.CertData).To(Equal([]byte("cert")))
			g.Expect(rest.KeyData).To(Equal([]byte("key")))
			g.Expect(rest.Insecure).To(BeFalse())
			g.Expect(rest.ServerName).To(Equal("tenant.management.svc"))
			exported, err := config.Kubeconfig(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(exported.Clusters["tenant"].Server).To(Equal(tt.external))
			server, err := config.Server(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(server).To(Equal(tt.external))
			optedIn := NewConfig(c, cluster, ClientOptionInClusterEndpoint{Enabled: true})
			optOutREST, err := optedIn.restConfig(ctx, ClientOptionInClusterEndpoint{Enabled: false})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(optOutREST.Host).To(Equal(tt.external))
			constructorREST, err := optedIn.restConfig(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(constructorREST.Host).To(Equal(tt.want))
			overridden := NewConfig(c, cluster, ClientOptionConfigHost{Host: "https://test-transport:6443"})
			overriddenREST, err := overridden.restConfig(ctx, ClientOptionInClusterEndpoint{Enabled: true})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(overriddenREST.Host).To(Equal("https://test-transport:6443"))
			overriddenServer, err := overridden.Server(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(overriddenServer).To(Equal(tt.external))

			stored := &corev1.Secret{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(secret), stored)).To(Succeed())
			g.Expect(stored.Data).To(Equal(secret.Data))
		})
	}
}

// TestEndpointOptionDefaults checks defaults and explicit overrides for both entry points.
func TestEndpointOptionDefaults(t *testing.T) {
	g := NewWithT(t)
	g.Expect(makeRemoteCacheOptions().inClusterEndpoint).To(BeFalse())
	g.Expect(makeRemoteCacheOptions(OptionInClusterEndpoint{Enabled: true}).inClusterEndpoint).To(BeTrue())
	g.Expect(makeRemoteCacheOptions(OptionInClusterEndpoint{Enabled: true}, OptionInClusterEndpoint{Enabled: false}).inClusterEndpoint).To(BeFalse())
}
