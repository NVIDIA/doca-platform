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

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/dns"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/getdpu"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/kubelet"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/laststartuptime"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/netplan"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/nodeip"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations/nvconfig"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/statestore"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/statusmanager"
	hostutil "github.com/nvidia/doca-platform/internal/provisioning/hostagent/util"
	nvconfigutil "github.com/nvidia/doca-platform/internal/provisioning/utils/nvconfig"
	"github.com/nvidia/doca-platform/test/mock/dpuagent/pkg/config"
	"github.com/nvidia/doca-platform/test/mock/dpuagent/pkg/node"
	"github.com/nvidia/doca-platform/test/mock/dpuagent/pkg/phasedelay"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// runInputs is what one agent run receives from the supervisor.
type runInputs struct {
	// rebootMethod is the element of agent.rebootMethod this run reports from Handle Reboot.
	rebootMethod provisioningv1.RebootMethodType
	// powerOff simulates `shutdown -h now` on the Redfish side (System Level Reset).
	powerOff func()
	joinMode config.JoinMode
	joiner   *node.Joiner
	// startPhase is the phase the agent-start operations count against: OS Installing for a newly
	// installed OS, otherwise the phase of the reset. Perform ARM Force Restart has no share.
	startPhase provisioningv1.DPUPhase
	delays     *phasedelay.Delays
}

// op is a no-op operation that keeps the name, condition type, skip rule and status-update rule of
// the real operation and writes nothing but its own condition unless execute says otherwise.
type op struct {
	name         string
	condType     string
	skip         func(*operations.Context) bool
	updateBefore bool
	execute      func(context.Context, *operations.Context) error
}

func (o *op) Name() string          { return o.name }
func (o *op) ConditionType() string { return o.condType }
func (o *op) ShouldSkip(ctx *operations.Context) bool {
	return o.skip != nil && o.skip(ctx)
}
func (o *op) ShouldUpdateStatusBeforeContinue(*operations.Context) bool { return o.updateBefore }
func (o *op) Execute(ctx context.Context, optCtx *operations.Context) error {
	if o.execute == nil {
		return nil
	}
	return o.execute(ctx, optCtx)
}

func never(*operations.Context) bool { return false }

// stagedOp is an operation with the phase delay step it counts against; parts is how many
// operations share that phase and step.
type stagedOp struct {
	operations.Operation
	phase provisioningv1.DPUPhase
	step  phasedelay.Step
	parts int
}

// stage tags ops with the phase and step they count against, sharing it equally.
func stage(phase provisioningv1.DPUPhase, step phasedelay.Step, ops ...operations.Operation) []stagedOp {
	staged := make([]stagedOp, len(ops))
	for i, o := range ops {
		staged[i] = stagedOp{Operation: o, phase: phase, step: step, parts: len(ops)}
	}
	return staged
}

// alreadyTrue skips an operation whose condition the previous run already reported True, the way
// the real DNS operation does.
func alreadyTrue(condType string) func(*operations.Context) bool {
	return func(ctx *operations.Context) bool {
		if ctx.LatestDPU == nil || ctx.LatestDPU.Status.AgentStatus == nil {
			return false
		}
		cond := meta.FindStatusCondition(ctx.LatestDPU.Status.AgentStatus.Conditions, condType)
		return cond != nil && cond.Status == metav1.ConditionTrue
	}
}

