//go:build flannelchart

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
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"

	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// TestFlannelChartArgs detects upstream flag changes when chart dependencies are built.
func TestFlannelChartArgs(t *testing.T) {
	g := NewWithT(t)
	root := filepath.Join("..", "..", "..")
	archives, err := filepath.Glob(filepath.Join(root, "deploy", "charts", "dpu-networking", "charts", "flannel*.tgz"))
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(archives).To(HaveLen(1), "build chart dependencies first")
	helm := os.Getenv("HELM")
	if helm == "" {
		helm = filepath.Join(root, "hack", "tools", "bin", "helm")
	}
	defaults := flannelChartCommand(t, helm, archives[0], "")
	service := &dpuservicev1.DPUService{}
	g.Expect(flannelOOBArgsEdit()(service)).To(Succeed())
	values := flannelChartValues(t, service)
	args, found, err := unstructured.NestedStringSlice(values, "flannel", "flannel", "args")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeTrue())
	g.Expect(args).To(Equal(append(slices.Clone(defaults[1:]), "--iface=oob_net0")),
		"preserve the pinned chart's defaults in flannelOOBArgsEdit")
	data, err := json.Marshal(values["flannel"])
	g.Expect(err).NotTo(HaveOccurred())
	path := filepath.Join(t.TempDir(), "values.json")
	g.Expect(os.WriteFile(path, data, 0600)).To(Succeed())
	g.Expect(flannelChartCommand(t, helm, archives[0], path)).To(Equal(append([]string{defaults[0]}, args...)),
		"rendered flannel command must retain default and OOB flags")
}

// flannelChartCommand renders the pinned chart and returns the daemon command.
func flannelChartCommand(t *testing.T, helm, chart, values string) []string {
	t.Helper()
	g := NewWithT(t)
	args := []string{"template", "flannel-test", chart}
	if values != "" {
		args = append(args, "--values", values)
	}
	output, err := exec.CommandContext(t.Context(), helm, args...).CombinedOutput()
	g.Expect(err).NotTo(HaveOccurred(), "render pinned flannel chart: %s", output)
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(output), 4096)
	var command []string
	for {
		var object appsv1.DaemonSet
		err := decoder.Decode(&object)
		if err == io.EOF {
			break
		}
		g.Expect(err).NotTo(HaveOccurred())
		if object.Kind != "DaemonSet" {
			continue
		}
		for _, container := range object.Spec.Template.Spec.Containers {
			if container.Name == "kube-flannel" {
				command = container.Command
			}
		}
	}
	g.Expect(command).NotTo(BeEmpty(), "rendered chart must contain a flannel daemon command")
	return command
}
