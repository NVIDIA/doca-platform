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
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/cloudinit"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"

	"github.com/Masterminds/sprig/v3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

// ignitionTemplate is a minimal CoreOS Ignition config written as a custom
// bf.cfg template, modeled on the one the OpenShift DPF HCP provisioner ships.
//
//go:embed testdata/ignition.bf.cfg.template
var ignitionTemplate []byte

func skipFirstEmptyLine(s string) string {
	return strings.TrimPrefix(s, "\n")
}

// TestDisableDefaultOVSBridgesBeforeBoot checks that the generated installer hook
// disables default OVS bridges unless the flavor opts out and preserves other settings.
func TestDisableDefaultOVSBridgesBeforeBoot(t *testing.T) {
	const (
		ovsPath  = "/etc/mellanox/mlnx-ovs.conf"
		enabled  = "CREATE_OVS_BRIDGES=\"yes\"\nOVS_DOCA=\"yes\"\n"
		disabled = "CREATE_OVS_BRIDGES=\"no\"\nOVS_DOCA=\"yes\"\n"
	)
	tests := []struct {
		name    string
		setting string
		initial string
		want    string
		missing bool
	}{
		{
			name:    "unset disables creation and preserves other settings",
			initial: enabled,
			want:    disabled,
		},
		{
			name:    "yes preserves enabled BFB setting",
			setting: "yes",
			initial: enabled,
			want:    enabled,
		},
		{
			name:    "yes preserves disabled BFB setting",
			setting: "yes",
			initial: disabled,
			want:    disabled,
		},
		{
			name:    "no disables creation and preserves other settings",
			setting: "no",
			initial: enabled,
			want:    disabled,
		},
		{
			name:    "unexpected value does not opt out",
			setting: "n0",
			initial: enabled,
			want:    disabled,
		},
		{
			name:    "no adds missing assignment without a trailing newline",
			setting: "no",
			initial: "OVS_DOCA=\"yes\"",
			want:    "OVS_DOCA=\"yes\"\nCREATE_OVS_BRIDGES=\"no\"\n",
		},
		{
			name:    "no adds missing assignment with a trailing newline",
			setting: "no",
			initial: "# Keep DOCA enabled.\nOVS_DOCA=\"yes\"\n",
			want:    "# Keep DOCA enabled.\nOVS_DOCA=\"yes\"\nCREATE_OVS_BRIDGES=\"no\"\n",
		},
		{
			name:    "no writes empty file",
			setting: "no",
			want:    "CREATE_OVS_BRIDGES=\"no\"\n",
		},
		{
			name:    "unset writes missing file",
			want:    "CREATE_OVS_BRIDGES=\"no\"\n",
			missing: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			root := t.TempDir()
			target := filepath.Join(root, ovsPath)
			for _, path := range []string{cloudinit.DPFCfgPath, cloudinit.UserDataPath} {
				g.Expect(os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0755)).To(Succeed())
			}
			if !tt.missing {
				g.Expect(os.MkdirAll(filepath.Dir(target), 0755)).To(Succeed())
				g.Expect(os.WriteFile(target, []byte(tt.initial), 0644)).To(Succeed())
			}
			flavor := &provisioningv1.DPUFlavor{}
			if tt.setting != "" {
				flavor.Spec.BFCfgParameters = []string{"CREATE_OVS_BRIDGES=" + tt.setting}
			}
			// Exercise the generated installer hook against a fake target OS.
			// OOB/Redfish skips the unrelated TMFIFO and GRUB changes.
			cfg, err := generateDefault(flavor, cloudinit.Params{
				OOBNetwork:       true,
				RedfishInterface: true,
			})
			g.Expect(err).NotTo(HaveOccurred())
			script := "IFS=''\nunset CREATE_OVS_BRIDGES\n" + strings.ReplaceAll(string(cfg), "/mnt/", "${TEST_TARGET}/")
			cmd := exec.Command("bash", "-ec", script+"\nbfb_modify_os\nbfb_modify_os\n")
			cmd.Env = append(cmd.Environ(), "TEST_TARGET="+root)
			out, err := cmd.CombinedOutput()
			g.Expect(err).NotTo(HaveOccurred(), "%s", out)
			data, err := os.ReadFile(target)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(string(data)).To(Equal(tt.want))
		})
	}
}

// TestBFCfgParamsExcludesUbuntuPassword checks that ubuntu_PASSWORD never reaches bf.cfg,
// regardless of whether its value contains '='.
func TestBFCfgParamsExcludesUbuntuPassword(t *testing.T) {
	tests := []struct {
		name   string
		params []string
		want   []string
	}{
		{
			name:   "plain password",
			params: []string{"UPDATE_DPU_OS=yes", "ubuntu_PASSWORD=secret"},
			want:   []string{"UPDATE_DPU_OS=yes"},
		},
		{
			name:   "md5 hash without '='",
			params: []string{"ubuntu_PASSWORD=$1$rvRv4qpw$mS6kYODr8oMxORt.TkiTB0", "UPDATE_DPU_OS=yes"},
			want:   []string{"UPDATE_DPU_OS=yes"},
		},
		{
			name:   "sha512 hash with rounds=",
			params: []string{"UPDATE_DPU_OS=yes", "ubuntu_PASSWORD=$6$rounds=656000$salt$hash"},
			want:   []string{"UPDATE_DPU_OS=yes"},
		},
		{
			name:   "quoted hash with trailing '='",
			params: []string{"ubuntu_PASSWORD='$6$abc$def=='"},
			want:   nil,
		},
		{
			name:   "key surrounded by spaces",
			params: []string{"  ubuntu_PASSWORD = secret  ", "UPDATE_DPU_OS=yes"},
			want:   []string{"UPDATE_DPU_OS=yes"},
		},
		{
			name:   "empty value",
			params: []string{"ubuntu_PASSWORD="},
			want:   nil,
		},
		{
			name:   "other params with multiple '=' are kept",
			params: []string{"FOO=a=b", "NO_EQUALS", "ubuntu_PASSWORD_HINT=x"},
			want:   []string{"FOO=a=b", "NO_EQUALS", "ubuntu_PASSWORD_HINT=x"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			flavor := &provisioningv1.DPUFlavor{}
			flavor.Spec.BFCfgParameters = tt.params
			g.Expect(bfcfgParams(flavor)).To(Equal(tt.want))
		})
	}
}