// buildOperations returns the operations of internal/provisioning/dpuagent NewDPUAgent in the
// same order with the same names, condition types, skip rules and status-update rules. They are
// grouped by the controller gate they hold up, which decides the phase their delay counts against:
// Report Last Startup Time ends OS Installing or Rebooting, DPU Config waits for the reboot method
// from Handle Reboot, DPU Cluster Config for the Node registered by Start Kubelet and Service
// Readiness for hostOSInit from Release Host OS Init.
func buildOperations(in *runInputs) []stagedOp {
	removeBuiltinKubelet, configureKubelet, startKubelet := kubeletOperations(in)
	return slices.Concat(
		stage(in.startPhase, phasedelay.StepAgentStart,
			&op{name: "Load kernel modules", condType: "KernelModuleLoaded", skip: never},
			&op{name: "Configure Network", condType: "NetworkConfigured", skip: never},
			&netplan.CheckNetwork{},
			&laststartuptime.ReportLastStartupTime{},
		),
		stage(provisioningv1.DPUConfig, phasedelay.StepOperation,
			&getdpu.GetLatestDPU{},
			&op{name: "Configure DNS", condType: dns.CondDNSConfigured, skip: alreadyTrue(dns.CondDNSConfigured), updateBefore: true},
			&op{name: "Verify Static Files", condType: "StaticFilesVerified", skip: never},
			&op{name: "Install Packages", condType: "PackagesInstalled", updateBefore: true,
				skip: func(ctx *operations.Context) bool { return len(ctx.DPUFlavor.Spec.Packages) == 0 }},
			&op{name: "Manage Systemd Services", condType: "SystemdServicesManaged",
				skip: func(ctx *operations.Context) bool { return len(ctx.DPUFlavor.Spec.SystemdServices) == 0 }},
			removeBuiltinKubelet,
			&op{name: "Set Sysctl", condType: "SysctlParametersSet", skip: never},
			&op{name: "Check Sysctl Parameters", condType: "SysctlParametersChecked", skip: never},
			&op{name: "Configure Kernel Cmd Line", condType: "KernelCmdLineConfigured", skip: noKernelParameters},
			&op{name: "Configure Containerd", condType: "ContainerdConfigured", skip: never},
			&op{name: "Ensure DPU Mode", condType: "DpuModeEnsured", skip: never},
			// BF4 + Astra only. The real operation also drives the E/W NIC conditions from a runtime
			// loop the mock does not have; without them DPU Config does not wait for E/W runtime config.
			&op{name: "NIC provisioning", condType: "NICProvisioning",
				skip: func(ctx *operations.Context) bool { return !ctx.Options.AstraEnabled || ctx.Options.SkipAstra }},
			&op{name: "NVConfig", condType: nvconfig.CondNVConfigApplied, skip: never, updateBefore: true},
			&op{name: "Handle Reboot", condType: "RebootHandled", skip: never, updateBefore: true, execute: in.handleReboot},
		),
		stage(provisioningv1.DPUClusterConfig, phasedelay.StepOperation,
			&op{name: "Check Kernel Cmd Line", condType: "KernelCmdLineChecked", skip: noKernelParameters},
			&op{name: "Configure SF", condType: "SFCreated", skip: never},
			&op{name: "Set VF MAC", condType: "VFMacSet", skip: never},
			&op{name: "Run OVS Script", condType: "OVSScriptRun",
				skip: func(ctx *operations.Context) bool {
					return strings.TrimSpace(ctx.DPUFlavor.Spec.OVS.RawConfigScript) == ""
				}},
			&op{name: "Set Netplan Underlay MTU", condType: "UnderlayNetplanMTUConfigured", skip: never},
			&op{name: "Check Bridge", condType: "BridgeChecked",
				skip: func(ctx *operations.Context) bool { return ctx.Options.ZeroTrustMode }},
			&mockIPv4OOBNetwork{},
			&op{name: "Set Kubelet Node IP", condType: "KubeletNodeIPSet", updateBefore: true,
				skip: func(ctx *operations.Context) bool {
					return !ctx.Options.UsesIPv6() || ctx.Options.SkipConfigureKubelet
				}},
			configureKubelet,
			startKubelet,
		),
		stage(provisioningv1.DPUServiceReadiness, phasedelay.StepOperation,
			&op{name: "Report Node Labels", condType: "NodeLabelsReported", skip: never, updateBefore: true},
			&op{name: "Release Host OS Init", condType: "ReleaseHostOSInit", skip: never, updateBefore: true, execute: releaseHostOSInit},
		),
	)
}

// mockIPv4OOBNetwork keeps the real operation's skip and status-update rules.
// The mock pod has no oob_net0, so simulate a healthy link with TEST-NET-1 addresses.
type mockIPv4OOBNetwork struct{ nodeip.ReportIPv4OOBNetwork }

func (*mockIPv4OOBNetwork) Execute(_ context.Context, optCtx *operations.Context) error {
	optCtx.Status.UpdateLocal(func(s *provisioningv1.AgentStatus) {
		s.OOBNetwork = &provisioningv1.OOBNetworkStatus{
			Addresses:  &[]provisioningv1.OOBAddress{{Address: "192.0.2.10", Family: corev1.IPv4Protocol, DefaultRoute: ptr.To(true)}},
			DNSServers: []string{"192.0.2.53"},
		}
	})
	return nil
}

func noKernelParameters(ctx *operations.Context) bool {
	return len(ctx.DPUFlavor.Spec.Grub.KernelParameters) == 0
}

