/*
Copyright 2026 NVIDIA

Licensed under the Apache License, Version 2.0 (the License);
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an AS IS BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package rpcclient

// NVMe front end of a CMX key/value volume: the PCI switch and doca_nvme_* RPCs
// ExposeMemosDevice and DestroyMemosDevice drive.
//
// The MEMOS initiator side - the device, the target connection and the volume
// itself - is not here. The nvcache storage vendor DPU plugin owns it and hands
// the volume name back as the attachment's device name, which this side takes as
// the backend of an NVMe KV namespace. The split matches the block path, where
// the plugin attaches the remote bdev and the node-driver only wraps it in an
// emulated function.

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"k8s.io/klog/v2"
)

// snapStatusSuccess is the envelope status SNAP reports for a call it accepted.
const snapStatusSuccess = "SNAP_SUCCESS"

// MemosJSONRPCClient serves the RPCs in this file, which reach a SNAP that
// replies in a different shape than the one the block and filesystem paths talk
// to. It wraps any transport and differs from it only in Call.
//
// The nvme and virtio-fs RPCs address a SNAP4 service, whose reply carries the
// payload directly in the JSON-RPC result member and whose failures arrive in
// the JSON-RPC error member. The CMX path addresses a SNAP5 service, which puts
// {"status": ..., "result": <payload>} in the result member and never sets the
// error member at all, so a rejected call reaches a client as a well-formed
// success that only the envelope status distinguishes.
type MemosJSONRPCClient struct {
	JSONRPCClient
}

// NewMemosJSONRPCClient returns a client that reads SNAP5 replies.
func NewMemosJSONRPCClient(client JSONRPCClient) MemosJSONRPCClient {
	return MemosJSONRPCClient{JSONRPCClient: client}
}

// Call performs an RPC and returns the payload nested inside the reply envelope,
// which is nil for a method that reports only its status.
func (client MemosJSONRPCClient) Call(method string, params map[string]interface{}) (interface{}, error) {
	result, err := client.call(method, params)
	if err != nil {
		return nil, err
	}

	envelope, ok := result.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("%s: unexpected response shape %T, want an object", method, result)
	}

	status, ok := envelope["status"].(string)
	if !ok {
		// doca_nvme_get_emulation_functions (and a few other listings) put the
		// payload in the JSON-RPC result with no SNAP_SUCCESS envelope.
		return envelope, nil
	}
	if status != snapStatusSuccess {
		if message, _ := envelope["message"].(string); message != "" {
			return nil, fmt.Errorf("%s: %s: %s", method, status, message)
		}
		return nil, fmt.Errorf("%s: %s", method, status)
	}

	return envelope["result"], nil
}

// call is the SNAP5 transport. The live SNAP socket is newline-delimited and
// needs a read deadline; the SNAP4 client in snap_rpc.go does neither, so this
// path frames the request itself. Mocks keep using the embedded Call.
func (client MemosJSONRPCClient) call(method string, params map[string]interface{}) (interface{}, error) {
	snap, ok := client.JSONRPCClient.(*JSONRPCSnapClient)
	if !ok {
		return client.JSONRPCClient.Call(method, params)
	}

	klog.V(4).Infof("Sending MEMOS SNAP RPC (method=%s)", method)
	if _, err := snap.Send(method, params); err != nil {
		return nil, err
	}
	if snap.Sock != nil {
		if _, err := snap.Sock.Write([]byte{'\n'}); err != nil {
			return nil, fmt.Errorf("%s: failed to write SNAP RPC newline: %w", method, err)
		}
		if snap.timeout > 0 {
			if err := snap.Sock.SetReadDeadline(time.Now().Add(snap.timeout)); err != nil {
				return nil, fmt.Errorf("%s: failed to set SNAP RPC read deadline: %w", method, err)
			}
			defer func() { _ = snap.Sock.SetReadDeadline(time.Time{}) }()
		}
	}

	response, err := snap.Recv()
	if err != nil {
		return nil, err
	}
	return response["result"], nil
}

/*
 * PCI switch RPCs.
 *
 * The KV controller is exposed through a hotplug PCI switch port rather than a
 * static function, so the port is created and destroyed explicitly. Visibility
 * to the host is the controller hotplug RPC, not a raw port power change:
 *
 *	pci_switch_port_create            allocate the PCIe function, returns its VUID
 *	doca_nvme_controller_hotplug      make the controller visible to the host
 *	doca_nvme_controller_hotunplug    retract the controller from the host
 *	pci_switch_port_destroy           release the function after the controller is gone
 */

// Power states accepted by PCISwitchPortSetPower.
const (
	PCIPowerOn  = "on"
	PCIPowerOff = "off"
)

// Hotplug states reported by PCISwitchShowInfo. They are distinct from the values
// set through PCISwitchPortSetPower.
const (
	PCIPortStatePowerOn          = "power_on"
	PCIPortStatePowerOff         = "power_off"
	PCIPortStatePlugInProgress   = "plug_in_progress"
	PCIPortStateUnplugInProgress = "unplug_in_progress"
)

