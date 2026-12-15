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

package helm_test

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const monitoringDir = "../../deploy/helmfiles"

// TestMonitoringGatewayServicePatch checks that only the collector Service family policy changes.
func TestMonitoringGatewayServicePatch(t *testing.T) {
	g := NewWithT(t)
	data, err := os.ReadFile(filepath.Join(monitoringDir, "monitoring.yaml"))
	g.Expect(err).NotTo(HaveOccurred())
	decoder := kyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var renderer string
	for {
		var document struct {
			Releases []struct {
				Name         string
				PostRenderer string
			}
		}
		err := decoder.Decode(&document)
		if err == io.EOF {
			break
		}
		g.Expect(err).NotTo(HaveOccurred())
		for _, release := range document.Releases {
			if release.Name == "opentelemetry-collector" {
				renderer = release.PostRenderer
			}
		}
	}
	g.Expect(renderer).NotTo(BeEmpty())
	for _, primary := range []string{"192.0.2.10", "2001:db8::10"} {
		t.Run(primary, func(t *testing.T) {
			g := NewWithT(t)
			original := &corev1.Service{}
			original.APIVersion = "v1"
			original.Kind = "Service"
			original.Name = "opentelemetry-collector"
			original.Namespace = "dpf-operator-system"
			original.Spec.Type = corev1.ServiceTypeNodePort
			original.Spec.ClusterIP = primary
			original.Spec.Ports = []corev1.ServicePort{{
				Name:     "otlp-https",
				Port:     4320,
				NodePort: 30051,
			}}
			other := original.DeepCopy()
			other.Name = "opentelemetry-collector-other"
			configMap := map[string]interface{}{
				"apiVersion": "v1", "kind": "ConfigMap",
				"metadata": map[string]interface{}{"name": "other"},
				"data":     map[string]interface{}{"config": "spec:\n  ipFamilyPolicy: preserve me\n"},
			}
			objects := renderGatewayResources(t, renderer, original, other, configMap)
			g.Expect(objects).To(HaveLen(3))
			policy := corev1.IPFamilyPolicyPreferDualStack
			original.Spec.IPFamilyPolicy = &policy
			for _, want := range []*corev1.Service{original, other} {
				var got corev1.Service
				g.Expect(yaml.Unmarshal(objects["Service/"+want.Name], &got)).To(Succeed())
				g.Expect(got).To(Equal(*want), "only the collector's family policy changes")
			}
			var got map[string]interface{}
			g.Expect(yaml.Unmarshal(objects["ConfigMap/other"], &got)).To(Succeed())
			g.Expect(got).To(Equal(configMap))
		})
	}
}

// renderGatewayResources runs the post-renderer without jq or yq.
func renderGatewayResources(t *testing.T, renderer string, resources ...interface{}) map[string][]byte {
	t.Helper()
	g := NewWithT(t)
	documents := make([][]byte, 0, len(resources))
	for _, resource := range resources {
		data, err := yaml.Marshal(resource)
		g.Expect(err).NotTo(HaveOccurred())
		documents = append(documents, data)
	}
	dir := t.TempDir()
	for _, tool := range []string{"jq", "yq"} {
		g.Expect(os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\nexit 127\n"), 0700)).To(Succeed())
	}
	path := os.Getenv("PATH")
	if assets := os.Getenv("KUBEBUILDER_ASSETS"); assets != "" {
		path = assets + string(os.PathListSeparator) + path
	}
	cmd := exec.CommandContext(t.Context(), filepath.Join(monitoringDir, renderer))
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+path, "YQ="+filepath.Join(dir, "yq"))
	cmd.Stdin = bytes.NewReader(bytes.Join(documents, []byte("\n---\n")))
	data, err := cmd.CombinedOutput()
	g.Expect(err).NotTo(HaveOccurred(), "%s", data)
	decoder := kyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	objects := map[string][]byte{}
	for {
		var object unstructured.Unstructured
		err := decoder.Decode(&object)
		if err == io.EOF {
			break
		}
		g.Expect(err).NotTo(HaveOccurred())
		key := object.GetKind() + "/" + object.GetName()
		g.Expect(objects).NotTo(HaveKey(key))
		objects[key], err = json.Marshal(object.Object)
		g.Expect(err).NotTo(HaveOccurred())
	}
	return objects
}

// TestMonitoringListenerAddresses checks listener settings for both IP families.
func TestMonitoringListenerAddresses(t *testing.T) {
	for file, paths := range map[string][][]string{
		"opentelemetry-collector.yaml": {
			{"config", "extensions", "health_check", "endpoint"},
			{"config", "receivers", "otlp", "protocols", "http", "endpoint"},
			{"config", "receivers", "otlp", "protocols", "grpc", "endpoint"},
			{"config", "receivers", "otlp/tls", "protocols", "http", "endpoint"},
			{"config", "receivers", "otlp/tls", "protocols", "grpc", "endpoint"},
		},
		"tempo.yaml": {
			{"tempo", "receivers", "otlp", "protocols", "http", "endpoint"},
			{"tempo", "receivers", "otlp", "protocols", "grpc", "endpoint"},
		},
	} {
		t.Run(file, func(t *testing.T) {
			g := NewWithT(t)
			data, err := os.ReadFile(filepath.Join(monitoringDir, "values", file))
			g.Expect(err).NotTo(HaveOccurred())
			var values map[string]interface{}
			g.Expect(yaml.Unmarshal(data, &values)).To(Succeed())
			for _, path := range paths {
				endpoint, found, err := unstructured.NestedString(values, path...)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(found).To(BeTrue(), "%v", path)
				host, _, err := net.SplitHostPort(endpoint)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(host).To(BeEmpty(), "listen on either available family: %v", path)
			}
		})
	}
}