// kubeletOperations returns the three kubelet operations. Remove Built-in Kubelet and Configure
// Kubelet only report their conditions in both modes; Start Kubelet is the one step that joins the
// DPU cluster. In simulated mode it replays kubeadm join and node registration in-process with
// client-go. In kubelet (VM) mode it is the real `systemctl start kubelet`, so the VM image is
// responsible for a kubelet that is already configured to join the DPU cluster.
func kubeletOperations(in *runInputs) (remove, configure, start operations.Operation) {
	remove = &op{name: "Remove Built-in Kubelet", condType: "BuiltinKubeletRemoved", skip: never}
	configure = &op{name: "Configure Kubelet", condType: "KubeletConfigured", skip: never, updateBefore: true}
	if in.joinMode == config.JoinKubelet {
		return remove, configure, &kubelet.StartKubelet{}
	}
	start = &op{name: "Start Kubelet", condType: "KubeletStarted", skip: never, execute: in.startKubelet}
	return remove, configure, start
}

// handleReboot replays reboot.HandleReboot on the device-query path with the method the
// configuration prescribes for this run. NoAction lets the pipeline continue; any other method is
// reported and the run then blocks until the host is rebooted (the run context is canceled).
func (in *runInputs) handleReboot(ctx context.Context, optCtx *operations.Context) error {
	method := in.rebootMethod
	setRebootMethodDiscoveryCondition(optCtx, method)

	// Like the real operation, record the method in the state file before reporting it;
	// sequenceCountSource reports the resulting rebootSequenceCount on the next push.
	state, err := loadRebootState(optCtx.StateStore)
	if err != nil {
		return err
	}
	state.record(rebootRequest{BootID: optCtx.CurrentBootID, Method: method, At: time.Now().UTC()})
	if err := optCtx.StateStore.Save(rebootStateName, state); err != nil {
		return fmt.Errorf("save mock reboot state: %w", err)
	}
	if method == provisioningv1.RebootMethodNoAction {
		optCtx.Status.UpdateLocal(func(s *provisioningv1.AgentStatus) {
			s.RebootMethod = ptr.To(provisioningv1.RebootMethodNoAction)
		})
		return nil
	}
	optCtx.Status.UpdateLocal(func(s *provisioningv1.AgentStatus) {
		s.RebootMethod = ptr.To(method)
	})
	if err := optCtx.Status.UpdateRemote(true); err != nil {
		return err
	}
	if method == provisioningv1.RebootMethodSystemLevelReset && in.powerOff != nil {
		if err := in.delays.Wait(ctx, provisioningv1.DPURebooting, phasedelay.StepArmShutdown, 1); err != nil {
			return err
		}
		klog.InfoS("System Level Reset reported; shutting the Arm down and waiting for the host reboot")
		in.powerOff()
	} else {
		klog.InfoS("reboot method reported; waiting for the host reboot", "method", method)
	}
	<-ctx.Done()
	return ctx.Err()
}

const (
	// rebootStateName is the state file of the mock Handle Reboot.
	rebootStateName = "reboot"
	// maxRebootRequests caps rebootState.Requests like the real operation does.
	maxRebootRequests = 10
)

// rebootState is the mock's own reboot bookkeeping: the method reported on each boot, oldest
// first. The real operation keeps more, but the mock needs only the sequence count. Every mock run
// is a new boot.
type rebootState struct {
	Requests []rebootRequest `json:"requests,omitempty"`
}

type rebootRequest struct {
	BootID string                          `json:"bootID"`
	Method provisioningv1.RebootMethodType `json:"method"`
	At     time.Time                       `json:"at"`
}

// record sets the method of r.BootID, replacing an entry of the same boot and dropping the oldest
// entries beyond maxRebootRequests.
func (s *rebootState) record(r rebootRequest) {
	if n := len(s.Requests); n > 0 && s.Requests[n-1].BootID == r.BootID {
		s.Requests[n-1] = r
	} else {
		s.Requests = append(s.Requests, r)
	}
	if len(s.Requests) > maxRebootRequests {
		s.Requests = s.Requests[len(s.Requests)-maxRebootRequests:]
	}
}

// sequenceCount returns the number of trailing requests whose method is not NoAction.
func (s rebootState) sequenceCount() int32 {
	var count int32
	for i := len(s.Requests) - 1; i >= 0 && s.Requests[i].Method != provisioningv1.RebootMethodNoAction; i-- {
		count++
	}
	return count
}

// loadRebootState reads the mock reboot state; a missing file is an empty state.
func loadRebootState(store *statestore.Store) (rebootState, error) {
	var state rebootState
	if err := store.Load(rebootStateName, &state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return rebootState{}, fmt.Errorf("load mock reboot state: %w", err)
	}
	return state, nil
}

