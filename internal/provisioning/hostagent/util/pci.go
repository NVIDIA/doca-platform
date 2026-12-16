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

package util

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
)

// Mutable paths for sysfs directories - can be overridden in tests for mocking
const (
	// SysFSRoot is the path to the sysfs directory.
	SysFSRoot = "/sys"

	// sysPCIDevicesDir is the relative path to the PCI devices directory in sysfs.
	sysPCIDevicesDir = "bus/pci/devices"

	// sysClassNetDir is the relative path to the network class directory in sysfs.
	sysClassNetDir = "class/net"
)

// knownDPUDeviceID maps PCI device IDs to known DPU types.
// This should be treated as immutable - do not modify at runtime.
var knownDPUDeviceID = map[string]struct{}{
	DeviceIDBlueField3: {}, // BlueField-3
	DeviceIDBlueField2: {}, // BlueField-2
	DeviceIDBlueField4: {}, // BlueField-4 N/S NIC
}

const (
	DeviceIDBlueField2 = "0xa2d6"
	DeviceIDBlueField3 = "0xa2dc"
	DeviceIDBlueField4 = "0xa2df"

	MLX5CoreDriver = "mlx5_core"

	defaultDriverRebindPollInterval = 4 * time.Second
)

type PCIHelper struct {
	// sysFSRoot is the path to the sysfs directory.
	sysFSRoot string
	// pciAddress is the PCI address of the device with optional function number,
	// e.g. "0000:4d:00.0" or "0000:4d:00".
	pciAddress string
	// pfIndex is the index of the PF, e.g. 0 for PF0, 1 for PF1, etc. If pfIndex is not set,
	// the helper use the function number in PCIAddress to determine the PF.
	pfIndex *int
	// vfIndex is the index of the VF, e.g. 0 for VF0, 1 for VF1, etc.
	vfIndex *int
}

func NewPCIHelper(pciAddress string) *PCIHelper {
	// PCI address in vf-config is in the format of "0000-4d-00", convert it to "0000:4d:00"
	pciAddress = strings.ReplaceAll(pciAddress, "-", ":")
	parts := strings.Split(pciAddress, ":")
	if len(parts) == 2 {
		pciAddress = "0000:" + pciAddress
	}
	h := &PCIHelper{
		sysFSRoot:  SysFSRoot,
		pciAddress: pciAddress,
	}
	return h
}

func (h *PCIHelper) SetSysFS(newPath string) *PCIHelper {
	h.sysFSRoot = newPath
	return h
}

func (h *PCIHelper) PF(pf int) *PCIHelper {
	h.pfIndex = &pf
	return h
}

func (h *PCIHelper) VF(vf int) *PCIHelper {
	h.vfIndex = &vf
	return h
}

// Path returns the full path to the PCI device.
func (h *PCIHelper) Path() string {
	parts := strings.Split(h.pciAddress, ".")
	base := parts[0]
	suffix := "0"
	if len(parts) == 2 {
		suffix = parts[1]
	}
	if h.pfIndex != nil {
		suffix = fmt.Sprintf("%d", *h.pfIndex)
	}
	p := filepath.Join(h.sysFSRoot, sysPCIDevicesDir, fmt.Sprintf("%s.%s", base, suffix))
	if h.vfIndex != nil {
		p = filepath.Join(p, fmt.Sprintf("virtfn%d", *h.vfIndex))
	}
	return p
}

func normalizePCIID(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" || strings.HasPrefix(id, "0x") {
		return id
	}
	return "0x" + id
}

// DeviceID returns the normalized PCI device ID from sysfs.
func (h *PCIHelper) DeviceID() (string, error) {
	deviceID, err := os.ReadFile(filepath.Join(h.Path(), "device"))
	if err != nil {
		return "", err
	}
	return normalizePCIID(string(deviceID)), nil
}

// IsDPU checks if the device is a DPU.
func (h *PCIHelper) IsDPU() (bool, error) {
	deviceID, err := h.DeviceID()
	if err != nil {
		return false, err
	}
	_, ok := knownDPUDeviceID[deviceID]
	return ok, nil
}

