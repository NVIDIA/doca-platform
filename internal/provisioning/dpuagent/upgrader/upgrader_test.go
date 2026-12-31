//go:build linux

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

package upgrader

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	. "github.com/onsi/gomega"
)

func TestUpgrade(t *testing.T) {
	g := NewWithT(t)
	pkg := filepath.Join(t.TempDir(), "dpu-agent.deb")
	g.Expect(os.WriteFile(pkg, []byte("deb"), 0600)).To(Succeed())
	flags := []string{"--dpu-name=dpu-1", "--dpu-namespace=test"}
	want := [][]string{
		{"/usr/bin/systemctl", "stop", "dpu-agent.service"},
		{"/usr/bin/dpkg", "--install", "/proc/self/fd/3"},
		{"/usr/bin/systemctl", "enable", "--now", "dpu-agent.service"},
	}

	t.Run("finishes the upgrade if terminated during installation", func(t *testing.T) {
		g := NewWithT(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		root := t.TempDir()
		var commands [][]string
		run := func(stepCtx context.Context, file *os.File, path string, args ...string) error {
			commands = append(commands, append([]string{path}, args...))
			if path == "/usr/bin/dpkg" {
				g.Expect(file).NotTo(BeNil())
				data, err := io.ReadAll(file)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(string(data)).To(Equal("deb"))
				g.Expect(os.MkdirAll(filepath.Join(root, "opt/dpf"), 0755)).To(Succeed())
				cancel()
			} else {
				g.Expect(file).To(BeNil())
			}
			if args[0] == "enable" {
				g.Expect(os.ReadFile(filepath.Join(root, "opt/dpf/dpuagent.conf"))).To(Equal([]byte("--dpu-name=dpu-1\n--dpu-namespace=test\n")))
				g.Expect(filepath.Join(root, "run/dpu-agent/reconfig")).To(BeAnExistingFile())
			}
			return stepCtx.Err()
		}
		g.Expect(upgrade(ctx, flags, pkg, root, run)).To(Succeed())
		g.Expect(commands).To(Equal(want))
	})

	t.Run("checks prerequisites before stopping the service", func(t *testing.T) {
		g := NewWithT(t)
		root := t.TempDir()
		run := func(context.Context, *os.File, string, ...string) error {
			t.Fatal("unexpected host command")
			return nil
		}
		g.Expect(upgrade(t.Context(), nil, pkg, root, run)).To(MatchError(ContainSubstring("no dpuagent flags")))
		g.Expect(upgrade(t.Context(), flags, pkg+".missing", root, run)).To(MatchError(ContainSubstring("dpu-agent.deb")))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		g.Expect(upgrade(ctx, flags, pkg, root, run)).To(MatchError(context.Canceled))
	})

	t.Run("does not start the agent if configuration fails", func(t *testing.T) {
		g := NewWithT(t)
		run := func(_ context.Context, _ *os.File, _ string, args ...string) error {
			g.Expect(args[0]).NotTo(Equal("enable"))
			return nil
		}
		// The simulated installation did not create /opt/dpf.
		g.Expect(upgrade(t.Context(), flags, pkg, t.TempDir(), run)).To(MatchError(ContainSubstring("dpuagent.conf")))
	})

	for i, step := range []string{"stop", "install", "start"} {
		t.Run("stops on "+step+" failure", func(t *testing.T) {
			g := NewWithT(t)
			root := t.TempDir()
			g.Expect(os.MkdirAll(filepath.Join(root, "opt/dpf"), 0755)).To(Succeed())
			failure := errors.New("command failed")
			calls := 0
			run := func(context.Context, *os.File, string, ...string) error {
				calls++
				if calls == i+1 {
					return failure
				}
				return nil
			}
			g.Expect(upgrade(t.Context(), flags, pkg, root, run)).To(MatchError(failure))
			g.Expect(calls).To(Equal(i + 1))
		})
	}
}