// sequenceCountSource reports agentStatus.rebootSequenceCount from the mock reboot state on every
// status push. Like the real agent it leaves the field unset until Handle Reboot recorded a method.
func sequenceCountSource(store *statestore.Store) statusmanager.Source {
	return func(s *provisioningv1.AgentStatus) error {
		state, err := loadRebootState(store)
		if err != nil {
			return err
		}
		if len(state.Requests) > 0 {
			s.RebootSequenceCount = ptr.To(state.sequenceCount())
		}
		return nil
	}
}

func setRebootMethodDiscoveryCondition(optCtx *operations.Context, method provisioningv1.RebootMethodType) {
	optCtx.Status.UpdateLocal(func(s *provisioningv1.AgentStatus) {
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type:               cutil.AgentCondRebootMethodDiscovery,
			Status:             metav1.ConditionTrue,
			Reason:             string(method),
			Message:            "mock-dpuagent: reboot method taken from agent.rebootMethod",
			LastTransitionTime: metav1.Now(),
		})
	})
}

const kubeadmSecretJoinKey = "join"

// startKubelet replays what a kubelet does when it starts: run kubeadm join (read the join Secret
// with the agent identity and obtain the node client certificate), register the Node, then keep
// the Lease and Node status heartbeat running for the rest of this run.
func (in *runInputs) startKubelet(ctx context.Context, optCtx *operations.Context) error {
	if in.joiner == nil {
		return fmt.Errorf("no node joiner configured")
	}
	joinCmd := ""
	secret := &corev1.Secret{}
	err := optCtx.Client.Get(ctx, client.ObjectKey{Namespace: optCtx.Options.KubeadmSecretNamespace, Name: optCtx.Options.KubeadmSecretName}, secret)
	switch {
	case err == nil:
		joinCmd = string(secret.Data[kubeadmSecretJoinKey])
		if joinCmd == "" {
			return fmt.Errorf("kubeadm secret %s/%s has no %q key", optCtx.Options.KubeadmSecretNamespace, optCtx.Options.KubeadmSecretName, kubeadmSecretJoinKey)
		}
	case apierrors.IsNotFound(err) || apierrors.IsForbidden(err):
		// The controller deletes the join Secret after Cluster Config; a rebooted node keeps using
		// the certificate it already holds, exactly like a real kubelet.
		klog.InfoS("kubeadm join secret not readable, reusing existing node credentials", "err", err.Error())
	default:
		return fmt.Errorf("get kubeadm secret: %w", err)
	}
	if err := in.joiner.EnsureCredentials(ctx, joinCmd); err != nil {
		return err
	}
	version, err := in.joiner.ServerVersion()
	if err != nil {
		return fmt.Errorf("get DPU cluster version: %w", err)
	}
	if err := in.joiner.RegisterNode(ctx, version); err != nil {
		return err
	}
	optCtx.Status.UpdateLocal(func(s *provisioningv1.AgentStatus) {
		s.KubeletVersion = &version
	})
	go in.joiner.RunHeartbeat(ctx, version)
	return nil
}

// releaseHostOSInit mirrors hostosinit.ReleaseHostOSInit without mlxreg: the previous outcome is
// cleared, then a flavor without DELAY_HOST_OS_INIT user mode records Skipped and one with it
// records Succeeded, which is what Service Readiness waits for.
func releaseHostOSInit(ctx context.Context, optCtx *operations.Context) error {
	optCtx.Status.UpdateLocal(func(s *provisioningv1.AgentStatus) {
		s.HostOSInit = nil
	})
	if err := optCtx.Status.UpdateRemote(true); err != nil {
		return err
	}
	if !nvconfigutil.FlavorRequestsHostOSInitHold(optCtx.DPUFlavor.Spec.NVConfig) {
		reason, message := "ReleaseNotRequired", "DELAY_HOST_OS_INIT is not set to ENABLE_USER (0x3) in flavor nvconfig"
		optCtx.Status.UpdateLocal(func(s *provisioningv1.AgentStatus) {
			s.HostOSInit = &provisioningv1.HostOSInitStatus{
				Skipped: &provisioningv1.HostOSInitSkipped{Reason: &reason, Message: &message},
			}
			hostutil.NewCondition("ReleaseHostOSInit").Success(message).Set(&s.Conditions)
		})
		return optCtx.Status.UpdateRemote(true)
	}
	gate := optCtx.DPUFlavor.ReleaseGate()
	optCtx.Status.UpdateLocal(func(s *provisioningv1.AgentStatus) {
		s.HostOSInit = &provisioningv1.HostOSInitStatus{
			Succeeded: &provisioningv1.HostOSInitSucceeded{Gate: gate},
		}
		hostutil.NewCondition("ReleaseHostOSInit").Success("").Set(&s.Conditions)
	})
	return optCtx.Status.UpdateRemote(true)
}