// errWriteSriovNumVFs formats a failed sriov_numvfs write by probing PF sysfs:
//  1. netMissing — host net/ is absent (mlx5 not exposing a netdev).
//  2. sriovStatOK — sriov_numvfs still exists (stat succeeded earlier in SetNumOfVFs).
//
// Together with write ENOENT, that pattern indicates mlx5_core is in error or unloading
// while SR-IOV sysfs nodes remain — not a missing PCI path.
func (h *PCIHelper) errWriteSriovNumVFs(writeErr error) error {
	_, netErr := os.Stat(filepath.Join(h.Path(), "net"))
	netMissing := os.IsNotExist(netErr)
	_, sriovErr := os.Stat(filepath.Join(h.Path(), "sriov_numvfs"))
	sriovStatOK := sriovErr == nil

	if netMissing && sriovStatOK && os.IsNotExist(writeErr) {
		return fmt.Errorf(
			"cannot set sriov_numvfs on PF %s: write failed (%w) but sysfs node exists; "+
				"host net/ is also missing — mlx5_core is likely in error state or unloading "+
				"(dmesg: poll_health Fatal error / Driver is in error state). "+
				"Host recovery: mlx5_core driver should be reloaded",
			h.Path(), writeErr,
		)
	}
	return fmt.Errorf("cannot set sriov_numvfs on PF %s: %w", h.Path(), writeErr)
}

// InterfaceName returns the name of the network interface of the device.
func (h *PCIHelper) InterfaceName() (string, error) {
	p := filepath.Join(h.Path(), "net")
	entries, err := os.ReadDir(p)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "", fmt.Errorf("no network interface found in %s", p)
	}
	return entries[0].Name(), nil
}

func (h *PCIHelper) SerialNumber() (string, error) {
	vpdData, err := os.ReadFile(filepath.Join(h.Path(), "vpd"))
	if err != nil {
		return "", err
	}
	return parseVPDSerialNumber(vpdData), nil
}

// queryHostPFVFLimit queries host PF VF limit parameters via mlxconfig. Overridden in unit tests.
var queryHostPFVFLimit = QueryHostPFVFLimit

func (h *PCIHelper) SetNumOfVFs(num int) error {
	numvfsPath := filepath.Join(h.Path(), "sriov_numvfs")
	if _, err := os.Stat(numvfsPath); err != nil {
		if os.IsNotExist(err) {
			// Diagnose why sriov_numvfs is missing: only report unset VF limits when SRIOV_EN is enabled.
			if sriovEnabled, valid, pfNumOfVF, qErr := queryHostPFVFLimit(filepath.Base(h.Path())); qErr != nil {
				klog.Warningf("Failed to query host PF %s VF limit via mlxconfig: %v", filepath.Base(h.Path()), qErr)
			} else if sriovEnabled {
				var unset []string
				if !valid {
					unset = append(unset, "PF_NUM_OF_VF_VALID")
				}
				if pfNumOfVF == 0 {
					unset = append(unset, "PF_NUM_OF_VF")
				}
				if len(unset) > 0 {
					return &HostPFVFLimitNotConfiguredError{
						PFPath:      h.Path(),
						UnsetParams: unset,
					}
				}
			}
			return fmt.Errorf(
				"cannot configure SR-IOV on PF %s: sriov_numvfs sysfs missing (%w); "+
					"verify PCI address, mlxconfig SRIOV_EN=1 and host reboot",
				h.Path(), err,
			)
		}
		return fmt.Errorf("failed to stat sriov_numvfs path: %w", err)
	}
	if err := os.WriteFile(numvfsPath, []byte(fmt.Sprintf("%d", num)), 0644); err != nil {
		return h.errWriteSriovNumVFs(err)
	}
	return nil
}

// BoundDriver returns the name of the driver currently bound to the device,
// or empty string if no driver is bound.
func (h *PCIHelper) BoundDriver() (string, error) {
	target, err := os.Readlink(filepath.Join(h.Path(), "driver"))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("failed to read driver symlink: %w", err)
	}
	return filepath.Base(target), nil
}