// TestDHCPv6LinkLayerDUIDBeforeBoot checks that the generated installer hook makes networkd use
// DUID-LL for DHCPv6 on IPv6 and DualStack DPUs, and writes nothing for IPv4 DPUs.
func TestDHCPv6LinkLayerDUIDBeforeBoot(t *testing.T) {
	const duidPath = "/etc/systemd/networkd.conf.d/50-dpf-dhcpv6-duid.conf"
	tests := []struct {
		name   string
		policy string
		want   string
	}{
		{name: "IPv4", policy: ""},
		{name: "IPv6", policy: string(provisioningv1.IPFamilyPolicyIPv6), want: "[DHCPv6]\nDUIDType=link-layer\n"},
		{name: "DualStack", policy: string(provisioningv1.IPFamilyPolicyDualStack), want: "[DHCPv6]\nDUIDType=link-layer\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			root := t.TempDir()
			for _, path := range []string{cloudinit.DPFCfgPath, cloudinit.UserDataPath} {
				g.Expect(os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0755)).To(Succeed())
			}
			// IPFamilyPolicy is set only for Zero Trust DPUs, which use oob_net0 and Redfish.
			cfg, err := generateDefault(&provisioningv1.DPUFlavor{}, cloudinit.Params{OOBNetwork: true, RedfishInterface: true, IPFamilyPolicy: tt.policy})
			g.Expect(err).NotTo(HaveOccurred())
			script := "IFS=''\n" + strings.ReplaceAll(string(cfg), "/mnt/", "${TEST_TARGET}/")
			cmd := exec.Command("bash", "-ec", script+"\nbfb_modify_os\nbfb_modify_os\n")
			cmd.Env = append(cmd.Environ(), "TEST_TARGET="+root, "CREATE_OVS_BRIDGES=")
			out, err := cmd.CombinedOutput()
			g.Expect(err).NotTo(HaveOccurred(), "%s", out)
			data, err := os.ReadFile(filepath.Join(root, duidPath))
			if tt.want == "" {
				g.Expect(os.IsNotExist(err)).To(BeTrue(), "an IPv4 DPU gets no DUID setting: %v", err)
				g.Expect(string(cfg)).NotTo(ContainSubstring("DUIDType"))
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(string(data)).To(Equal(tt.want))
		})
	}
}

// CloudConfig represents the structure of the cloud-init configuration YAML.
type CloudConfig struct {
	Debug      DebugConfig  `json:"debug"`       // Debug settings
	Users      []UserConfig `json:"users"`       // List of Linux users
	ChPasswd   ChPasswd     `json:"chpasswd"`    // Password configuration
	WriteFiles []WriteFile  `json:"write_files"` // Files to write during cloud-init
	RunCmd     [][]string   `json:"runcmd"`      // List of command sequences
}

// DebugConfig represents the debug section of the YAML file.
type DebugConfig struct {
	Verbose bool `json:"verbose"` // Verbose output enabled
}

// UserConfig represents a user configuration in the YAML file.
type UserConfig struct {
	Name       string  `json:"name"`             // Username
	LockPasswd bool    `json:"lock_passwd"`      // Whether the password is locked
	Groups     string  `json:"groups"`           // Groups the user belongs to
	Sudo       string  `json:"sudo"`             // Sudo permissions
	Shell      string  `json:"shell"`            // Default shell for the user
	Passwd     *string `json:"passwd,omitempty"` // Optional password hash
}

// ChPasswd represents the chpasswd section for setting passwords.
type ChPasswd struct {
	List   string `json:"list"`   // Username:password pairs
	Expire bool   `json:"expire"` // Whether passwords should expire
}

// WriteFile represents a file to be written during cloud-init.
type WriteFile struct {
	Path        string `json:"path"`        // File path
	Permissions string `json:"permissions"` // File permissions
	Content     string `json:"content"`     // File content
}

const (
	expectedOVSBridgeFunction = `
# Update the target OS before mlnx_bf_configure creates bridges on first boot.
# Cloud-init write_files runs too late. DPUFlavors can opt out with CREATE_OVS_BRIDGES=yes.
dpf_disable_default_ovs_bridges()
{
    if [ "${CREATE_OVS_BRIDGES:-}" != "yes" ]; then
        local ovs_conf=/mnt/etc/mellanox/mlnx-ovs.conf
        mkdir -p /mnt/etc/mellanox || return 1
        if [ ! -s "$ovs_conf" ]; then
            printf '%s\n' 'CREATE_OVS_BRIDGES="no"' > "$ovs_conf" || return 1
        elif grep -q '^[[:space:]]*CREATE_OVS_BRIDGES=' "$ovs_conf"; then
            sed -i -E 's/^[[:space:]]*CREATE_OVS_BRIDGES=.*/CREATE_OVS_BRIDGES="no"/' "$ovs_conf" || return 1
        else
            sed -i '$a\
CREATE_OVS_BRIDGES="no"' "$ovs_conf" || return 1
        fi
    fi
}
`

	testDPUFlavorYAML = `
apiVersion: provisioning.dpu.nvidia.com/v1alpha1
kind: DPUFlavor
metadata:
  name: test-flavor
  namespace: test-ns
spec:
  bfcfgParameters:
  - UPDATE_DPU_OS=yes
  configFiles:
  - operation: override
    path: /etc/test.conf
    permissions: "0644"
    raw: |
      key=value
  grub:
    kernelParameters:
    - console=ttyAMA0
  nvconfig:
  - device: '*'
    parameters:
    - PF_TOTAL_SF=20
  ovs:
    rawConfigScript: |
      ovs-vsctl add-br br-test
`

	sampleKubeconfig = `apiVersion: v1
clusters:
- cluster:
    server: https://10.0.110.1:6443
  name: default
contexts:
- context:
    cluster: default
    user: default
  name: default
current-context: default
kind: Config
users:
- name: default
  user:
    token: test-token
`
)