// PCIPortTypeNVMe is the port type that exposes an NVMe controller.
const PCIPortTypeNVMe = "nvme"

// PCISwitchPort is a hotplug port on a PCI switch.
type PCISwitchPort struct {
	VUID string `json:"vuid"`
	// BDF is absent until the port is powered on.
	BDF   string `json:"bdf"`
	Type  string `json:"type"`
	Power string `json:"power"`
	// PCIControllerNum is the host PCI controller (link) of the port, counting
	// from 1. It is 0 when SNAP does not report it.
	PCIControllerNum int32 `json:"pci_controller_num"`
}

// PCISwitch is an entry of pci_switch_show_info.
type PCISwitch struct {
	Name     string          `json:"name"`
	Types    []string        `json:"types"`
	MaxPorts int             `json:"max_ports"`
	Ports    []PCISwitchPort `json:"ports"`
}

// pciSwitchShowInfoResponse wraps the switch array the RPC nests under a key,
// unlike the MEMOS listings which are bare arrays.
type pciSwitchShowInfoResponse struct {
	Switches []PCISwitch `json:"switches"`
}

// pciSwitchPortCreateResponse carries the VUID assigned to the new port.
type pciSwitchPortCreateResponse struct {
	VUID string `json:"vuid"`
}

// PCISwitchShowInfo lists the PCI switches with their supported types and
// existing hotplug ports.
func PCISwitchShowInfo(client JSONRPCClient) ([]PCISwitch, error) {
	result, err := client.Call("pci_switch_show_info", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get PCI switch info: %w", err)
	}
	resultBytes, _ := json.MarshalIndent(result, "", "  ")

	var response pciSwitchShowInfoResponse
	if err := json.Unmarshal(resultBytes, &response); err != nil {
		return nil, fmt.Errorf("failed to decode PCI switch info response: %w", err)
	}

	klog.V(4).Infof("Retrieved PCI switches: %+v", response.Switches)

	return response.Switches, nil
}

// PCISwitchPortCreate creates a hotplug port of portType and returns its VUID.
// The port is created on host PCI controller (link) pciController.
func PCISwitchPortCreate(client JSONRPCClient, switchName, portType string, pciController int32) (string, error) {
	if switchName == "" || portType == "" {
		return "", fmt.Errorf("PCI switch name and port type are required")
	}

	params := map[string]interface{}{
		"switch": switchName,
		"type":   portType,
	}

	if pciController > 0 {
		params["pci_controller_num"] = pciController
	}

	result, err := client.Call("pci_switch_port_create", params)
	if err != nil {
		return "", fmt.Errorf("failed to create PCI switch port: %w", err)
	}
	resultBytes, _ := json.MarshalIndent(result, "", "  ")

	var response pciSwitchPortCreateResponse
	if err := json.Unmarshal(resultBytes, &response); err != nil {
		return "", fmt.Errorf("failed to decode PCI switch port create response: %w", err)
	}
	if response.VUID == "" {
		return "", fmt.Errorf("PCI switch port create returned no VUID")
	}

	klog.V(4).Infof("PCI switch port created successfully: vuid=%s", response.VUID)

	return response.VUID, nil
}