// BindDriver writes the device's BDF to /sys/bus/pci/drivers/<driverName>/bind,
// causing the kernel to attempt to bind the named driver to the device.
// No-op if the named driver is already bound. Returns an error if a *different*
// driver is bound — silently overriding could disrupt setups that intentionally
// bound the device to another driver (e.g. vfio-pci for passthrough).
// May block while the kernel runs the driver's probe routine; if the device's
// firmware is in pre-init, the bind can return -ETIMEDOUT after the kernel's
// wait_fw_init timeout.
func (h *PCIHelper) BindDriver(driverName string) error {
	boundDriver, err := h.BoundDriver()
	if err != nil {
		return err
	}
	if boundDriver == driverName {
		return nil
	}
	bdf := filepath.Base(h.Path())
	if boundDriver != "" {
		return fmt.Errorf("device %s is bound to driver %q, expected %q", bdf, boundDriver, driverName)
	}
	bindPath := filepath.Join(h.sysFSRoot, "bus/pci/drivers", driverName, "bind")
	if err := os.WriteFile(bindPath, []byte(bdf), 0644); err != nil {
		return fmt.Errorf("failed to bind %s to %s: %w", bdf, driverName, err)
	}
	return nil
}

// UnbindDriver removes the current driver binding for this PCI device.
func (h *PCIHelper) UnbindDriver() error {
	boundDriver, err := h.BoundDriver()
	if err != nil {
		return err
	}
	if boundDriver == "" {
		return nil
	}
	bdf := filepath.Base(h.Path())
	unbindPath := filepath.Join(h.sysFSRoot, "bus/pci/drivers", boundDriver, "unbind")
	if err := os.WriteFile(unbindPath, []byte(bdf), 0644); err != nil {
		return fmt.Errorf("failed to unbind %s from %s: %w", bdf, boundDriver, err)
	}
	return nil
}

func (h *PCIHelper) waitForNetdev(ctx context.Context, driverName string) error {
	deadlineCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		deadlineCtx, cancel = context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
	}
	return wait.PollUntilContextCancel(deadlineCtx, defaultDriverRebindPollInterval, true, func(pollCtx context.Context) (bool, error) {
		bound, err := h.BoundDriver()
		if err != nil {
			return false, err
		}
		if bound != driverName {
			return false, nil
		}
		_, err = h.InterfaceName()
		return err == nil, nil
	})
}

// RebindDriver unbinds and rebinds a PF to driverName, then waits until a netdev appears.
// Callers should pass a ctx with a deadline; if none is set, waitForNetdev falls back to a
// 2-minute timeout so a missing netdev cannot poll forever.
func (h *PCIHelper) RebindDriver(ctx context.Context, driverName string) error {
	bound, err := h.BoundDriver()
	if err != nil {
		return err
	}
	if bound != "" {
		if err := h.UnbindDriver(); err != nil {
			return fmt.Errorf("unbind before rebind on %s: %w", h.Path(), err)
		}
	}

	if err := h.BindDriver(driverName); err != nil {
		return err
	}

	if err := h.waitForNetdev(ctx, driverName); err != nil {
		return fmt.Errorf("wait for netdev on %s: %w", h.Path(), err)
	}
	return nil
}

// GetMTU returns the current MTU of the PF interface
func (h *PCIHelper) GetMTU() (int, error) {
	interfaceName, err := h.InterfaceName()
	if err != nil {
		return 0, fmt.Errorf("failed to get interface name: %w", err)
	}

	mtuPath := filepath.Join(h.sysFSRoot, sysClassNetDir, interfaceName, "mtu")
	mtuBytes, err := os.ReadFile(mtuPath)
	if err != nil {
		return 0, fmt.Errorf("failed to read MTU for interface %s: %w", interfaceName, err)
	}
	mtuStr := strings.TrimSpace(string(mtuBytes))
	mtu, err := strconv.Atoi(mtuStr)
	if err != nil {
		return 0, fmt.Errorf("failed to parse MTU %s for interface %s: %w", mtuStr, interfaceName, err)
	}
	return mtu, nil
}

// ReadDeviceSerialNumberFromVPD reads the serial number from a PCI device's VPD data
// via sysfs configuration space. The pciAddress should be in format like "0000:4d:00.0"
func ReadDeviceSerialNumberFromVPD(sysFSRoot string, pciAddress string) (string, error) {
	vpdPath := filepath.Join(sysFSRoot, sysPCIDevicesDir, pciAddress, "vpd")
	vpdData, err := os.ReadFile(vpdPath)
	if err != nil {
		return "", err
	}
	return parseVPDSerialNumber(vpdData), nil
}

