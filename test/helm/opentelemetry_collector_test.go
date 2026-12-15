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
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// TestOpenTelemetryCollectorNetworking checks kubelet URLs and listener families.
func TestOpenTelemetryCollectorNetworking(t *testing.T) {
	g := NewWithT(t)
	config, service, daemonset := renderCollector(t, nil, false)
	g.Expect(daemonset.Spec.Template.Spec.Containers).To(HaveLen(1))
	var nodeIPSource string
	for _, env := range daemonset.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "K8S_NODE_IP" {
			g.Expect(env.ValueFrom).NotTo(BeNil())
			g.Expect(env.ValueFrom.FieldRef).NotTo(BeNil())
			nodeIPSource = env.ValueFrom.FieldRef.FieldPath
		}
	}
	g.Expect(nodeIPSource).To(Equal("status.hostIP"))
	for _, tt := range []struct {
		name    string
		nodeIPs []string
		ipv6    bool
	}{
		{name: "IPv4", nodeIPs: []string{"192.0.2.25"}},
		{name: "IPv6", nodeIPs: []string{"2001:db8::25"}, ipv6: true},
		{name: "DualStack IPv6 primary", nodeIPs: []string{"2001:db8::25", "192.0.2.25"}, ipv6: true},
		{name: "IPv4 primary chart override", nodeIPs: []string{"192.0.2.25", "2001:db8::25"}},
	} {
		t.Run("kubelet/"+tt.name, func(t *testing.T) {
			g := NewWithT(t)
			address := tt.nodeIPs[0]
			config, _, _ := renderCollector(t, nil, tt.ipv6)
			endpoint := collectorEndpoint(t, config, "receivers", "kubeletstats", "endpoint")
			// The pinned kubelet client uses url.JoinPath before creating its request.
			target, err := url.JoinPath(strings.ReplaceAll(endpoint, "${env:K8S_NODE_IP}", address), "stats/summary")
			g.Expect(err).NotTo(HaveOccurred())
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(request.URL.Hostname()).To(Equal(address))
			g.Expect(request.URL.Port()).To(Equal("10250"))
			g.Expect(request.URL.Path).To(Equal("/stats/summary"))
		})
	}
	for name, path := range map[string][]string{
		"health": {"extensions", "health_check", "endpoint"},
		"grpc":   {"receivers", "otlp", "protocols", "grpc", "endpoint"},
		"http":   {"receivers", "otlp", "protocols", "http", "endpoint"},
	} {
		t.Run(name, func(t *testing.T) {
			host, _, err := net.SplitHostPort(collectorEndpoint(t, config, path...))
			g := NewWithT(t)
			g.Expect(err).NotTo(HaveOccurred())
			listener, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
			g.Expect(err).NotTo(HaveOccurred())
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			g.Expect(server.Listener.Close()).To(Succeed())
			server.Listener = listener
			server.Start()
			t.Cleanup(server.Close)
			_, port, err := net.SplitHostPort(listener.Addr().String())
			g.Expect(err).NotTo(HaveOccurred())
			for _, address := range []string{"127.0.0.1", "::1"} {
				t.Run(address, func(t *testing.T) {
					g := NewWithT(t)
					// Still check URL generation above when the host disables one family.
					probe, err := net.Listen("tcp", net.JoinHostPort(address, "0"))
					if err != nil {
						t.Skipf("loopback family unavailable: %v", err)
					}
					g.Expect(probe.Close()).To(Succeed())
					client := &http.Client{
						Transport: &http.Transport{
							Proxy: nil,
						},
					}
					t.Cleanup(client.CloseIdleConnections)
					request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+net.JoinHostPort(address, port), nil)
					g.Expect(err).NotTo(HaveOccurred())
					response, err := client.Do(request)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(response.Body.Close()).To(Succeed())
					g.Expect(response.StatusCode).To(Equal(http.StatusOK))
				})
			}
		})
	}
	policy, _, err := unstructured.NestedString(service, "spec", "ipFamilyPolicy")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(policy).To(Equal("PreferDualStack"))
	_, ordered, err := unstructured.NestedStringSlice(service, "spec", "ipFamilies")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(ordered).To(BeFalse(), "the cluster chooses its primary family")
}

// TestOpenTelemetryCustomConfig checks that user configuration is preserved.
func TestOpenTelemetryCustomConfig(t *testing.T) {
	want := map[string]interface{}{"extensions": map[string]interface{}{"health_check": map[string]interface{}{"endpoint": "127.0.0.1:13133"}}}
	data, err := yaml.Marshal(want)
	NewWithT(t).Expect(err).NotTo(HaveOccurred())
	for name, custom := range map[string]interface{}{"map": want, "string": string(data)} {
		t.Run(name, func(t *testing.T) {
			config, _, _ := renderCollector(t, custom, true)
			NewWithT(t).Expect(config).To(Equal(want))
		})
	}
}

// collectorEndpoint returns a required endpoint from the rendered configuration.
func collectorEndpoint(t *testing.T, config map[string]interface{}, path ...string) string {
	t.Helper()
	g := NewWithT(t)
	value, found, err := unstructured.NestedString(config, path...)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue(), "missing endpoint %v", path)
	return value
}

// renderCollector renders the chart's configuration, Service and DaemonSet.
func renderCollector(t *testing.T, custom interface{}, ipv6 bool) (map[string]interface{}, map[string]interface{}, *appsv1.DaemonSet) {
	t.Helper()
	g := NewWithT(t)
	helm := os.Getenv("HELM")
	if helm == "" {
		var err error
		helm, err = exec.LookPath("helm")
		g.Expect(err).NotTo(HaveOccurred(), "run with make test or set HELM")
	}
	values := map[string]interface{}{
		"kubeletIPv6": ipv6,
		"global": map[string]interface{}{
			"serviceDaemonSet": map[string]interface{}{},
			"dpf":              map[string]interface{}{"dpuService": map[string]interface{}{"name": "collector"}},
		},
		"metrics": map[string]interface{}{"endpoint": "http://collector.example:4318"},
		"config":  custom,
	}
	data, err := json.Marshal(values)
	g.Expect(err).NotTo(HaveOccurred())
	path := filepath.Join(t.TempDir(), "values.json")
	g.Expect(os.WriteFile(path, data, 0600)).To(Succeed())
	chart := filepath.Join("..", "..", "deploy", "charts", "dpu-networking", "charts", "opentelemetry-collector")
	output, err := exec.CommandContext(t.Context(), helm, "template", "collector", chart, "--values", path).CombinedOutput()
	g.Expect(err).NotTo(HaveOccurred(), "helm template: %s", output)
	decoder := kyaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), 4096)
	var config, service map[string]interface{}
	var daemonset appsv1.DaemonSet
	for {
		var object unstructured.Unstructured
		err := decoder.Decode(&object)
		if err == io.EOF {
			break
		}
		g.Expect(err).NotTo(HaveOccurred())
		switch object.GetKind() {
		case "DaemonSet":
			g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &daemonset)).To(Succeed())
		case "Service":
			service = object.Object
		case "ConfigMap":
			raw, found, err := unstructured.NestedString(object.Object, "data", "otel-collector-config.yaml")
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(found).To(BeTrue())
			g.Expect(yaml.Unmarshal([]byte(raw), &config)).To(Succeed())
		}
	}
	g.Expect(config).NotTo(BeEmpty())
	g.Expect(service).NotTo(BeEmpty())
	g.Expect(daemonset.Name).NotTo(BeEmpty())
	return config, service, &daemonset
}