// TestGatewayCertificateAddresses checks gateway SANs and legacy inputs.
func TestGatewayCertificateAddresses(t *testing.T) {
	for _, tt := range []struct {
		name     string
		nodes    string
		vip      string
		extraIPs string
		extraDNS string
		wantIPs  []string
	}{
		{
			name:    "legacy IPv4",
			nodes:   "192.0.2.10\n",
			vip:     "192.0.2.20",
			wantIPs: []string{"192.0.2.10", "192.0.2.20"},
		},
		{
			name:     "IPv6",
			nodes:    "2001:db8::10\n",
			extraIPs: "2001:db8::20",
			wantIPs:  []string{"2001:db8::10", "2001:db8::20"},
		},
		{
			name:     "dual stack with multiple VIPs and DNS",
			nodes:    "192.0.2.10\n2001:db8::10\n",
			vip:      "192.0.2.20",
			extraIPs: " \t192.0.2.20 2001:db8::20\r\n2001:db8::30 \t",
			extraDNS: "\totel.example.com \r\notel.example.com ",
			wantIPs:  []string{"192.0.2.10", "2001:db8::10", "192.0.2.20", "2001:db8::20", "2001:db8::30"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			certificate, err := runCertificateHook(t, tt.nodes, tt.vip, tt.extraIPs, tt.extraDNS)
			g.Expect(err).NotTo(HaveOccurred())
			ips, _, err := unstructured.NestedStringSlice(certificate, "spec", "ipAddresses")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ips).To(ConsistOf(tt.wantIPs))
			dns, _, err := unstructured.NestedStringSlice(certificate, "spec", "dnsNames")
			g.Expect(err).NotTo(HaveOccurred())
			wantDNS := []string{"opentelemetry-collector", "opentelemetry-collector.test-ns", "opentelemetry-collector.test-ns.svc", "opentelemetry-collector.test-ns.svc.cluster.local"}
			if tt.extraDNS != "" {
				wantDNS = append(wantDNS, "otel.example.com")
			}
			g.Expect(dns).To(ConsistOf(wantDNS))
			serving := &x509.Certificate{
				DNSNames: dns,
			}
			for _, ip := range ips {
				serving.IPAddresses = append(serving.IPAddresses, net.ParseIP(ip))
				g.Expect(serving.VerifyHostname(ip)).To(Succeed())
			}
			for _, name := range dns {
				g.Expect(serving.VerifyHostname(name)).To(Succeed())
			}
			g.Expect(serving.VerifyHostname("2001:db8::ffff")).NotTo(Succeed())
			g.Expect(serving.VerifyHostname("other.example.com")).NotTo(Succeed())
		})
	}
	t.Run("quotes SANs as strings", func(t *testing.T) {
		g := NewWithT(t)
		certificate, err := runCertificateHook(t, "192.0.2.10\n", "", "", "*.example.com otel'quoted.example.com false 123")
		g.Expect(err).NotTo(HaveOccurred())
		dns, _, err := unstructured.NestedStringSlice(certificate, "spec", "dnsNames")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(dns).To(ContainElements("*.example.com", "otel'quoted.example.com", "false", "123"))
	})

	t.Run("missing node addresses", func(t *testing.T) {
		_, err := runCertificateHook(t, "", "", "", "")
		NewWithT(t).Expect(err).To(HaveOccurred())
	})
}

// runCertificateHook runs the hook with fake kubectl and returns the applied Certificate.
func runCertificateHook(t *testing.T, nodes, vip, ips, dns string) (map[string]interface{}, error) {
	t.Helper()
	g := NewWithT(t)
	dir := t.TempDir()
	capture := filepath.Join(dir, "applied.yaml")
	stub := `#!/bin/sh
case "$1" in
get) printf '%s' "$TEST_NODE_IPS" ;;
create) printf 'apiVersion: v1\nkind: Namespace\nmetadata:\n  name: test-ns\n' ;;
apply) cat >> "$TEST_APPLIED"; printf '\n---\n' >> "$TEST_APPLIED" ;;
wait) exit 0 ;;
*) exit 1 ;;
esac
`
	g.Expect(os.WriteFile(filepath.Join(dir, "kubectl"), []byte(stub), 0700)).To(Succeed())
	// Neither hook requires standalone JSON or YAML tools.
	for _, tool := range []string{"jq", "yq"} {
		g.Expect(os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\nexit 127\n"), 0700)).To(Succeed())
	}
	cmd := exec.CommandContext(t.Context(), "bash", "hooks/apply-otel-certificates.sh", "test-ns")
	cmd.Dir = monitoringDir
	cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TEST_NODE_IPS="+nodes, "TEST_APPLIED="+capture, "DPUCLUSTER_VIP="+vip, "OTEL_GATEWAY_IPS="+ips, "OTEL_GATEWAY_DNS_NAMES="+dns)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("certificate hook: %w: %s", err, output)
	}
	data, err := os.ReadFile(capture)
	g.Expect(err).NotTo(HaveOccurred())
	decoder := kyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var certificate map[string]interface{}
	for {
		var object unstructured.Unstructured
		err := decoder.Decode(&object)
		if err == io.EOF {
			break
		}
		g.Expect(err).NotTo(HaveOccurred())
		if object.GetKind() == "Certificate" {
			certificate = object.Object
		}
	}
	g.Expect(certificate).NotTo(BeEmpty(), "certificate hook must apply a Certificate")
	return certificate, nil
}