// PCISwitchPortSetPower powers a port on or off. Powering on is what makes the
// controller appear to the host.
func PCISwitchPortSetPower(client JSONRPCClient, switchName, vuid, power string) error {
	if switchName == "" || vuid == "" {
		return fmt.Errorf("PCI switch name and VUID are required")
	}
	if power != PCIPowerOn && power != PCIPowerOff {
		return fmt.Errorf("invalid PCI power state %q, want %q or %q", power, PCIPowerOn, PCIPowerOff)
	}

	params := map[string]interface{}{
		"switch": switchName,
		"vuid":   vuid,
		"power":  power,
	}

	result, err := client.Call("pci_switch_port_set_power", params)
	if err != nil {
		return fmt.Errorf("failed to set PCI switch port power: %w", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.V(4).Infof("PCI switch port powered %s successfully: %s", power, string(resultBytes))

	return nil
}

// PCISwitchPortDestroy destroys a hotplug port by VUID.
func PCISwitchPortDestroy(client JSONRPCClient, switchName, vuid string) error {
	params := map[string]interface{}{
		"switch": switchName,
		"vuid":   vuid,
	}

	result, err := client.Call("pci_switch_port_destroy", params)
	if err != nil {
		return fmt.Errorf("failed to destroy PCI switch port: %w", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.V(4).Infof("PCI switch port destroyed successfully: %s", string(resultBytes))

	return nil
}

// FindPCISwitchPort locates a port by VUID and reports the switch owning it.
func FindPCISwitchPort(switches []PCISwitch, vuid string) (PCISwitchPort, string, bool) {
	for _, sw := range switches {
		for _, port := range sw.Ports {
			if port.VUID == vuid {
				return port, sw.Name, true
			}
		}
	}
	return PCISwitchPort{}, "", false
}

// PCISwitchForType returns the name of a switch that advertises portType and
// still has a free hotplug port. The port type has to be created on a switch
// that advertises it, and a DPU normally has exactly one such switch. Switches
// whose ports are exhausted are skipped so port creation is not attempted on a
// switch that cannot accept it.
func PCISwitchForType(switches []PCISwitch, portType string) (string, error) {
	for _, sw := range switches {
		if sw.MaxPorts == 0 || len(sw.Ports) >= sw.MaxPorts {
			continue
		}
		for _, supported := range sw.Types {
			if supported == portType {
				return sw.Name, nil
			}
		}
	}
	return "", fmt.Errorf("no PCI switch has a free port for type %q", portType)
}

/*
 * NVMe emulation RPCs of the new doca_nvme_* API.
 *
 * These sit alongside the legacy nvme_* wrappers in snap_rpc.go, which drive the
 * block path and are untouched. The CMX flow needs the new API because only it
 * carries the KV command set and the caller-assigned subsystem, namespace and
 * controller handles.
 */

// Command Set Identifiers accepted by DocaNvmeNsCreate. The KV command set is
// what makes a namespace reachable by libdoca_kv on the host.
const (
	CSINVM = "nvm"
	CSIKV  = "kv"
)

// maxIOQueues is the ceiling doca_nvme_controller_create enforces on num_queues.
const maxIOQueues = 31

// maxNvmeControllerID is the ceiling doca_nvme_controller_create accepts for
// ctrl_id (0-0xFFEF).
const maxNvmeControllerID = 0xFFEF

// DocaNvmeSubsystem is an entry of doca_nvme_get_subsystems.
type DocaNvmeSubsystem struct {
	// SubsystemName is the handle every other RPC takes; it is independent of the
	// NQN, which is only what the host sees.
	SubsystemName string `json:"subsystem_name"`
	NQN           string `json:"nqn"`
	SN            string `json:"sn"`
	MN            string `json:"mn"`
	FR            string `json:"fr"`
	NN            int64  `json:"nn"`
	MNAN          int64  `json:"mnan"`
	// Controllers lists each controller of the subsystem with the namespaces
	// attached to it.
	Controllers []DocaNvmeSubsystemController `json:"controllers"`
}

// DocaNvmeSubsystemController is a controller as doca_nvme_get_subsystems
// reports it: its handle and the names of the namespaces attached to it.
type DocaNvmeSubsystemController struct {
	CtrlName         string   `json:"ctrl_name"`
	CtrlID           int      `json:"ctrl_id"`
	ActiveNamespaces []string `json:"active_namespaces"`
}

// DocaNvmeNamespace is an entry of doca_nvme_get_namespaces.
type DocaNvmeNamespace struct {
	// NSName is the handle the namespace destroy and attach RPCs take.
	NSName        string `json:"ns_name"`
	NSID          int    `json:"ns_id"`
	CSI           string `json:"csi"`
	NGUID         string `json:"nguid"`
	Backend       string `json:"backend"`
	SubsystemName string `json:"subsystem_name"`
	NQN           string `json:"nqn"`
	Inflight      int    `json:"inflight"`
}

// DocaNvmeController is an entry of doca_nvme_get_controllers.
type DocaNvmeController struct {
	// CtrlName is the handle the controller destroy, hotplug and attach RPCs take.
	CtrlName      string `json:"ctrl_name"`
	CtrlID        int    `json:"ctrl_id"`
	SubsystemName string `json:"subsystem_name"`
	NQN           string `json:"nqn"`
	VUID          string `json:"vuid"`
	NumIOQueues   int    `json:"num_io_queues"`
	MDTS          int    `json:"mdts"`
}

// Kinds reported by doca_nvme_get_emulation_functions. A static function is
// always present on the DPU; a hotplug function is a PCI switch port.
const (
	FunctionKindStatic  = "static"
	FunctionKindHotplug = "hotplug"
)

// DocaNvmeEmulationFunction is an entry of doca_nvme_get_emulation_functions.
type DocaNvmeEmulationFunction struct {
	VUID string `json:"vuid"`
	// Kind is FunctionKindStatic or FunctionKindHotplug.
	Kind string `json:"kind"`
	BDF  string `json:"bdf"`
	// EmuMgr is the emulation manager (IB device) behind the function.
	EmuMgr string `json:"emu_mgr"`
	// Controller names the controller bound to the function, and is absent while
	// the function is free.
	Controller string `json:"controller"`
	// PCIControllerNum is the host PCI controller (link) of the function,
	// counting from 1. It is 0 when SNAP does not report it.
	PCIControllerNum int32 `json:"pci_controller_num"`
	NumVFs           int   `json:"num_vfs"`
	// VFs are the SR-IOV functions nested under a PF.
	VFs []DocaNvmeEmulationFunction `json:"vfs"`
}

// docaNvmeEmulationFunctionsResponse wraps the function array the RPC nests under
// a key, unlike the subsystem, namespace and controller listings which are bare
// arrays.
type docaNvmeEmulationFunctionsResponse struct {
	NvmeFunctions []DocaNvmeEmulationFunction `json:"nvme_functions"`
}

// DocaNvmeManager is an entry of doca_nvme_get_supported_managers.
type DocaNvmeManager struct {
	ManagerName    string `json:"manager_name"`
	InUse          bool   `json:"in_use"`
	MaxIOQueueSize int    `json:"max_io_queue_size"`
	// PCIControllerNums lists the host PCI controllers (links) the manager can
	// expose functions on, counting from 1.
	PCIControllerNums []int32 `json:"pci_controller_nums"`
}

// DocaNvmeSubsystemCreateRequest describes an NVMe subsystem to create.
type DocaNvmeSubsystemCreateRequest struct {
	SubsystemName string
	NQN           string
	// SN, MN and FR override the SNAP defaults when set.
	SN string
	MN string
	FR string
}

// DocaNvmeNamespaceCreateRequest describes an NVMe namespace to create.
type DocaNvmeNamespaceCreateRequest struct {
	// NSName must be unique across every object of the SNAP service.
	NSName        string
	SubsystemName string
	NSID          int
	// BackendName is the backend the namespace is bound to; for CMX this is the
	// MEMOS volume name.
	BackendName string
	// CSI selects the command set; CSIKV for a CMX volume.
	CSI string
	// NGUID is the host-visible namespace identifier, 32 hex characters. It is
	// unrelated to the NGUID of the target namespace behind the MEMOS volume.
	NGUID string
}

// DocaNvmeControllerCreateRequest describes an NVMe controller to create.
type DocaNvmeControllerCreateRequest struct {
	// CtrlName must be unique across every object of the SNAP service.
	CtrlName      string
	SubsystemName string
	CtrlID        int
	// VUID is the emulated function the controller is bound to, which for CMX is
	// the PCI switch port.
	VUID string
	// NumQueues and MDTS leave the SNAP defaults when zero.
	NumQueues int
	MDTS      int
	// NSList names the namespaces of the subsystem to attach at create. SNAP
	// attaches all of them or fails the create.
	NSList []string
}

// DocaNvmeGetSubsystems lists the NVMe subsystems.
func DocaNvmeGetSubsystems(client JSONRPCClient) ([]DocaNvmeSubsystem, error) {
	result, err := client.Call("doca_nvme_get_subsystems", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get NVMe subsystems: %w", err)
	}
	resultBytes, _ := json.MarshalIndent(result, "", "  ")

	var subsystems []DocaNvmeSubsystem
	if err := json.Unmarshal(resultBytes, &subsystems); err != nil {
		return nil, fmt.Errorf("failed to decode NVMe subsystems response: %w", err)
	}

	klog.V(4).Infof("Retrieved NVMe subsystems: %+v", subsystems)

	return subsystems, nil
}

// DocaNvmeSubsystemCreate creates an NVMe subsystem.
func DocaNvmeSubsystemCreate(client JSONRPCClient, req DocaNvmeSubsystemCreateRequest,
	subsystems []DocaNvmeSubsystem) error {
	if req.SubsystemName == "" || req.NQN == "" {
		return fmt.Errorf("subsystem name and NQN are required")
	}

	if DocaNvmeSubsystemExists(subsystems, req.SubsystemName) {
		klog.V(4).Infof("NVMe subsystem %s already exists, continuing...", req.SubsystemName)
		return nil
	}

	params := map[string]interface{}{
		"subsystem_name": req.SubsystemName,
		"nqn":            req.NQN,
	}
	for key, value := range map[string]string{"sn": req.SN, "mn": req.MN, "fr": req.FR} {
		if value != "" {
			params[key] = value
		}
	}

	result, err := client.Call("doca_nvme_subsystem_create", params)
	if err != nil {
		return fmt.Errorf("failed to create NVMe subsystem: %w", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.V(4).Infof("NVMe subsystem created successfully: %s", string(resultBytes))

	return nil
}

// DocaNvmeSubsystemDestroy destroys an NVMe subsystem.
func DocaNvmeSubsystemDestroy(client JSONRPCClient, subsystemName string) error {
	params := map[string]interface{}{
		"subsystem_name": subsystemName,
	}

	result, err := client.Call("doca_nvme_subsystem_destroy", params)
	if err != nil {
		return fmt.Errorf("failed to destroy NVMe subsystem: %w", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.V(4).Infof("NVMe subsystem destroyed successfully: %s", string(resultBytes))

	return nil
}

// DocaNvmeGetNamespaces lists the NVMe namespaces.
func DocaNvmeGetNamespaces(client JSONRPCClient) ([]DocaNvmeNamespace, error) {
	result, err := client.Call("doca_nvme_get_namespaces", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get NVMe namespaces: %w", err)
	}
	resultBytes, _ := json.MarshalIndent(result, "", "  ")

	var namespaces []DocaNvmeNamespace
	if err := json.Unmarshal(resultBytes, &namespaces); err != nil {
		return nil, fmt.Errorf("failed to decode NVMe namespaces response: %w", err)
	}

	klog.V(4).Infof("Retrieved NVMe namespaces: %+v", namespaces)

	return namespaces, nil
}

// DocaNvmeNsCreate creates an NVMe namespace over a backend. For CMX the backend
// is a MEMOS volume, and creating the namespace opens it. The namespace is not
// active on any controller until it is attached to one.
func DocaNvmeNsCreate(client JSONRPCClient, req DocaNvmeNamespaceCreateRequest) error {
	if req.NSName == "" || req.SubsystemName == "" || req.BackendName == "" {
		return fmt.Errorf("namespace name, subsystem name and backend name are required")
	}
	if req.NSID < 1 {
		return fmt.Errorf("namespace ID must be at least 1, got %d", req.NSID)
	}
	if req.NGUID == "" {
		return fmt.Errorf("NGUID is required")
	}

	csi := req.CSI
	if csi == "" {
		csi = CSINVM
	}

	params := map[string]interface{}{
		"ns_name":        req.NSName,
		"subsystem_name": req.SubsystemName,
		"ns_id":          req.NSID,
		"backend_name":   req.BackendName,
		"csi":            csi,
		"nguid":          req.NGUID,
	}

	result, err := client.Call("doca_nvme_ns_create", params)
	if err != nil {
		return fmt.Errorf("failed to create NVMe namespace: %w", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.V(4).Infof("NVMe namespace created successfully: %s", string(resultBytes))

	return nil
}

// DocaNvmeNsDestroy destroys an NVMe namespace, releasing its reference on the
// backend. SNAP refuses a namespace that is still attached to a controller, so
// it has to be detached, or its controller destroyed, first.
func DocaNvmeNsDestroy(client JSONRPCClient, nsName string) error {
	if nsName == "" {
		return fmt.Errorf("namespace name is required")
	}

	params := map[string]interface{}{
		"ns_name": nsName,
	}

	result, err := client.Call("doca_nvme_ns_destroy", params)
	if err != nil {
		return fmt.Errorf("failed to destroy NVMe namespace: %w", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.V(4).Infof("NVMe namespace destroyed successfully: %s", string(resultBytes))

	return nil
}

// DocaNvmeGetControllers lists the NVMe controllers.
func DocaNvmeGetControllers(client JSONRPCClient) ([]DocaNvmeController, error) {
	result, err := client.Call("doca_nvme_get_controllers", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get NVMe controllers: %w", err)
	}
	resultBytes, _ := json.MarshalIndent(result, "", "  ")

	var controllers []DocaNvmeController
	if err := json.Unmarshal(resultBytes, &controllers); err != nil {
		return nil, fmt.Errorf("failed to decode NVMe controllers response: %w", err)
	}

	klog.V(4).Infof("Retrieved NVMe controllers: %+v", controllers)

	return controllers, nil
}

// DocaNvmeControllerCreate creates an NVMe controller bound to an emulated
// function, attaching the namespaces in req.NSList. The controller lifecycle is
// inferred, so there is nothing to start or resume afterwards.
//
// num_msix is never sent: it is required only for a VF, which this path does not
// create, and a static PF rejects it.
func DocaNvmeControllerCreate(client JSONRPCClient, req DocaNvmeControllerCreateRequest) error {
	if req.CtrlName == "" || req.SubsystemName == "" || req.VUID == "" {
		return fmt.Errorf("controller name, subsystem name and VUID are required")
	}
	if req.CtrlID < 0 || req.CtrlID > maxNvmeControllerID {
		return fmt.Errorf("controller ID %d is out of range 0-%#x", req.CtrlID, maxNvmeControllerID)
	}
	if req.NumQueues > maxIOQueues {
		return fmt.Errorf("num_queues %d exceeds the maximum of %d", req.NumQueues, maxIOQueues)
	}

	params := map[string]interface{}{
		"ctrl_name":      req.CtrlName,
		"subsystem_name": req.SubsystemName,
		"ctrl_id":        req.CtrlID,
		"vuid":           req.VUID,
	}
	if req.NumQueues > 0 {
		params["num_queues"] = req.NumQueues
	}
	if req.MDTS > 0 {
		params["mdts"] = req.MDTS
	}
	if len(req.NSList) > 0 {
		params["ns_list"] = req.NSList
	}

	result, err := client.Call("doca_nvme_controller_create", params)
	if err != nil {
		return fmt.Errorf("failed to create NVMe controller: %w", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.V(4).Infof("NVMe controller created successfully: %s", string(resultBytes))

	return nil
}

// DocaNvmeControllerDestroy destroys an NVMe controller, detaching every
// namespace attached to it.
func DocaNvmeControllerDestroy(client JSONRPCClient, ctrlName string) error {
	return docaNvmeControllerCall(client, "doca_nvme_controller_destroy", "destroy", ctrlName)
}

// DocaNvmeControllerHotplug makes a controller visible to the host on the PCI
// bus. It is only valid for a controller bound to a hotplug PCI function; a
// controller on a static function is rejected by the service. The call blocks
// until the PCI function reaches a stable power state.
func DocaNvmeControllerHotplug(client JSONRPCClient, ctrlName string) error {
	return docaNvmeControllerCall(client, "doca_nvme_controller_hotplug", "hotplug", ctrlName)
}

// DocaNvmeControllerHotunplug makes a controller invisible to the host on the
// PCI bus. Same restrictions as hotplug.
func DocaNvmeControllerHotunplug(client JSONRPCClient, ctrlName string) error {
	return docaNvmeControllerCall(client, "doca_nvme_controller_hotunplug", "hotunplug", ctrlName)
}

// docaNvmeControllerCall issues one of the controller RPCs whose only argument
// is the controller name.
func docaNvmeControllerCall(client JSONRPCClient, method, action, ctrlName string) error {
	if ctrlName == "" {
		return fmt.Errorf("controller name is required")
	}

	params := map[string]interface{}{
		"ctrl_name": ctrlName,
	}

	result, err := client.Call(method, params)
	if err != nil {
		return fmt.Errorf("failed to %s NVMe controller: %w", action, err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.V(4).Infof("NVMe controller %s %s succeeded: %s", ctrlName, action, string(resultBytes))

	return nil
}

// DocaNvmeControllerAttachNs makes a namespace active on a controller of its
// subsystem.
func DocaNvmeControllerAttachNs(client JSONRPCClient, ctrlName, nsName string) error {
	return docaNvmeControllerNsCall(client, "doca_nvme_controller_attach_ns", "attach", ctrlName, nsName)
}

// DocaNvmeControllerDetachNs retracts a namespace from a controller.
func DocaNvmeControllerDetachNs(client JSONRPCClient, ctrlName, nsName string) error {
	return docaNvmeControllerNsCall(client, "doca_nvme_controller_detach_ns", "detach", ctrlName, nsName)
}

// docaNvmeControllerNsCall issues one of the RPCs that act on a namespace of a
// controller, which take the controller and namespace names.
func docaNvmeControllerNsCall(client JSONRPCClient, method, action, ctrlName, nsName string) error {
	if ctrlName == "" || nsName == "" {
		return fmt.Errorf("controller name and namespace name are required")
	}

	params := map[string]interface{}{
		"ctrl_name": ctrlName,
		"ns_name":   nsName,
	}

	result, err := client.Call(method, params)
	if err != nil {
		return fmt.Errorf("failed to %s NVMe namespace %s on controller %s: %w", action, nsName, ctrlName, err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.V(4).Infof("NVMe namespace %s %s on controller %s succeeded: %s", nsName, action, ctrlName, string(resultBytes))

	return nil
}

// DocaNvmeGetEmulationFunctions lists the NVMe emulation functions with their
// VUIDs.
func DocaNvmeGetEmulationFunctions(client JSONRPCClient) ([]DocaNvmeEmulationFunction, error) {
	result, err := client.Call("doca_nvme_get_emulation_functions", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get NVMe emulation functions: %w", err)
	}
	resultBytes, _ := json.MarshalIndent(result, "", "  ")

	var response docaNvmeEmulationFunctionsResponse
	if err := json.Unmarshal(resultBytes, &response); err != nil {
		return nil, fmt.Errorf("failed to decode NVMe emulation functions response: %w", err)
	}

	klog.V(4).Infof("Retrieved NVMe emulation functions: %+v", response.NvmeFunctions)

	return response.NvmeFunctions, nil
}

// DocaNvmeGetSupportedManagers lists the emulation managers the NVMe module can
// use, which is the candidate set for the manager list of DocaNvmeSetConfig.
func DocaNvmeGetSupportedManagers(client JSONRPCClient) ([]DocaNvmeManager, error) {
	result, err := client.Call("doca_nvme_get_supported_managers", nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get NVMe supported managers: %w", err)
	}
	resultBytes, _ := json.MarshalIndent(result, "", "  ")

	var managers []DocaNvmeManager
	if err := json.Unmarshal(resultBytes, &managers); err != nil {
		return nil, fmt.Errorf("failed to decode NVMe supported managers response: %w", err)
	}

	klog.V(4).Infof("Retrieved NVMe supported managers: %+v", managers)

	return managers, nil
}

// DocaNvmeConfigInUse is the in_use part of doca_nvme_get_config: the devices
// the NVMe module uses, defaults included. It is empty while the module is not
// configured.
type DocaNvmeConfigInUse struct {
	Managers       []string `json:"managers"`
	NetworkDevices []string `json:"network_devices"`
}

// DocaNvmeConfig is the doca_nvme_get_config reply. The requested part, the
// last set_config request as given, is not decoded: in_use is what tells
// whether the module is configured.
type DocaNvmeConfig struct {
	InUse DocaNvmeConfigInUse `json:"in_use"`
}

// Configured reports whether the NVMe module has a configuration, set either
// by doca_nvme_set_config or by the service's --init option.
func (c DocaNvmeConfig) Configured() bool {
	return len(c.InUse.Managers) > 0
}

// DocaNvmeGetConfig reads the NVMe module configuration.
func DocaNvmeGetConfig(client JSONRPCClient) (DocaNvmeConfig, error) {
	result, err := client.Call("doca_nvme_get_config", nil)
	if err != nil {
		return DocaNvmeConfig{}, fmt.Errorf("failed to get NVMe config: %w", err)
	}
	resultBytes, _ := json.MarshalIndent(result, "", "  ")

	var config DocaNvmeConfig
	if err := json.Unmarshal(resultBytes, &config); err != nil {
		return DocaNvmeConfig{}, fmt.Errorf("failed to decode NVMe config response: %w", err)
	}

	klog.V(4).Infof("Retrieved NVMe config: %+v", config)

	return config, nil
}

// DocaNvmeSetConfig selects the emulation managers and network devices the NVMe
// module uses. Every subsystem depends on this configuration, so it has to run
// before the first subsystem is created.
func DocaNvmeSetConfig(client JSONRPCClient, managersDevList, networkDevList string) error {
	if managersDevList == "" {
		return fmt.Errorf("NVMe manager device list is required")
	}

	params := map[string]interface{}{
		"managers_dev_list": managersDevList,
	}
	if networkDevList != "" {
		params["network_dev_list"] = networkDevList
	}

	result, err := client.Call("doca_nvme_set_config", params)
	if err != nil {
		return fmt.Errorf("failed to set NVMe config: %w", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.V(4).Infof("NVMe config set successfully: %s", string(resultBytes))

	return nil
}

// DocaNvmeManagerNames returns the manager names, in the comma-separated form
// DocaNvmeSetConfig takes.
func DocaNvmeManagerNames(managers []DocaNvmeManager) []string {
	names := make([]string, 0, len(managers))
	for _, manager := range managers {
		names = append(names, manager.ManagerName)
	}
	return names
}

// DocaNvmeCheckPCIController fails when no manager can expose functions on host
// PCI controller (link) pciController. A pciController of 0
// requests no specific link and always passes. A manager that does not report
// its links predates Socket Direct support, so it cannot place a function on a
// requested link either.
func DocaNvmeCheckPCIController(managers []DocaNvmeManager, pciController int32) error {
	if pciController == 0 {
		return nil
	}
	links := []int32{}
	for _, manager := range managers {
		if slices.Contains(manager.PCIControllerNums, pciController) {
			return nil
		}
		for _, link := range manager.PCIControllerNums {
			if !slices.Contains(links, link) {
				links = append(links, link)
			}
		}
	}
	if len(links) == 0 {
		return fmt.Errorf("%w: PCI controller %d is requested but the SNAP service reports no PCI controllers for its NVMe managers",
			ErrPCILinkMismatch, pciController)
	}
	slices.Sort(links)
	return fmt.Errorf("%w: PCI controller %d is not available, the NVMe managers expose functions only on PCI controllers %v",
		ErrPCILinkMismatch, pciController, links)
}

// DocaNvmeCheckFunctionPCIController fails when a function that is reused rather
// than picked is on another host PCI controller (link) than pciController, so a
// volume never moves to another link. A pciController of 0 always passes.
func DocaNvmeCheckFunctionPCIController(vuid string, functionPCIController, pciController int32) error {
	if pciController == 0 || functionPCIController == pciController {
		return nil
	}
	return fmt.Errorf("%w: NVMe function %s is on PCI controller %d but the attachment asks for PCI controller %d",
		ErrPCILinkMismatch, vuid, functionPCIController, pciController)
}

// DocaNvmeFindFreeStaticFunction returns a static emulation function that has no
// controller bound to it, on host PCI controller (link) pciController, or on any
// link when pciController is 0. A static function is the non-hotplug way to
// expose a controller: it already exists on the DPU, so it is claimed rather
// than created.
func DocaNvmeFindFreeStaticFunction(functions []DocaNvmeEmulationFunction, pciController int32) (DocaNvmeEmulationFunction, bool) {
	for _, function := range functions {
		if function.Kind == FunctionKindStatic && function.Controller == "" &&
			(pciController == 0 || function.PCIControllerNum == pciController) {
			return function, true
		}
	}
	return DocaNvmeEmulationFunction{}, false
}

// DocaNvmeFindFunctionByBDF locates an emulation function by PCI BDF, including
// the VFs nested under each PF. This is the listing backfill uses to recover
// funcVUID from pciDeviceAddress. With Socket Direct each host PCI controller
// (link) has its own PCI hierarchy, so the same BDF can be listed on both; a
// non-zero pciController selects the function on that link. A VF is on the link
// of its PF. Without a link, a BDF listed on more than one link is an error:
// picking one could select the function of another volume.
func DocaNvmeFindFunctionByBDF(functions []DocaNvmeEmulationFunction, pciAddr string,
	pciController int32) (DocaNvmeEmulationFunction, bool, error) {
	if pciAddr == "" {
		return DocaNvmeEmulationFunction{}, false, nil
	}
	var matches []DocaNvmeEmulationFunction
	for _, function := range functions {
		if pciController != 0 && function.PCIControllerNum != pciController {
			continue
		}
		if function.BDF == pciAddr {
			matches = append(matches, function)
		}
		for _, vf := range function.VFs {
			if vf.BDF == pciAddr {
				matches = append(matches, vf)
			}
		}
	}
	switch len(matches) {
	case 0:
		return DocaNvmeEmulationFunction{}, false, nil
	case 1:
		return matches[0], true, nil
	default:
		return DocaNvmeEmulationFunction{}, false, fmt.Errorf(
			"%w: NVMe emulation function at PCI address %s is listed %d times and the PCI controller is unknown",
			ErrPCIAddressAmbiguous, pciAddr, len(matches))
	}
}

// DocaNvmeFindFunctionByVUID locates an emulation function by VUID, including the
// VFs nested under each PF.
func DocaNvmeFindFunctionByVUID(functions []DocaNvmeEmulationFunction, vuid string) (DocaNvmeEmulationFunction, bool) {
	for _, function := range functions {
		if function.VUID == vuid {
			return function, true
		}
		if vf, found := DocaNvmeFindFunctionByVUID(function.VFs, vuid); found {
			return vf, true
		}
	}
	return DocaNvmeEmulationFunction{}, false
}

// DocaNvmeSubsystemExists reports whether subsystemName is among the listed
// subsystems.
func DocaNvmeSubsystemExists(subsystems []DocaNvmeSubsystem, subsystemName string) bool {
	for _, subsystem := range subsystems {
		if subsystem.SubsystemName == subsystemName {
			return true
		}
	}
	return false
}

// DocaNvmeFindNamespaceByBackend locates the namespace bound to backendName.
func DocaNvmeFindNamespaceByBackend(namespaces []DocaNvmeNamespace, backendName string) (DocaNvmeNamespace, bool) {
	for _, ns := range namespaces {
		if ns.Backend == backendName {
			return ns, true
		}
	}
	return DocaNvmeNamespace{}, false
}

// DocaNvmeFindNamespace locates a namespace by subsystem and namespace ID.
func DocaNvmeFindNamespace(namespaces []DocaNvmeNamespace, subsystemName string, nsid int) (DocaNvmeNamespace, bool) {
	for _, ns := range namespaces {
		if ns.SubsystemName == subsystemName && ns.NSID == nsid {
			return ns, true
		}
	}
	return DocaNvmeNamespace{}, false
}

// DocaNvmeFindControllerByVUID locates the controller bound to an emulated
// function. A function carries at most one controller, so the VUID identifies it.
func DocaNvmeFindControllerByVUID(controllers []DocaNvmeController, vuid string) (DocaNvmeController, bool) {
	for _, ctrl := range controllers {
		if ctrl.VUID == vuid {
			return ctrl, true
		}
	}
	return DocaNvmeController{}, false
}

// DocaNvmeFindControllerByName locates a controller by its service-wide name.
func DocaNvmeFindControllerByName(controllers []DocaNvmeController, ctrlName string) (DocaNvmeController, bool) {
	for _, ctrl := range controllers {
		if ctrl.CtrlName == ctrlName {
			return ctrl, true
		}
	}
	return DocaNvmeController{}, false
}

// DocaNvmeNextControllerID returns the lowest free controller ID in a subsystem.
// Controller IDs are caller-assigned and start at 0.
func DocaNvmeNextControllerID(controllers []DocaNvmeController, subsystemName string) int {
	used := make(map[int]struct{}, len(controllers))
	for _, ctrl := range controllers {
		if ctrl.SubsystemName == subsystemName {
			used[ctrl.CtrlID] = struct{}{}
		}
	}

	for ctrlID := 0; ; ctrlID++ {
		if _, taken := used[ctrlID]; !taken {
			return ctrlID
		}
	}
}

// DocaNvmeNamespaceAttached reports whether nsName is attached to ctrlName in
// subsystemName, as doca_nvme_get_subsystems lists it.
func DocaNvmeNamespaceAttached(subsystems []DocaNvmeSubsystem, subsystemName, ctrlName, nsName string) bool {
	for _, subsystem := range subsystems {
		if subsystem.SubsystemName != subsystemName {
			continue
		}
		for _, ctrl := range subsystem.Controllers {
			if ctrl.CtrlName == ctrlName {
				return slices.Contains(ctrl.ActiveNamespaces, nsName)
			}
		}
	}
	return false
}
