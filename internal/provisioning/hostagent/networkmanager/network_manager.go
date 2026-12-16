//go:build linux

/*
Copyright 2025 NVIDIA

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

package networkmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	hostagenttypes "github.com/nvidia/doca-platform/internal/provisioning/hostagent/service/types"
	hostutil "github.com/nvidia/doca-platform/internal/provisioning/hostagent/util"
	"github.com/nvidia/doca-platform/internal/provisioning/hostagent/util/netconfig"
	"github.com/nvidia/doca-platform/internal/utils"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	NumofVFDefaultValue = cutil.DefaultNumOfVFs
	condition           = string(provisioningv1.DPUCondHostNetworkReady)
)

type Interface interface {
	// Start starts the network manager
	Start() error
	// GetDevice returns the PCI device by serial number
	GetDevice(serialNumber string) (hostutil.Device, bool)
	// AddNetworkRequest adds a network request for a DPU.
	// If vfCount is non-nil it overrides the value derived from the DPUFlavor.
	AddNetworkRequest(dpu *provisioningv1.DPU, vfCount *int) error
	// RebindHostDriver unbinds and rebinds mlx5 on the DPU PFs.
	RebindHostDriver(ctx context.Context, dpu *provisioningv1.DPU) error
}

type NetworkManager struct {
	sync.RWMutex
	client.Client
	initialized bool
	// devicesBySN is a map of DPU serial number to its PCI device
	devicesBySN map[string]hostutil.Device
	// reqs is a map of DPU CR UID to its network request
	reqs map[string]NetworkRequest
	// rebinding tracks DPU UIDs undergoing host driver rebind to avoid racing host-network ops.
	// At most one rebind may be in flight per UID; a second request is rejected until the first completes.
	rebinding map[string]struct{}
	// rebindHostDriverPF performs the driver rebind for one PF.
	rebindHostDriverPF func(context.Context, string, int) error
	// applyHostNVConfig applies host PF NVConfig settings via mlxconfig.
	applyHostNVConfig func(string, []hostutil.PortConfig) (bool, error)
	// netBackend is the network configuration backend (NetworkManager or systemd-networkd)
	netBackend netconfig.Backend
}

type networkOperation struct {
	name string
	f    func(nr NetworkRequest) error
}

func NewNetworkManager(client client.Client) *NetworkManager {
	return &NetworkManager{
		Client:             client,
		devicesBySN:        make(map[string]hostutil.Device),
		reqs:               make(map[string]NetworkRequest),
		rebinding:          make(map[string]struct{}),
		rebindHostDriverPF: rebindHostDriverPF,
		applyHostNVConfig:  hostutil.ApplyHostNVConfig,
	}
}

func (nm *NetworkManager) Start() error {
	nm.Lock()
	defer nm.Unlock()

	backend, err := netconfig.DetectBackend()
	if err != nil {
		return fmt.Errorf("failed to detect network configuration backend: %w", err)
	}
	nm.netBackend = backend
	klog.Infof("Using network configuration backend: %s", backend.Name())

	if err := nm.netBackend.EnsureVFsUnmanaged(); err != nil {
		return fmt.Errorf("failed to ensure VFs are unmanaged by network backend: %w", err)
	}

	devices, err := hostutil.DiscoverDPUs(hostutil.SysFSRoot)
	if err != nil {
		return fmt.Errorf("failed to discovery DPUs: %w", err)
	}
	for _, dev := range devices {
		nm.devicesBySN[dev.SerialNumber] = dev
	}

	if err := nm.loadNetworkRequest(); err != nil {
		return err
	}

	nm.initialized = true

	go func() {
		_ = wait.PollUntilContextCancel(context.TODO(), 30*time.Second, true, func(ctx context.Context) (bool, error) {
			klog.V(3).Info("Processing network requests")
			nm.run()
			return false, nil
		})
	}()
	klog.Info("NetworkManager started")
	return nil
}

func (nm *NetworkManager) GetDevice(serialNumber string) (hostutil.Device, bool) {
	nm.RLock()
	defer nm.RUnlock()
	dev, ok := nm.devicesBySN[serialNumber]
	return dev, ok
}

func (nm *NetworkManager) loadNetworkRequest() error {
	dirEntries, err := os.ReadDir(NetworkRequestDir)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("failed to read network request directory: %w", err)
		}
		return os.MkdirAll(NetworkRequestDir, 0755)
	}

	for _, entry := range dirEntries {
		if entry.IsDir() {
			continue
		}
		filePath := filepath.Join(NetworkRequestDir, entry.Name())
		data, err := os.ReadFile(filePath)
		if err != nil {
			klog.Errorf("failed to read network request file %s: %v", filePath, err)
			continue
		}
		var nr NetworkRequest
		if err := json.Unmarshal(data, &nr); err != nil {
			klog.Errorf("failed to unmarshal network request file %s: %v", filePath, err)
			continue
		}
		klog.Infof("Loaded network request: %+v", nr)
		nm.reqs[nr.UID] = nr
	}
	return nil
}

func (nm *NetworkManager) run() {
	nm.Lock()
	defer nm.Unlock()

	for uid, nr := range nm.reqs {
		if err := nm.processNetworkRequest(nr); err != nil {
			klog.Errorf("failed to process network request, nr: %+v, err: %v", nm.reqs[uid], err)
		}
	}
}

func (nm *NetworkManager) processNetworkRequest(nr NetworkRequest) error {
	if _, rebinding := nm.rebinding[nr.UID]; rebinding {
		klog.V(3).Infof("Skipping network request for DPU %s/%s while host driver rebind is in progress", nr.DPUNamespace, nr.DpuName)
		return nil
	}

	nn := types.NamespacedName{Namespace: nr.DPUNamespace, Name: nr.DpuName}
	dpu := &provisioningv1.DPU{}
	err := nm.Get(context.TODO(), nn, dpu)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get DPU: %w", err)
	}
	if apierrors.IsNotFound(err) || dpu.UID != types.UID(nr.UID) {
		return nm.cleanupDeletedDPU(nr)
	}
	if dpu.Status.Phase == provisioningv1.DPURebooting {
		klog.V(3).Infof("Skipping network request for DPU %s/%s while rebooting", nr.DPUNamespace, nr.DpuName)
		return nil
	}
	cpy := dpu.DeepCopy()

	if err := nm.refreshOOBBridgeName(); err != nil {
		hostutil.NewCondition(condition).Failure(err, "FailedToRefreshOOBBridgeName").Set(&cpy.Status.Conditions)
		if updateErr := nm.Status().Update(context.TODO(), cpy); updateErr != nil {
			return fmt.Errorf("failed to update DPU status: %w, OOB bridge refresh err: %w", updateErr, err)
		}
		return fmt.Errorf("failed to refresh OOB bridge name: %w", err)
	}

	// Refresh ControlPlaneMTU from DPFOperatorConfig on every tick.
	mtu, err := nm.getControlPlaneMTU()
	if err != nil {
		hostutil.NewCondition(condition).Failure(err, "FailedToRefreshControlPlaneMTU").Set(&cpy.Status.Conditions)
		if updateErr := nm.Status().Update(context.TODO(), cpy); updateErr != nil {
			return fmt.Errorf("failed to update DPU status: %w, MTU refresh err: %w", updateErr, err)
		}
		return fmt.Errorf("failed to get control plane MTU: %w", err)
	}
	if nr.ControlPlaneMTU != mtu {
		klog.Infof("ControlPlaneMTU changed for DPU %s/%s: %d -> %d", nr.DPUNamespace, nr.DpuName, nr.ControlPlaneMTU, mtu)
		nr.ControlPlaneMTU = mtu
		if err := writeNetworkRequestFile(&nr); err != nil {
			hostutil.NewCondition(condition).Failure(err, "FailedToUpdateNetworkRequestFile").Set(&cpy.Status.Conditions)
			if updateErr := nm.Status().Update(context.TODO(), cpy); updateErr != nil {
				return fmt.Errorf("failed to update DPU status: %w, write err: %w", updateErr, err)
			}
			return fmt.Errorf("failed to update network request file with new MTU: %w", err)
		}
		nm.reqs[nr.UID] = nr
	}

	if err := nm.syncHostNVConfig(dpu, &nr); err != nil {
		return err
	}

	operations := []networkOperation{
		{
			name: "EnsureDriverBoundP0",
			f: func(nr NetworkRequest) error {
				return hostutil.NewPCIHelper(nr.PCIAddress).PF(0).BindDriver("mlx5_core")
			},
		},
		{
			name: "EnsureDriverBoundP1",
			f: func(nr NetworkRequest) error {
				pf := hostutil.NewPCIHelper(nr.PCIAddress).PF(1)
				isDPU, err := pf.IsDPU()
				if err != nil {
					if os.IsNotExist(err) {
						return nil
					}
					return fmt.Errorf("failed to check if device is DPU: %w", err)
				} else if !isDPU {
					return nil
				}
				return pf.BindDriver("mlx5_core")
			},
		},
		{
			name: "ConfigureHostNVConfig",
			f: func(nr NetworkRequest) error {
				if nm.applyHostNVConfig == nil || !shouldApplyHostNVConfig(dpu.Status.Phase) {
					return nil
				}
				_, err := nm.applyHostNVConfig(nr.PCIAddress, nr.PortConfigs)
				return err
			},
		},
		{
			name: "CreateP0VF",
			f: func(nr NetworkRequest) error {
				return hostutil.NewPCIHelper(nr.PCIAddress).PF(0).SetNumOfVFs(nr.NumOfVFs)
			},
		},
		{
			name: "CreateP1VF",
			f: func(nr NetworkRequest) error {
				isDPU, err := hostutil.NewPCIHelper(nr.PCIAddress).PF(1).IsDPU()
				if err != nil {
					if os.IsNotExist(err) {
						return nil
					}
					return fmt.Errorf("failed to check if device is DPU: %w", err)
				} else if !isDPU {
					return nil
				}
				return hostutil.NewPCIHelper(nr.PCIAddress).PF(1).SetNumOfVFs(nr.NumOfVFs)
			},
		},
		{
			name: "AddVFToBridge",
			f: func(nr NetworkRequest) error {
				vfName, err := hostutil.NewPCIHelper(nr.PCIAddress).PF(0).VF(0).InterfaceName()
				if err != nil {
					return fmt.Errorf("failed to get VF name: %w", err)
				}
				nr.VFName = vfName
				if err := writeNetworkRequestFile(&nr); err != nil {
					return fmt.Errorf("failed to update vf name in network request file: %w", err)
				}
				nm.reqs[nr.UID] = nr
				return hostutil.AddVFToBridge(nr.VFName, hostutil.OOBBridge.GetBridgeName())
			},
		},
		{
			name: "ConfigureNetwork",
			f: func(nr NetworkRequest) error {
				return netconfig.ConfigureNetwork(nm.netBackend, nr.PCIAddress, nr.PortConfigs, nr.ControlPlaneMTU)
			},
		},
	}
	for _, op := range operations {
		klog.V(3).Infof("Setting up host network. operation: %s", op.name)
		if err := op.f(nr); err != nil {
			klog.Errorf("failed to setup host network, network request: %+v, operation: %s, err: %v", nr, op.name, err)
			reason := operationFailureReason(op.name, err)
			hostutil.NewCondition(condition).Failure(err, reason).Set(&cpy.Status.Conditions)
			if updateErr := nm.Status().Update(context.TODO(), cpy); updateErr != nil {
				return fmt.Errorf("failed to update DPU status: %w, operation err: %w", updateErr, err)
			}
			return fmt.Errorf("failed to execute operation %s: %w", op.name, err)
		}
	}
	hostutil.NewCondition(condition).Success("").Set(&cpy.Status.Conditions)
	if updateErr := nm.Status().Update(context.TODO(), cpy); updateErr != nil {
		return fmt.Errorf("failed to update DPU status: %w", updateErr)
	}
	return nil
}

func (nm *NetworkManager) RebindHostDriver(ctx context.Context, dpu *provisioningv1.DPU) error {
	if dpu == nil {
		return fmt.Errorf("DPU is nil")
	}

	nm.Lock()
	if !nm.initialized {
		nm.Unlock()
		return fmt.Errorf("network manager is not initialized")
	}
	dev, ok := nm.devicesBySN[dpu.Spec.SerialNumber]
	if !ok {
		nm.Unlock()
		return fmt.Errorf("PCI address of device %s not found", dpu.Spec.SerialNumber)
	}
	uid := string(dpu.UID)
	if _, inProgress := nm.rebinding[uid]; inProgress {
		nm.Unlock()
		return fmt.Errorf("%w for DPU %s/%s", hostagenttypes.ErrRebindInProgress, dpu.Namespace, dpu.Name)
	}
	nm.rebinding[uid] = struct{}{}
	nm.Unlock()
	defer func() {
		nm.Lock()
		delete(nm.rebinding, uid)
		nm.Unlock()
	}()

	klog.Infof("Rebinding host driver %s for DPU %s/%s at PCI %s", hostutil.MLX5CoreDriver, dpu.Namespace, dpu.Name, dev.Address)
	for pf := 0; pf < dev.NumOfPFs; pf++ {
		if err := nm.rebindHostDriverPF(ctx, dev.Address, pf); err != nil {
			return err
		}
	}
	klog.Infof("Host driver rebind succeeded for DPU %s/%s", dpu.Namespace, dpu.Name)
	return nil
}

func rebindHostDriverPF(ctx context.Context, address string, pf int) error {
	pfHelper := hostutil.NewPCIHelper(address).PF(pf)
	isDPU, err := pfHelper.IsDPU()
	if err != nil {
		return fmt.Errorf("check PF%d (%s) is DPU: %w", pf, pfHelper.Path(), err)
	}
	if !isDPU {
		return fmt.Errorf("PF%d (%s) is not a DPU device", pf, pfHelper.Path())
	}
	if err := pfHelper.RebindDriver(ctx, hostutil.MLX5CoreDriver); err != nil {
		return fmt.Errorf("rebind PF%d (%s): %w", pf, pfHelper.Path(), err)
	}
	return nil
}

func (nm *NetworkManager) AddNetworkRequest(dpu *provisioningv1.DPU, vfCount *int) error {
	nm.Lock()
	defer nm.Unlock()
	if !nm.initialized {
		return fmt.Errorf("network manager is not initialized")
	} else if dpu == nil {
		return fmt.Errorf("DPU is nil")
	}
	if vfCount != nil && *vfCount < 0 {
		return fmt.Errorf("vfCount must be >= 0")
	}

	if existing, ok := nm.reqs[string(dpu.UID)]; ok {
		if vfCount == nil {
			n, err := nm.getNumOfVFs(dpu)
			if err != nil {
				return fmt.Errorf("failed to get number of VFs: %w", err)
			}
			vfCount = &n
		}
		if *vfCount != 0 && existing.NumOfVFs != *vfCount {
			existing.NumOfVFs = *vfCount
			if err := writeNetworkRequestFile(&existing); err != nil {
				return fmt.Errorf("failed to update network request file: %w", err)
			}
			nm.reqs[existing.UID] = existing
			klog.Infof("Updated VF count to %d for DPU %s/%s", *vfCount, existing.DPUNamespace, existing.DpuName)
		}
		return nil
	}

	nr := &NetworkRequest{
		SerialNumber: dpu.Spec.SerialNumber,
	}
	nr.SetDPUObjectMeta(*dpu)

	// use the PCI address collected locally, so that it's not affected by PCI address changes
	dev, ok := nm.devicesBySN[nr.SerialNumber]
	if !ok {
		return fmt.Errorf("PCI address of device %s not found", nr.SerialNumber)
	}
	nr.PCIAddress = dev.Address

	var numOfVFs int
	if vfCount != nil && *vfCount > 0 {
		numOfVFs = *vfCount
	} else {
		var err error
		numOfVFs, err = nm.getNumOfVFs(dpu)
		if err != nil {
			return fmt.Errorf("failed to get number of VFs: %w", err)
		}
	}
	nr.NumOfVFs = numOfVFs

	controlPlaneMTU, err := nm.getControlPlaneMTU()
	if err != nil {
		return fmt.Errorf("failed to get control plane MTU: %w", err)
	}
	nr.ControlPlaneMTU = controlPlaneMTU

	if err := nm.refreshOOBBridgeName(); err != nil {
		return fmt.Errorf("failed to refresh OOB bridge name: %w", err)
	}

	// Get PF network configuration for all ports
	portConfigs, err := nm.getPFNetworkConfig(dpu, dev.Address)
	if err != nil {
		return fmt.Errorf("failed to get PF network configuration: %w", err)
	}
	nr.PortConfigs = portConfigs

	if err := writeNetworkRequestFile(nr); err != nil {
		return fmt.Errorf("failed to write network request file: %w", err)
	}
	nm.reqs[nr.UID] = *nr
	return nil
}

func (nm *NetworkManager) getNumOfVFs(dpu *provisioningv1.DPU) (int, error) {
	flavor := &provisioningv1.DPUFlavor{}
	if err := nm.Get(context.TODO(), types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUFlavor}, flavor); err != nil {
		return -1, fmt.Errorf("failed to get DPU flavor: %w", err)
	}
	if n, ok := cutil.ExtractNVConfigIntParam(flavor.Spec.NVConfig, "NUM_OF_VFS"); ok {
		return n, nil
	}
	return NumofVFDefaultValue, nil
}

func (nm *NetworkManager) getControlPlaneMTU() (int, error) {
	dpfOperatorConfigList := operatorv1.DPFOperatorConfigList{}
	if err := nm.List(context.TODO(), &dpfOperatorConfigList); err != nil {
		return -1, fmt.Errorf("list DPFOperatorConfigs: %w", err)
	}
	if len(dpfOperatorConfigList.Items) == 0 || len(dpfOperatorConfigList.Items) > 1 {
		return -1, fmt.Errorf("exactly one DPFOperatorConfig necessary")
	}
	if dpfOperatorConfigList.Items[0].Spec.Networking == nil {
		return -1, fmt.Errorf("DPFOperatorConfig networking section is missing")
	}
	if dpfOperatorConfigList.Items[0].Spec.Networking.ControlPlaneMTU != nil {
		return *dpfOperatorConfigList.Items[0].Spec.Networking.ControlPlaneMTU, nil
	}
	return 1500, nil
}

func (nm *NetworkManager) refreshOOBBridgeName() error {
	bridgeName, err := utils.GetOOBBridgeName(context.Background(), nm.Client)
	if err != nil {
		return err
	}
	hostutil.OOBBridge.SetBridgeName(bridgeName)
	return nil
}

func (nm *NetworkManager) getPFNetworkConfig(dpu *provisioningv1.DPU, pciAddress string) ([]hostutil.PortConfig, error) {
	// Get desired configuration from DPUFlavor for all ports
	desiredConfigs, err := nm.getDesiredPFConfig(dpu)
	if err != nil {
		return nil, fmt.Errorf("failed to get desired PF config from DPUFlavor: %w", err)
	}

	if len(desiredConfigs) == 0 {
		return nil, nil // No configuration to apply
	}

	// Only read current config if we need to configure something
	pciHelper := hostutil.NewPCIHelper(pciAddress)
	portConfigs := make([]hostutil.PortConfig, 0, len(desiredConfigs))

	for _, desiredConfig := range desiredConfigs {
		portNumber := desiredConfig.PortNumber
		pf := pciHelper.PF(int(portNumber))
		_, err := pf.InterfaceName()
		if err != nil {
			return nil, fmt.Errorf("PF%d interface not available but configuration requested: %v", portNumber, err)
		}

		portConfig := hostutil.PortConfig{
			PortNumber: portNumber,
		}

		if desiredConfig.MTU != nil {
			portConfig.MTU = desiredConfig.MTU
		}
		if desiredConfig.DHCP != nil {
			portConfig.DHCP = desiredConfig.DHCP
		}
		if desiredConfig.NVConfig != nil {
			portConfig.NVConfig = desiredConfig.NVConfig
		}

		portConfigs = append(portConfigs, portConfig)
	}

	return portConfigs, nil
}

func (nm *NetworkManager) getDesiredPFConfig(dpu *provisioningv1.DPU) ([]hostutil.PortConfig, error) {
	flavor := &provisioningv1.DPUFlavor{}
	if err := nm.Get(context.TODO(), types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUFlavor}, flavor); err != nil {
		return nil, fmt.Errorf("failed to get DPU flavor: %w", err)
	}

	portConfigs := make([]hostutil.PortConfig, 0, len(flavor.Spec.HostNetworkInterfaceConfigs))

	// Validate and collect port configurations
	for _, config := range flavor.Spec.HostNetworkInterfaceConfigs {
		portNumber := config.PortNumber

		portConfig := hostutil.PortConfig{
			PortNumber: portNumber,
			MTU:        config.MTU,
			DHCP:       config.DHCP,
			NVConfig:   config.NVConfig,
		}

		portConfigs = append(portConfigs, portConfig)
	}

	return portConfigs, nil
}

// cleanupDeletedDPU removes the VF, netplan entry, and persisted network request for a DPU that no longer exists.
func (nm *NetworkManager) cleanupDeletedDPU(nr NetworkRequest) error {
	klog.Infof("DPU %s/%s(UID: %s) not found, removing VF and network request for DPU ", nr.DPUNamespace, nr.DpuName, nr.UID)
	if err := hostutil.RemoveVFFromBridge(nr.VFName); err != nil {
		return fmt.Errorf("failed to remove VF: %w", err)
	}
	// Keep the request until the netplan file no longer lists the VF, so a failure is retried on the next tick.
	if err := nm.refreshOOBBridgeName(); err != nil {
		return fmt.Errorf("failed to refresh OOB bridge name: %w", err)
	}
	if err := hostutil.RefreshBridgeMembersConfig(hostutil.OOBBridge.GetBridgeName()); err != nil {
		return fmt.Errorf("failed to refresh bridge members in netplan file: %w", err)
	}
	if err := os.Remove(filepath.Join(NetworkRequestDir, nr.UID)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove network request file: %w", err)
	}
	delete(nm.reqs, nr.UID)
	klog.Infof("removed VF and network request for DPU %s/%s(UID: %s)", nr.DPUNamespace, nr.DpuName, nr.UID)
	return nil
}

// syncHostNVConfig refreshes host NVConfig on nr from the DPU's flavor and persists nr if anything changed.
func (nm *NetworkManager) syncHostNVConfig(dpu *provisioningv1.DPU, nr *NetworkRequest) error {
	nvConfigChanged, err := nm.refreshHostNVConfig(dpu, nr)
	if err != nil {
		return fmt.Errorf("failed to refresh host NVConfig: %w", err)
	}
	if nvConfigChanged {
		if err := writeNetworkRequestFile(nr); err != nil {
			return fmt.Errorf("failed to update network request file with host NVConfig: %w", err)
		}
		nm.reqs[nr.UID] = *nr
	}
	return nil
}

// refreshHostNVConfig copies the host NVConfig currently declared in the DPU's flavor into the port configs of nr.
// It reports whether nr changed. Only NVConfig is refreshed; MTU and DHCP keep their saved values.
func (nm *NetworkManager) refreshHostNVConfig(dpu *provisioningv1.DPU, nr *NetworkRequest) (bool, error) {
	desired, err := nm.getDesiredPFConfig(dpu)
	if err != nil {
		return false, fmt.Errorf("failed to get desired PF config from DPUFlavor: %w", err)
	}
	desiredByPort := make(map[int32]*provisioningv1.NVConfig, len(desired))
	for i := range desired {
		desiredByPort[desired[i].PortNumber] = desired[i].NVConfig
	}

	changed := false
	for i := range nr.PortConfigs {
		want := desiredByPort[nr.PortConfigs[i].PortNumber]
		if !reflect.DeepEqual(nr.PortConfigs[i].NVConfig, want) {
			nr.PortConfigs[i].NVConfig = want
			changed = true
		}
	}
	return changed, nil
}

// shouldApplyHostNVConfig reports whether host PF NVConfig may be written for a DPU in the given phase.
// The phase is also reached by Ready DPUs during an in-place reconfig round (host-trusted), so this gate
// does not by itself keep running DPUs untouched; it only limits writes to the host network configuration phase.
func shouldApplyHostNVConfig(phase provisioningv1.DPUPhase) bool {
	return phase == provisioningv1.DPUHostNetworkConfiguration
}

// operationFailureReason maps typed host-network errors to specific DPU condition reasons.
func operationFailureReason(opName string, err error) string {
	var powerCycleErr *hostutil.HostPowerCycleRequiredError
	if errors.As(err, &powerCycleErr) {
		return cutil.ReasonHostPowerCycleRequired
	}
	var vfLimitErr *hostutil.HostPFVFLimitNotConfiguredError
	if errors.As(err, &vfLimitErr) {
		return cutil.ReasonHostPFVFLimitNotConfigured
	}
	var unsupportedParamErr *hostutil.HostNVConfigUnsupportedParamError
	if errors.As(err, &unsupportedParamErr) {
		return cutil.ReasonHostNVConfigUnsupportedParam
	}
	return fmt.Sprintf("FailedTo%s", opName)
}
