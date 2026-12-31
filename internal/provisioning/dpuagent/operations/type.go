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

package operations

import (
	"context"
	"errors"
	"fmt"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/cmd/dpuagent/opts"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/statestore"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/statusmanager"
	pciutil "github.com/nvidia/doca-platform/internal/provisioning/utils/pci"

	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DefaultKubeletKubeconfigPath is the default path to the kubelet kubeconfig on DPU nodes.
const DefaultKubeletKubeconfigPath = "/etc/kubernetes/kubelet.conf"

// ErrBootstrapAborted indicates bootstrap exited so the owned-DPU watch can handle reprovision.
var ErrBootstrapAborted = errors.New("bootstrap aborted for DPU reprovision")

// Operation is the interface for all operations.
// The same optCtx instance is passed to all operations, which can be used to pass data between operations.
// Since the optCtx is not thread-safe, do not execute operations in parallel.
type Operation interface {
	Name() string
	ConditionType() string
	Execute(execCtx context.Context, optCtx *Context) error
	ShouldSkip(optCtx *Context) bool
	ShouldUpdateStatusBeforeContinue(optCtx *Context) bool
}

// Context is the context for all operations.
// It is passed to all operations and can be used to pass data between operations.
// It is not thread-safe: operations run sequentially on one goroutine, and the
// NIC runtime-config loop is stopped before a pipeline restart rewrites the
// flavor, so the flavor is only ever accessed from one goroutine at a time.
// Status is safe for concurrent use.
type Context struct {
	// Options are the options for the DPU agent, loaded at startup (e.g. from command line).
	Options opts.Options

	// RebootMethodDiscovery is set once per agent run before operations execute.
	// When true, the agent reports RebootMethodDiscovery=True (device-query path) on status condition;
	RebootMethodDiscovery bool

	// Client is the controller-runtime client used to fetch Kubernetes objects
	// (e.g. DPU, Secret, BlueFieldSoftware). Both zero-trust and trusted-host
	// modes use the same client; trusted-host routes through an HTTP proxy.
	Client client.Client

	// WatchClient watches DPU CR changes for owned-DPU reprovision reconcile.
	WatchClient client.WithWatch

	// K8sClient is the typed kubernetes clientset, used by operations that need
	// APIs not exposed by the controller-runtime client (e.g. Discovery).
	K8sClient kubernetes.Interface

	// DPUFlavor is the live DPUFlavor named by LatestDPU.spec.dpuFlavor.
	// GetLatestDPU loads it from the API on each Run(). A retry that observes a
	// flavor generation change applies the fetched flavor here, after stopping
	// the NIC runtime-config loop, so the restarted pipeline converges on it.
	// Writes happen only on the Run goroutine while the loop is stopped.
	DPUFlavor provisioningv1.DPUFlavor

	// LatestDPU is the current DPU resource, populated by GetLatestDPU.
	// Operations use it to read spec/status and to decide behavior.
	LatestDPU *provisioningv1.DPU

	// Status holds the in-memory AgentStatus. Operations change it with UpdateLocal, read it
	// with GetLocal, and push it to the DPU CR with UpdateRemote. It is safe for concurrent use.
	Status *statusmanager.Manager

	// StateStore keeps the agent's own state for this DPU on the DPU, so operations do not read it
	// back from the DPU CR. Each operation that owns state uses its own file name.
	StateStore *statestore.Store

	// CondMessage is cleared before each operation attempt. On success, dpuagent
	// truncates and writes it to the operation condition message.
	CondMessage string

	// DeferredNVConfigParams lists flavor NVConfig parameters not exposed by mlxconfig q
	// on the current pass (device-query path). Populated by nvconfig; reboot fails with
	// NoAction while any entries remain because they cannot be applied without a reboot.
	DeferredNVConfigParams []DeferredNVConfigParam

	// CurrentBootID caches the current host boot_id for this agent run so reboot
	// operations do not need to read it repeatedly.
	CurrentBootID string

	// nsPorts caches the discovered N/S NIC ports. Access via NSPorts().
	nsPorts []pciutil.NICPort

	// resolvedNVConfig caches the once-resolved PCI→NVConfig params and host-OS-init
	// release PCI. Set only after a successful EnsureResolved (nvconfig package).
	// snapshotPreInstallCtx must not copy this field — pre-install may swap DPUFlavor.
	resolvedNVConfig *ResolvedNVConfig

	// ewPorts caches the discovered E/W NIC ports. Access via EWPorts().
	ewPorts []pciutil.NICPort

	// DiscoverPorts discovers physical NIC ports for the given scope.
	// If nil, DefaultPortDiscoverer.DiscoverPhysicalPort(FilterForScope(scope)) is used,
	// followed by VerifyNSUplinksRegistered for the N/S and all scopes.
	// Tests inject this to stub discovery for N/S, E/W, or all.
	DiscoverPorts func(scope pciutil.PortScope) ([]pciutil.NICPort, error)

	// GrubConfigChanged is set by ConfigureKernelCmdLine when it writes a new grub config
	// and runs update-grub. HandleReboot uses this to force a reboot even when the reboot
	// method is NoAction, so that the new kernel parameters take effect.
	GrubConfigChanged bool

	// SRIOVState holds sriovconfig plans for the shared device-plugin config.
	// Untyped to avoid an import cycle; only sriovconfig.sharedState should read it.
	SRIOVState any

	// ReapplyConfig is true only while an in-place reconfig Run() is executing
	// (either triggered in-process by the DPU watch, or on startup after an
	// agent upgrade via the reconfig marker file).
	// NVConfig must not skip on a leftover NVConfigApplied=True, and StartKubelet
	// must not bounce kubelet. A normal process restart leaves this false, so the
	// same-boot NVConfigApplied skip still applies after an OS reboot.
	ReapplyConfig bool

	// WaitForDPUConfig makes the upgraded agent wait for the controller to enter
	// DPU Config before applying the flavor for the first time.
	WaitForDPUConfig bool

	// FlavorUpdated is set when a retry observed a new flavor generation and the
	// pipeline restarted to converge on the updated spec. Unlike ReapplyConfig it
	// stays set for the rest of the process: success conditions recorded against
	// the old flavor (e.g. NVConfigApplied on the legacy boot-ID path) must not
	// skip re-application. ResetPerRunState must not clear it.
	FlavorUpdated bool
}

// DeferredNVConfigParam is one deferred mlxconfig set request for a PCI device.
type DeferredNVConfigParam struct {
	Device string
	Params string
}

// NVConfigParams is the resolved apply plan for one PCI function. Params and Force are kept
// together so the flag cannot drift away from the parameters it applies to.
type NVConfigParams struct {
	// Params is the space-joined NVConfig parameters (empty = reset-only).
	Params string
	// Force applies the batch with --force and skips the mlxconfig q deferral filter.
	Force bool
}

// ResolvedNVConfig is the once-resolved view of DPUFlavor.spec.nvconfig against discovered N/S ports.
type ResolvedNVConfig struct {
	// PCIToParams maps PCI address to its resolved apply plan.
	PCIToParams map[string]NVConfigParams
	// HostOSInitPCIs are the sorted PCI devices used for mlxreg host OS init release.
	HostOSInitPCIs []string
	// HostOSInitRequired is true when flavor nvconfig requests DELAY_HOST_OS_INIT user-mode (0x3).
	HostOSInitRequired bool
}

// GetResolvedNVConfig returns the cached ResolvedNVConfig, or nil if not yet resolved.
func (ctx *Context) GetResolvedNVConfig() *ResolvedNVConfig {
	return ctx.resolvedNVConfig
}

// SetResolvedNVConfig caches a successful resolve. Call only after full success; do not
// cache errors (same semantics as NSPorts).
func (ctx *Context) SetResolvedNVConfig(r *ResolvedNVConfig) {
	ctx.resolvedNVConfig = r
}

// FetchDPUFlavor GETs the DPUFlavor already named on the context and reports
// whether its metadata.generation differs from the context flavor's, i.e. the
// spec was edited. The DPU object is not read and the context is NOT modified:
// callers decide what to do with the fetched object. A caller that observes an
// unchanged generation must discard it — the spec is identical and only
// metadata could differ. A caller that applies a changed flavor to the context
// must first stop the NIC runtime-config loop, the only concurrent reader of
// the context flavor, and drop the resolved NVConfig cache, which was built
// from the old spec.
func (ctx *Context) FetchDPUFlavor(execCtx context.Context) (*provisioningv1.DPUFlavor, bool, error) {
	if ctx == nil || ctx.Client == nil {
		return nil, false, nil
	}
	current := ctx.DPUFlavor
	if current.Name == "" {
		return nil, false, nil
	}
	flavor := &provisioningv1.DPUFlavor{}
	key := client.ObjectKey{Namespace: ctx.Options.DPUNamespace, Name: current.Name}
	if err := ctx.Client.Get(execCtx, key, flavor); err != nil {
		return nil, false, fmt.Errorf("get DPUFlavor %s/%s: %w", key.Namespace, key.Name, err)
	}
	changed := flavor.GetGeneration() != current.GetGeneration()
	if changed {
		klog.InfoS("observed DPUFlavor generation change", "flavor", klog.KObj(flavor), "generation", flavor.GetGeneration())
	}
	return flavor, changed, nil
}

// ResetPerRunState clears caches that must not leak from a previous Run() into a
// later in-process Run(). Port discovery caches are kept: the NICs do not change.
func (ctx *Context) ResetPerRunState() {
	if ctx == nil {
		return
	}
	ctx.SetResolvedNVConfig(nil)
	ctx.GrubConfigChanged = false
	ctx.DeferredNVConfigParams = nil
	ctx.SRIOVState = nil
	ctx.CondMessage = ""
}

// NSPorts returns the discovered N/S NIC ports, running discovery on the first
// successful call and caching the result. Errors are NOT cached so that the
// caller's retry loop will re-attempt discovery.
func (ctx *Context) NSPorts() ([]pciutil.NICPort, error) {
	return ctx.Ports(pciutil.PortScopeNS)
}

// EWPorts returns the discovered E/W NIC ports, running discovery on the first
// successful call and caching the result. Errors are NOT cached so that the
// caller's retry loop will re-attempt discovery.
func (ctx *Context) EWPorts() ([]pciutil.NICPort, error) {
	return ctx.Ports(pciutil.PortScopeEW)
}

// Ports returns physical NIC ports for scope. N/S and E/W results are cached
// separately on first success; PortScopeAll is not cached.
func (ctx *Context) Ports(scope pciutil.PortScope) ([]pciutil.NICPort, error) {
	switch scope {
	case pciutil.PortScopeNS:
		if ctx.nsPorts != nil {
			return ctx.nsPorts, nil
		}
	case pciutil.PortScopeEW:
		if ctx.ewPorts != nil {
			return ctx.ewPorts, nil
		}
	case pciutil.PortScopeAll:
		// no dedicated cache; discover once per call
	default:
		return nil, fmt.Errorf("unknown port scope %q", scope)
	}

	ports, err := ctx.discoverPorts(scope)
	if err != nil {
		return nil, err
	}
	switch scope {
	case pciutil.PortScopeNS:
		ctx.nsPorts = ports
	case pciutil.PortScopeEW:
		ctx.ewPorts = ports
	}
	return ports, nil
}

func (ctx *Context) discoverPorts(scope pciutil.PortScope) ([]pciutil.NICPort, error) {
	if ctx.DiscoverPorts != nil {
		return ctx.DiscoverPorts(scope)
	}
	filter, err := pciutil.FilterForScope(scope)
	if err != nil {
		return nil, err
	}
	ports, err := pciutil.DefaultPortDiscoverer.DiscoverPhysicalPort(filter)
	if err != nil {
		return nil, err
	}
	if scope != pciutil.PortScopeEW {
		if err := pciutil.DefaultPortDiscoverer.VerifyNSUplinksRegistered(ports); err != nil {
			return nil, err
		}
	}
	return ports, nil
}