// parseVPDSerialNumber extracts the serial number from VPD data.
// This function is inspired by cap_vpd() from lspci, see https://github.com/pciutils/pciutils/blob/master/ls-vpd.c#L97
func parseVPDSerialNumber(vpdData []byte) string {
	i := 0
	for i < len(vpdData) {
		tag := vpdData[i]
		var resLen int
		if tag&0x80 > 0 {
			// large resource type (the most significant bit is 1):
			// byte 0: large item name
			// byte 1: length of data items bits[7:0] (lsb)
			// byte 2: length of data items bits[15:8] (msb)
			// byte 3 to n: actual data items
			if i > len(vpdData)-3 {
				return ""
			}
			resLen = int(vpdData[i+1]) | (int(vpdData[i+2]) << 8)
			i += 3
		} else {
			// small resource type (the most significant bit is 0):
			// byte 0: bits[0:3] for length, bits[4:7] for small item name
			// byte 1 to n: actual information
			resLen = int(tag & 7)
			tag >>= 3
			i++
		}
		if resLen > len(vpdData)-i {
			return ""
		}
		switch tag {
		case 0x0f:
			// End of VPD
			return ""
		case 0x90, 0x91:
			// iterate through the read-only and read-write lists to search serial number
			partPos := 0
			for partPos+3 <= resLen {
				id := string(vpdData[i+partPos : i+partPos+2])
				partLen := int(vpdData[i+partPos+2])
				partPos += 3
				if partLen > resLen-partPos {
					break
				}
				switch id {
				case "SN":
					return strings.TrimSpace(string(vpdData[i+partPos : i+partPos+partLen]))
				}
				partPos += partLen
			}
		}
		i += resLen
	}
	return ""
}

type Device struct {
	// Address is the PCI address of the device after truncating the function number, e.g. "0000:4d:00"
	Address string
	// SerialNumber is the serial number of the device
	SerialNumber string
	// NumOfPFs is the number of PFs of the device
	NumOfPFs int
}

// PFPCIAddress returns the full PCI BDF for a PF index on this device.
func (d Device) PFPCIAddress(pf int) string {
	return fmt.Sprintf("%s.%d", d.Address, pf)
}

// PFPCIAddresses returns full PCI BDFs for discovered PFs in deterministic order.
func (d Device) PFPCIAddresses() []string {
	addrs := make([]string, 0, d.NumOfPFs)
	for i := 0; i < d.NumOfPFs; i++ {
		addrs = append(addrs, d.PFPCIAddress(i))
	}
	return addrs
}

func DiscoverDPUs(sysFSRoot string) ([]Device, error) {
	ret := []Device{}
	devices := make(map[string]*Device)
	deviceEntries, err := os.ReadDir(filepath.Join(sysFSRoot, sysPCIDevicesDir))
	if err != nil {
		return nil, fmt.Errorf("failed to read PCI sys directory: %w", err)
	}

	for _, entry := range deviceEntries {
		pciAddr := entry.Name()
		isDPU, err := NewPCIHelper(pciAddr).SetSysFS(sysFSRoot).IsDPU()
		if err != nil {
			klog.Errorf("failed to check if %s is a DPU: %v", pciAddr, err)
			continue
		} else if !isDPU {
			continue
		}
		sn, err := NewPCIHelper(pciAddr).SetSysFS(sysFSRoot).SerialNumber()
		if err != nil {
			klog.Errorf("failed to read device serial number from VPD %s: %v", pciAddr, err)
			continue
		}
		truncatedAddr := truncateFunctionNumber(pciAddr)
		dev, ok := devices[truncatedAddr]
		if ok {
			dev.NumOfPFs++
		} else {
			dev = &Device{
				Address:      truncatedAddr,
				SerialNumber: sn,
				NumOfPFs:     1,
			}
			devices[dev.Address] = dev
		}
	}
	for _, dev := range devices {
		ret = append(ret, *dev)
	}
	return ret, nil
}

func truncateFunctionNumber(pciAddr string) string {
	i := strings.LastIndex(pciAddr, ".")
	if i != -1 {
		return pciAddr[:i]
	}
	return pciAddr
}