var (
	_ = Describe("Generate", func() {
		Describe("custome bf.cfg template", func() {
			var dir string
			var fileName = "custom-bfb.cfg.template"
			var redfishModes = []bool{false, true}

			BeforeEach(func() {
				var err error
				validTemplate := []byte("{{.KubeadmSecretName}}")
				dir, err = os.MkdirTemp("", "")
				Expect(err).ToNot(HaveOccurred())
				Expect(os.WriteFile(filepath.Join(dir, fileName), validTemplate, 0644)).To(Succeed())
			})

			AfterEach(func() {
				Expect(os.RemoveAll(dir)).To(Succeed())
			})

			It("error if custom bf.cfg template is invalid", func() {
				for _, redfish := range redfishModes {
					flavor := &provisioningv1.DPUFlavor{}
					_, err := Generate(flavor, cloudinit.Params{DPUHostName: "name", KubeadmSecretName: "test-secret", KubeadmSecretNamespace: "default", RedfishInterface: redfish, OOBNetwork: redfish, ControlPlaneMTU: 1500}, []byte("{{.Invalid"))
					Expect(err).To(HaveOccurred())
				}
			})
			It("generate with correctly formatted template", func() {
				for _, redfish := range redfishModes {
					flavor := &provisioningv1.DPUFlavor{}
					templateData, err := os.ReadFile(filepath.Join(dir, fileName))
					Expect(err).NotTo(HaveOccurred())
					got, err := Generate(flavor, cloudinit.Params{DPUHostName: "name", KubeadmSecretName: "test-secret", KubeadmSecretNamespace: "default", RedfishInterface: redfish, OOBNetwork: redfish, ControlPlaneMTU: 1500}, templateData)
					Expect(err).NotTo(HaveOccurred())
					Expect(got).To(Equal([]byte("test-secret")))
				}
			})
		})

		Describe("default vs custom template equivalence", func() {
			// customTemplate is based on the bf.cfg.template after dpu-agent was
			// merged but before the cloud-init refactoring, with the kubeconfig
			// path updated to use bootstrap-kubeconfig. It inlines cloud-init
			// content directly using the same Go template directives.
			const customTemplate = `{{range .BFGCFGParams}}{{.}}
{{end}}

BMC_PASSWORD="$(tr -dc 'A-Za-z0-9' </dev/urandom | head -c 4)-$(tr -dc 'A-Za-z0-9' </dev/urandom | head -c 4)_$(tr -dc '0-9' </dev/urandom | head -c 2)$(tr -dc 'a-z' </dev/urandom | head -c 1)$(tr -dc 'A-Z' </dev/urandom | head -c 1)"
BMC_USER="fw_updater"
BMC_REBOOT="yes"
CEC_REBOOT="yes"
USER_ID=8

pre_bmc_components_update() {
    ipmitool user set name $USER_ID $BMC_USER
    ipmitool user set password $USER_ID $BMC_PASSWORD
    ipmitool user enable $USER_ID
    ipmitool channel setaccess 1 $USER_ID ipmi=on
    ipmitool user priv $USER_ID 0x4 1
}

post_bmc_components_update() {
    ipmitool user set name $USER_ID ""
}

bfb_modify_os()
{
    dpf_disable_default_ovs_bridges || return 1
cat << \EOF > /mnt/etc/cloud/cloud.cfg.d/dpf.cfg
network:
  config: disabled
EOF

cat << \EOF > /mnt/var/lib/cloud/seed/nocloud-net/user-data
#cloud-config
# BFB images ship with preserve_hostname: true, which makes cloud-init ignore
# hostname: / update_hostname. Override so DPUHostName is applied.
preserve_hostname: false
hostname: {{.DPUHostName}}
manage_etc_hosts: localhost
debug:
  verbose: true
output:
  all: "| tee -a /var/log/cloud-init-output.log /dev/console"
users:
  - name: ubuntu
    lock_passwd: False
    groups: adm, audio, cdrom, dialout, dip, floppy, lxd, netdev, plugdev, sudo, video
    sudo: ALL=(ALL) NOPASSWD:ALL
    shell: /bin/bash
{{- if .UbuntuPassword}}
    passwd: {{.UbuntuPassword}}
{{else}}
chpasswd:
  list: |
    ubuntu:ubuntu
  expire: True
{{end}}

write_files:
  - path: /etc/netplan/50-dpf-bootstrap.yaml
    permissions: '0600'
    content: |
      network:
        renderer: networkd
        version: 2
        ethernets:
{{- if .OOBNetwork}}
          oob_net0:
            dhcp4: true
            dhcp6: false
            accept-ra: false
            mtu: {{.ControlPlaneMTU}}
{{- else}}
          oob_net0:
            dhcp4: false
            dhcp6: false
            accept-ra: false
            link-local: []
            optional: true
          tmfifo_net0:
            addresses:
            - fe80::2/64
            dhcp4: false
{{- end}}

{{- if not .OOBNetwork}}
  # BFB images may ship an earlier-sorting 02-oob.network with DHCP enabled.
  # Override it in /etc so host-trusted DPUs use br-comm-ch exclusively for
  # management traffic.
  - path: /etc/systemd/network/02-oob.network
    permissions: '0644'
    content: |
      [Match]
      Name=oob_net0

      [Network]
      DHCP=no
      LinkLocalAddressing=no
      IPv6AcceptRA=no

  # Prevent ARP flux when oob_net0 and br-comm-ch are attached to the same L2.
  - path: /etc/sysctl.d/99-z-dpf-oob-arp.conf
    permissions: '0644'
    content: |
      net.ipv4.conf.all.arp_ignore=1
      net.ipv4.conf.all.arp_announce=2
{{- end}}

{{- range .ConfigFiles}}
  - path: {{.Path}}
    {{if .IsAppend}}append: true
    {{end -}}
    permissions: {{.Permissions}}
    content: |
{{indent 6 .Content}}
{{end}}

  - path: /opt/dpf/dpuagent.conf
    permissions: '0600'
    content: |
      --dpu-name={{.DPUName}}
      --dpu-namespace={{.DPUNamespace}}
      --dpu-uid={{.DPUUID}}
      --control-plane-mtu={{.ControlPlaneMTU}}
      --zero-trust-mode={{.RedfishInterface}}
      --astra-enabled={{.AstraEnabled}}
      --nic-device-count={{.NICDeviceCount}}
      --kubeadm-secret-name={{.KubeadmSecretName}}
      --kubeadm-secret-namespace={{.KubeadmSecretNamespace}}
{{- if .RedfishInterface}}
      --bootstrap-kubeconfig=/var/lib/dpf/dpuagent/bootstrap-kubeconfig
{{- end}}

{{- if .BootstrapKubeconfig}}
  - path: /var/lib/dpf/dpuagent/bootstrap-kubeconfig
    permissions: '0600'
    content: |
{{indent 6 .BootstrapKubeconfig}}
{{- end}}

  - path: /etc/apt/sources.list.d/dpf.list
    permissions: '0644'
    content: |
      deb [trusted=yes] {{.DPUAgentRepoURL}} ./

  - path: /opt/dpf/install-dpu-agent.sh
    permissions: '0700'
    content: |
      #!/bin/bash
      set -euo pipefail

      netplan apply
{{- if not .OOBNetwork}}
      # Load the host-trusted override into the running networkd and remove any
      # DHCP address acquired from the BFB-provided 02-oob.network.
      sysctl --load /etc/sysctl.d/99-z-dpf-oob-arp.conf
      networkctl reload
      networkctl reconfigure oob_net0
{{- end}}

      # Install dpu-agent with retry.
      # Using "if" so that apt-get failures don't trigger "set -e" exit;
      # bash ignores -e for commands evaluated as part of a condition.
      installed=false
      for i in $(seq 1 60); do
        if apt-get update -o Dir::Etc::sourcelist="sources.list.d/dpf.list" -o Dir::Etc::sourceparts="-" && apt-get install -y --no-install-recommends dpu-agent; then
          installed=true
          break
        fi
        echo "apt-get failed, retrying ($i/60)..."
        sleep 10
      done
      if [ "$installed" != "true" ]; then
        echo "failed to install dpu-agent after 60 attempts" >&2
        exit 1
      fi

      # The systemd service file is included in the dpu-agent package.
      # It reads startup parameters from /opt/dpf/dpuagent.conf (written by cloud-init above).
      systemctl daemon-reload
      systemctl enable --now dpu-agent.service

runcmd:
  - [ /opt/dpf/install-dpu-agent.sh ]
EOF
{{if not .OOBNetwork}}
# BFB images may ship an earlier-sorting 00-tmfifo.network without IPv6, which
# shadows netplan. Override it so tmfifo_net0 has fe80::2 from first boot, as
# install-dpu-agent.sh reaches the hostagent at fe80::1%tmfifo_net0.
mkdir -p /mnt/etc/systemd/network
cat << \EOF > /mnt/etc/systemd/network/00-tmfifo.network
[Match]
Name=tmfifo_net0

[Network]
Address=fe80::2/64
LinkLocalAddressing=no
EOF
{{end -}}
{{if not .RedfishInterface}}
# Best-effort E2E console routing: this intentionally does nothing if the BFB
# default console parameters change because it is only used for test log collection.
grub_file=/mnt/etc/default/grub
sed -i \
    's/console=hvc0 console=ttyAMA0/console=ttyAMA0 console=hvc0/g' \
    "$grub_file"
chroot /mnt env PATH="$CHROOT_PATH" /usr/sbin/update-grub
{{end -}}
}
` + expectedOVSBridgeFunction

			It("should produce identical bf.cfg via default and custom template paths (Zero Trust)", func() {
				flavor := &provisioningv1.DPUFlavor{}
				Expect(yaml.Unmarshal([]byte(testDPUFlavorYAML), flavor)).To(Succeed())

				params := cloudinit.Params{
					DPUHostName:            "test-dpu",
					KubeadmSecretName:      "test-secret",
					KubeadmSecretNamespace: "default",
					BootstrapKubeconfig:    sampleKubeconfig,
					RedfishInterface:       true,
					OOBNetwork:             true,
					ControlPlaneMTU:        1500,
					DPUName:                "dpu-1",
					DPUNamespace:           "ns-1",
					DPUUID:                 "uid-123",
					DPUAgentRepoURL:        "http://bfb-registry:8080/deb",
				}
				Expect(params.ApplyFlavor(flavor)).To(Succeed())

				defaultOut, err := generateDefault(flavor, params)
				Expect(err).NotTo(HaveOccurred())

				customOut, err := Generate(flavor, params, []byte(customTemplate))
				Expect(err).NotTo(HaveOccurred())

				Expect(string(customOut)).To(Equal(string(defaultOut)))
			})

			It("should produce identical bf.cfg via default and custom template paths (Trusted Host)", func() {
				flavor := &provisioningv1.DPUFlavor{}
				Expect(yaml.Unmarshal([]byte(testDPUFlavorYAML), flavor)).To(Succeed())

				params := cloudinit.Params{
					DPUHostName:            "test-dpu",
					KubeadmSecretName:      "test-secret",
					KubeadmSecretNamespace: "default",
					ControlPlaneMTU:        1500,
					DPUName:                "dpu-1",
					DPUNamespace:           "ns-1",
					DPUUID:                 "uid-123",
					DPUAgentRepoURL:        "http://[fe80::1%25tmfifo_net0]:11029/deb",
				}
				Expect(params.ApplyFlavor(flavor)).To(Succeed())

				defaultOut, err := generateDefault(flavor, params)
				Expect(err).NotTo(HaveOccurred())

				customOut, err := Generate(flavor, params, []byte(customTemplate))
				Expect(err).NotTo(HaveOccurred())

				Expect(string(customOut)).To(Equal(string(defaultOut)))
			})

			// The default user-data no longer writes /opt/dpf/ovs.sh (the dpu-agent
			// writes it from the flavor at execution time), but Params.OVSRawScript
			// stays populated so existing custom bf.cfg templates keep rendering.
			It("custom templates can still render the flavor OVS script", func() {
				flavor := &provisioningv1.DPUFlavor{}
				Expect(yaml.Unmarshal([]byte(testDPUFlavorYAML), flavor)).To(Succeed())
				params := cloudinit.Params{}
				Expect(params.ApplyFlavor(flavor)).To(Succeed())
				got, err := Generate(flavor, params, []byte("{{.OVSRawScript}}"))
				Expect(err).NotTo(HaveOccurred())
				Expect(string(got)).To(ContainSubstring("ovs-vsctl add-br br-test"))
			})
		})

		// A custom bf.cfg template is not necessarily a shell script: the OpenShift
		// DPF HCP provisioner ships a CoreOS Ignition config, which is JSON. The
		// rendered bf.cfg must be exactly what the template produces, with nothing
		// injected (such as shell comments) that a JSON parser would reject.
		It("renders a custom JSON (Ignition) template as valid JSON", func() {
			const operatorNamespace = "dpf-operator-system"
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{Name: "dpu-1", Namespace: "ns-1"},
				Spec: provisioningv1.DPUSpec{
					BFB:       ptr.To("bfb"),
					DPUFlavor: "flavor",
					Cluster:   provisioningv1.K8sCluster{Name: "cluster", Namespace: "ns-1"},
				},
			}
			templateCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "ignition-bfcfg-template",
					Namespace: operatorNamespace,
					Labels:    map[string]string{TemplateLabel: "true"},
					Annotations: map[string]string{
						TemplateBFBNameAnnotation:            *dpu.Spec.BFB,
						TemplateBFBNamespaceAnnotation:       dpu.Namespace,
						TemplateClusterNameAnnotation:        dpu.Spec.Cluster.Name,
						TemplateClusterNamespaceAnnotation:   dpu.Spec.Cluster.Namespace,
						TemplateDPUFlavorNameAnnotation:      dpu.Spec.DPUFlavor,
						TemplateDPUFlavorNamespaceAnnotation: dpu.Namespace,
					},
				},
				Data: map[string]string{ConfigMapDataKey: string(ignitionTemplate)},
			}
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			controllerCtx := &util.ControllerContext{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(templateCM).Build(),
			}
			operatorConfig := operatorv1.DPFOperatorConfig{
				ObjectMeta: metav1.ObjectMeta{Namespace: operatorNamespace},
				Spec: operatorv1.DPFOperatorConfigSpec{
					ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
						EnableDynamicBFCFGTemplates: true,
					},
				},
			}
			params := cloudinit.Params{
				DPUHostName:         "test-dpu",
				DPUName:             "dpu-1",
				DPUNamespace:        "ns-1",
				DPUUID:              "uid-123",
				ControlPlaneMTU:     1500,
				BootstrapKubeconfig: sampleKubeconfig,
			}

			out, err := GenerateBFConfigWithParams(context.Background(), controllerCtx, dpu, &provisioningv1.DPUFlavor{}, params, operatorConfig)
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Valid(out)).To(BeTrue(), "rendered bf.cfg is not valid JSON:\n%s", out)

			var ign struct {
				Storage struct {
					Files []struct {
						Path     string `json:"path"`
						Contents struct {
							Source string `json:"source"`
						} `json:"contents"`
					} `json:"files"`
				} `json:"storage"`
			}
			Expect(json.Unmarshal(out, &ign)).To(Succeed())
			sources := map[string]string{}
			for _, f := range ign.Storage.Files {
				sources[f.Path] = f.Contents.Source
			}
			Expect(sources).To(Equal(map[string]string{
				"/etc/temp_bfcfg_strings.env":                "data:,bfb_pre_install%20bfb_modify_os%20bfb_post_install",
				"/etc/hostname":                              "data:,test-dpu",
				"/etc/dpf/environment":                       "data:,DPUName=dpu-1%0ADPUNamespace=ns-1%0ADPUUID=uid-123%0ADPUMode=zero-trust%0AControlPlaneMTU=1500%0A",
				"/var/lib/dpf/dpuagent/bootstrap-kubeconfig": "data:;base64," + base64.StdEncoding.EncodeToString([]byte(sampleKubeconfig)),
			}))
		})

		Describe("cloud-init YAML with default template", func() {
			var (
				flavor *provisioningv1.DPUFlavor
			)

			extractYAML := func(data []byte) []byte {
				start := strings.Index(string(data), "#cloud-config")
				Expect(start).NotTo(Equal(-1))
				end := strings.Index(string(data)[start:], "\nEOF\n")
				Expect(end).To(BeNumerically(">", 0))
				return []byte(string(data)[start : start+end+1])
			}

			getWriteFile := func(parsed *CloudConfig, filePath string) *WriteFile {
				for i := range parsed.WriteFiles {
					if parsed.WriteFiles[i].Path == filePath {
						return &parsed.WriteFiles[i]
					}
				}
				Fail("write_files entry not found: " + filePath)
				return nil
			}

			generateAndParse := func(opts cloudinit.Params) ([]byte, *CloudConfig) {
				Expect(opts.ApplyFlavor(flavor)).To(Succeed())
				got, err := generateDefault(flavor, opts)
				Expect(err).NotTo(HaveOccurred())
				parsed := &CloudConfig{}
				Expect(yaml.Unmarshal(extractYAML(got), parsed)).To(Succeed())
				return got, parsed
			}

			BeforeEach(func() {
				flavor = &provisioningv1.DPUFlavor{}
				Expect(yaml.Unmarshal([]byte(testDPUFlavorYAML), flavor)).To(Succeed())
			})

			It("should produce valid YAML with all branches enabled (indentation validation)", func() {
				_, parsed := generateAndParse(cloudinit.Params{
					DPUHostName:            "test-dpu",
					KubeadmSecretName:      "test-secret",
					KubeadmSecretNamespace: "default",
					BootstrapKubeconfig:    sampleKubeconfig,
					RedfishInterface:       true,
					OOBNetwork:             true,
					ControlPlaneMTU:        1500,
					DPUName:                "dpu-1",
					DPUNamespace:           "ns-1",
					DPUAgentRepoURL:        "http://bfb-registry:8080/deb",
					AstraEnabled:           true,
				})

				netplanFile := getWriteFile(parsed, "/etc/netplan/50-dpf-bootstrap.yaml")
				Expect(netplanFile.Permissions).To(Equal("0600"))
				expectedNetplan := skipFirstEmptyLine(`
network:
  renderer: networkd
  version: 2
  ethernets:
    oob_net0:
      dhcp4: true
      dhcp6: false
      accept-ra: false
      mtu: 1500
`)
				Expect(netplanFile.Content).To(Equal(expectedNetplan))

				configFile := getWriteFile(parsed, "/etc/test.conf")
				Expect(configFile.Content).To(Equal("key=value\n"))

				// The OVS script is written by the dpu-agent from the current flavor
				// at execution time, never through cloud-init.
				for _, f := range parsed.WriteFiles {
					Expect(f.Path).NotTo(Equal("/opt/dpf/ovs.sh"))
					Expect(f.Path).NotTo(Equal("/opt/dpf/dpuflavor.yaml"))
				}

				agentConf := getWriteFile(parsed, "/opt/dpf/dpuagent.conf")
				Expect(agentConf.Permissions).To(Equal("0600"))
				expectedAgentConf := skipFirstEmptyLine(`
--dpu-name=dpu-1
--dpu-namespace=ns-1
--dpu-uid=
--control-plane-mtu=1500
--zero-trust-mode=true
--astra-enabled=true
--nic-device-count=8
--kubeadm-secret-name=test-secret
--kubeadm-secret-namespace=default
--bootstrap-kubeconfig=/var/lib/dpf/dpuagent/bootstrap-kubeconfig
`)
				Expect(agentConf.Content).To(Equal(expectedAgentConf))

				kubeconfigFile := getWriteFile(parsed, "/var/lib/dpf/dpuagent/bootstrap-kubeconfig")
				Expect(kubeconfigFile.Permissions).To(Equal("0600"))
				Expect(kubeconfigFile.Content).To(Equal(sampleKubeconfig))

				aptSource := getWriteFile(parsed, "/etc/apt/sources.list.d/dpf.list")
				Expect(aptSource.Permissions).To(Equal("0644"))
				Expect(aptSource.Content).To(Equal("deb [trusted=yes] http://bfb-registry:8080/deb ./\n"))

				installFile := getWriteFile(parsed, "/opt/dpf/install-dpu-agent.sh")
				Expect(installFile.Permissions).To(Equal("0700"))

				Expect(parsed.RunCmd).To(Equal([][]string{
					{"/opt/dpf/install-dpu-agent.sh"},
				}))
			})

			It("redfish mode: BMC functions, OOB network, kubeconfig", func() {
				raw, parsed := generateAndParse(cloudinit.Params{
					DPUHostName:            "test-dpu",
					KubeadmSecretName:      "test-secret",
					KubeadmSecretNamespace: "default",
					BootstrapKubeconfig:    sampleKubeconfig,
					RedfishInterface:       true,
					OOBNetwork:             true,
					ControlPlaneMTU:        1500,
					DPUName:                "dpu-1",
					DPUNamespace:           "ns-1",
					DPUAgentRepoURL:        "http://bfb-registry:8080/deb",
				})

				Expect(string(raw)).To(ContainSubstring("pre_bmc_components_update"))
				Expect(string(raw)).To(ContainSubstring("post_bmc_components_update"))
				Expect(string(raw)).NotTo(ContainSubstring("console=ttyAMA0 console=hvc0"))
				Expect(string(raw)).NotTo(ContainSubstring("00-tmfifo.network"))

				netplanFile := getWriteFile(parsed, "/etc/netplan/50-dpf-bootstrap.yaml")
				expectedNetplan := skipFirstEmptyLine(`
network:
  renderer: networkd
  version: 2
  ethernets:
    oob_net0:
      dhcp4: true
      dhcp6: false
      accept-ra: false
      mtu: 1500
`)
				Expect(netplanFile.Content).To(Equal(expectedNetplan))

				agentConf := getWriteFile(parsed, "/opt/dpf/dpuagent.conf")
				expectedAgentConf := skipFirstEmptyLine(`
--dpu-name=dpu-1
--dpu-namespace=ns-1
--dpu-uid=
--control-plane-mtu=1500
--zero-trust-mode=true
--astra-enabled=false
--nic-device-count=8
--kubeadm-secret-name=test-secret
--kubeadm-secret-namespace=default
--bootstrap-kubeconfig=/var/lib/dpf/dpuagent/bootstrap-kubeconfig
`)
				Expect(agentConf.Content).To(Equal(expectedAgentConf))

				kubeconfigFile := getWriteFile(parsed, "/var/lib/dpf/dpuagent/bootstrap-kubeconfig")
				Expect(kubeconfigFile.Content).To(Equal(sampleKubeconfig))
			})

			It("verify bf.cfg template output updates bmc firmware in both zero trust and trusted host modes", func() {
				zeroTrust := cloudinit.Params{
					DPUHostName:            "test-dpu",
					KubeadmSecretName:      "test-secret",
					KubeadmSecretNamespace: "default",
					BootstrapKubeconfig:    sampleKubeconfig,
					RedfishInterface:       true,
				}
				trustedHost := cloudinit.Params{
					DPUHostName:            "test-dpu",
					KubeadmSecretName:      "test-secret",
					KubeadmSecretNamespace: "default",
					RedfishInterface:       false,
				}
				for _, params := range []cloudinit.Params{zeroTrust, trustedHost} {
					Expect(params.ApplyFlavor(flavor)).To(Succeed())
					got, err := generateDefault(flavor, params)
					Expect(err).NotTo(HaveOccurred())
					Expect(string(got)).To(ContainSubstring("pre_bmc_components_update"))
				}
			})

			It("bf.cfg template output format", func() {
				tmpl, err := template.New("").Funcs(sprig.FuncMap()).Parse(string(DefaultBFCFGTemplateData))
				Expect(err).NotTo(HaveOccurred())

				files := []cloudinit.File{
					{Path: "/mnt/etc/file1", Content: "content1\n"},
					{Path: "/mnt/etc/file2", Content: "line1\nline2\n"},
					{Path: "/mnt/etc/file3", Content: "no-trailing-newline"},
				}

				var buf bytes.Buffer
				Expect(tmpl.Execute(&buf, &defaultBFCFGData{
					BFGCFGParams:     []string{"PARAM1=yes", "PARAM2=no"},
					RedfishInterface: true,
					OOBNetwork:       true,
					CloudInitFiles:   files,
				})).To(Succeed())
				Expect(buf.String()).To(Equal(skipFirstEmptyLine(`
PARAM1=yes
PARAM2=no


BMC_PASSWORD="$(tr -dc 'A-Za-z0-9' </dev/urandom | head -c 4)-$(tr -dc 'A-Za-z0-9' </dev/urandom | head -c 4)_$(tr -dc '0-9' </dev/urandom | head -c 2)$(tr -dc 'a-z' </dev/urandom | head -c 1)$(tr -dc 'A-Z' </dev/urandom | head -c 1)"
BMC_USER="fw_updater"
BMC_REBOOT="yes"
CEC_REBOOT="yes"
USER_ID=8

pre_bmc_components_update() {
    ipmitool user set name $USER_ID $BMC_USER
    ipmitool user set password $USER_ID $BMC_PASSWORD
    ipmitool user enable $USER_ID
    ipmitool channel setaccess 1 $USER_ID ipmi=on
    ipmitool user priv $USER_ID 0x4 1
}

post_bmc_components_update() {
    ipmitool user set name $USER_ID ""
}

bfb_modify_os()
{
    dpf_disable_default_ovs_bridges || return 1
cat << \EOF > /mnt/etc/file1
content1
EOF

cat << \EOF > /mnt/etc/file2
line1
line2
EOF

cat << \EOF > /mnt/etc/file3
no-trailing-newline
EOF
}
` + expectedOVSBridgeFunction)))
			})

			It("gNOI mode: tmfifo network, no kubeconfig", func() {
				raw, parsed := generateAndParse(cloudinit.Params{
					DPUHostName:            "test-dpu",
					KubeadmSecretName:      "test-secret",
					KubeadmSecretNamespace: "default",
					RedfishInterface:       false,
					OOBNetwork:             false,
					ControlPlaneMTU:        1500,
					DPUName:                "dpu-1",
					DPUNamespace:           "ns-1",
					DPUAgentRepoURL:        "http://[fe80::1%25tmfifo_net0]:11029/deb",
				})

				Expect(string(raw)).To(ContainSubstring("pre_bmc_components_update"))
				Expect(string(raw)).To(ContainSubstring("console=ttyAMA0 console=hvc0"))
				Expect(string(raw)).To(ContainSubstring(`mkdir -p /mnt/etc/systemd/network
cat << \EOF > /mnt/etc/systemd/network/00-tmfifo.network
[Match]
Name=tmfifo_net0

[Network]
Address=fe80::2/64
LinkLocalAddressing=no
EOF
`))

				netplanFile := getWriteFile(parsed, "/etc/netplan/50-dpf-bootstrap.yaml")
				expectedNetplan := skipFirstEmptyLine(`
network:
  renderer: networkd
  version: 2
  ethernets:
    oob_net0:
      dhcp4: false
      dhcp6: false
      accept-ra: false
      link-local: []
      optional: true
    tmfifo_net0:
      addresses:
      - fe80::2/64
      dhcp4: false
`)
				Expect(netplanFile.Content).To(Equal(expectedNetplan))

				agentConf := getWriteFile(parsed, "/opt/dpf/dpuagent.conf")
				expectedAgentConf := skipFirstEmptyLine(`
--dpu-name=dpu-1
--dpu-namespace=ns-1
--dpu-uid=
--control-plane-mtu=1500
--zero-trust-mode=false
--astra-enabled=false
--nic-device-count=8
--kubeadm-secret-name=test-secret
--kubeadm-secret-namespace=default
`)
				Expect(agentConf.Content).To(Equal(expectedAgentConf))

				for _, f := range parsed.WriteFiles {
					Expect(f.Path).NotTo(Equal("/var/lib/dpf/dpuagent/bootstrap-kubeconfig"))
				}
			})

		})
	})
)

var _ = Describe("getTemplateDataFromConfigMap", func() {
	const testProvisioningNamespace = "dpf-provisioning"

	var (
		ctx              context.Context
		scheme           *runtime.Scheme
		namespace        string
		clusterName      string
		clusterNamespace string
	)

	BeforeEach(func() {
		ctx = context.Background()
		scheme = runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())
		namespace = "dpf-system"
		clusterName = "my-cluster"
		clusterNamespace = testProvisioningNamespace
	})

	makeConfigMap := func(name string, templateData string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels: map[string]string{
					TemplateLabel: "true",
				},
				Annotations: map[string]string{
					TemplateClusterNameAnnotation:      clusterName,
					TemplateClusterNamespaceAnnotation: clusterNamespace,
				},
			},
			Data: map[string]string{
				ConfigMapDataKey: templateData,
			},
		}
	}

	It("should return nil when no matching ConfigMaps exist", func() {
		c := fake.NewClientBuilder().WithScheme(scheme).Build()
		_, err := getTemplateDataFromConfigMap(ctx, c, namespace, clusterName, clusterNamespace)
		Expect(err).To(HaveOccurred())
	})

	It("should return template data when exactly one matching ConfigMap exists", func() {
		cm := makeConfigMap("bfcfg-template-1", "hostname={{.DPUHostName}}")
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()

		data, err := getTemplateDataFromConfigMap(ctx, c, namespace, clusterName, clusterNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(data).NotTo(BeNil())
		Expect(string(data)).To(Equal("hostname={{.DPUHostName}}"))
	})

	It("should return an error when multiple matching ConfigMaps exist", func() {
		cm1 := makeConfigMap("bfcfg-template-1", "template1")
		cm2 := makeConfigMap("bfcfg-template-2", "template2")
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm1, cm2).Build()

		data, err := getTemplateDataFromConfigMap(ctx, c, namespace, clusterName, clusterNamespace)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("found 2 bf.cfg template ConfigMaps"))
		Expect(data).To(BeNil())
	})

	It("should return an error when the ConfigMap is missing the template data key", func() {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bfcfg-template-no-key",
				Namespace: namespace,
				Labels: map[string]string{
					TemplateLabel: "true",
				},
				Annotations: map[string]string{
					TemplateClusterNameAnnotation:      clusterName,
					TemplateClusterNamespaceAnnotation: clusterNamespace,
				},
			},
			Data: map[string]string{
				"wrong-key": "some data",
			},
		}
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()

		data, err := getTemplateDataFromConfigMap(ctx, c, namespace, clusterName, clusterNamespace)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("missing required key"))
		Expect(err.Error()).To(ContainSubstring(ConfigMapDataKey))
		Expect(data).To(BeNil())
	})

	It("should not match ConfigMaps for a different DPUCluster", func() {
		cm := makeConfigMap("bfcfg-template-different-cluster", "template")
		cm.Annotations[TemplateClusterNameAnnotation] = "different-cluster"
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()

		_, err := getTemplateDataFromConfigMap(ctx, c, namespace, clusterName, clusterNamespace)
		Expect(err).To(HaveOccurred())
	})

	It("should not match ConfigMaps for a DPUCluster in a different namespace", func() {
		cm := makeConfigMap("bfcfg-template-different-cluster-ns", "template")
		cm.Annotations[TemplateClusterNamespaceAnnotation] = "other-namespace"
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()

		_, err := getTemplateDataFromConfigMap(ctx, c, namespace, clusterName, clusterNamespace)
		Expect(err).To(HaveOccurred())
	})

	It("should ignore other annotations on the ConfigMap", func() {
		cm := makeConfigMap("bfcfg-template-extra-annotations", "template")
		cm.Annotations["provisioning.dpu.nvidia.com/bfcfg-template-bfb-name"] = "any-bfb"
		cm.Annotations["provisioning.dpu.nvidia.com/bfcfg-template-dpuflavor-name"] = "any-flavor"
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()

		data, err := getTemplateDataFromConfigMap(ctx, c, namespace, clusterName, clusterNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(Equal("template"))
	})

	It("should not match ConfigMaps in a different namespace", func() {
		cm := makeConfigMap("bfcfg-template-wrong-ns", "template")
		cm.Namespace = "other-namespace"
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()

		_, err := getTemplateDataFromConfigMap(ctx, c, namespace, clusterName, clusterNamespace)
		Expect(err).To(HaveOccurred())
	})
})
