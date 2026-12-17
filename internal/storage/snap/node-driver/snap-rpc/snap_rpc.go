/*
Copyright 2024 NVIDIA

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

package rpcclient

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	snapstoragev1 "github.com/nvidia/doca-platform/api/storage/v1alpha1"

	"github.com/google/uuid"
	"k8s.io/klog/v2"
)

/* TODOs:
 * 1. Ensure that the RPC client is thread-safe and maintains connections.
 */

const NVMeProtocol = "NVME"

// subsystemNQNPrefix marks the subsystems this driver creates and owns. Teardown
// only destroys subsystems carrying it, so the subsystem declared in
// snapRpcInitConf is never removed even though volumes no longer live in it.
const subsystemNQNPrefix = "nqn.2022-10.io.nvda.nvme:dpf-"

// volumeNSID is the namespace ID given to every volume. Each volume owns a
// subsystem of its own, so namespace IDs no longer have to be unique across
// volumes and there is nothing to allocate.
const volumeNSID = 1

// maxNQNLength is the NVMe limit on the length of a qualified name.
const maxNQNLength = 223

// errSubsystemNQNRequired is returned by the subsystem-scoped RPCs when they are
// reached without an NQN. Every one of them addresses a single volume's
// subsystem, so there is nothing sensible to fall back to.
var errSubsystemNQNRequired = errors.New("subsystem NQN is required")

// ErrPCILinkMismatch reports that the function recorded for a volume is on a
// different PCI link than the attachment asks for. pciControllers is immutable,
// so retrying the attachment cannot succeed.
var ErrPCILinkMismatch = errors.New("PCI controller mismatch")

// ErrPCIAddressAmbiguous reports that a PCI address is listed on more than one
// PCI link and no link is known to pick between them.
var ErrPCIAddressAmbiguous = errors.New("PCI address listed on more than one PCI link")

// SubsystemNQNForDevice returns the NQN of the subsystem that holds deviceName's
// namespace.
//
// It is a pure function of the device name so that a replay after a SNAP restart
// addresses the same subsystem without the NQN having to be persisted, and so
// that a subsystem orphaned by a failed teardown can still be found.
func SubsystemNQNForDevice(deviceName string) string {
	// The digest keeps the NQN unique even when sanitizing or truncating the
	// label below maps two different device names onto the same text.
	digest := sha256.Sum256([]byte(deviceName))
	suffix := hex.EncodeToString(digest[:4])

	label := sanitizeNQNLabel(deviceName)
	if limit := maxNQNLength - len(subsystemNQNPrefix) - len(suffix) - 1; len(label) > limit {
		label = label[:limit]
	}

	return subsystemNQNPrefix + label + "-" + suffix
}

// sanitizeNQNLabel keeps the device name readable inside the NQN while replacing
// characters that are not safe to embed in a qualified name.
func sanitizeNQNLabel(deviceName string) string {
	var label strings.Builder
	for _, r := range deviceName {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-':
			label.WriteRune(r)
		default:
			label.WriteRune('-')
		}
	}
	return label.String()
}

// isDriverOwnedSubsystem reports whether the driver created this subsystem and is
// therefore allowed to destroy it.
func isDriverOwnedSubsystem(nqn string) bool {
	return strings.HasPrefix(nqn, subsystemNQNPrefix)
}

// subsystemExists reports whether nqn is present in a subsystem listing.
func subsystemExists(subsystems NvmeSubsystemListResponse, nqn string) bool {
	for _, subsystem := range subsystems {
		if subsystem.NQN == nqn {
			return true
		}
	}
	return false
}

// JSONRPCClient defines the interface for JSON-RPC client operations
type JSONRPCClient interface {
	Send(method string, params map[string]interface{}) (int, error)
	Recv() (map[string]interface{}, error)
	Call(method string, params map[string]interface{}) (interface{}, error)
	Close() error
}

// JSONRPCSnapClient represents the client for JSON-RPC communication
type JSONRPCSnapClient struct {
	Sock      net.Conn
	requestID int
	timeout   time.Duration
}

// Namespace represents a single namespace entry
type Namespace struct {
	Bdev                  string        `json:"bdev"`
	Controllers           []interface{} `json:"controllers"`
	MaxInflightsPerWeight int           `json:"max inflights per weight"`
	NQN                   string        `json:"nqn"`
	NSID                  int           `json:"nsid"`
	Ready                 string        `json:"ready"`
	UUID                  string        `json:"uuid"`
}

// Subsystem represents a single subsystem entry
type Subsystem struct {
	Controllers []interface{} `json:"controllers"`
	MN          string        `json:"mn"`
	MNAN        int           `json:"mnan"`
	Namespaces  []Namespace   `json:"namespaces"`
	NN          int           `json:"nn"`
	NQN         string        `json:"nqn"`
	SN          string        `json:"sn"`
}

// NvmeSubsystemListResponse represents the entire response which is a list of subsystems
type NvmeSubsystemListResponse []Subsystem

// VF represents a single virtual-function entry
type VF struct {
	Hotplugged    bool   `json:"hotplugged"`
	EmulationType string `json:"emulation_type"`
	PFIndex       int    `json:"pf_index"`
	VFIndex       int    `json:"vf_index"`
	PCIBDF        string `json:"pci_bdf"`
	VHCAID        int    `json:"vhca_id"`
	VUID          string `json:"vuid"`
	CtrlID        string `json:"ctrl_id,omitempty"`
}

// EmulationFunction represents the structure of each emulation function in the response
type EmulationFunction struct {
	Hotplugged    bool   `json:"hotplugged"`
	EmulationType string `json:"emulation_type"`
	PFIndex       int    `json:"pf_index"`
	PCIBDF        string `json:"pci_bdf"`
	VHCAID        int    `json:"vhca_id"`
	VUID          string `json:"vuid"`
	PCILink       int    `json:"PCI link"`
	CtrlID        string `json:"ctrl_id"`
	VFs           []VF   `json:"vfs"`
}

// EmulationFunctionListResponse represents the response, which is a list of emulation functions
type EmulationFunctionListResponse []EmulationFunction

// NewJSONRPCSnapClient initializes a new JSON-RPC Snap client
func NewJSONRPCSnapClient(sockPath string, timeout time.Duration) (*JSONRPCSnapClient, error) {
	client := &JSONRPCSnapClient{
		timeout: timeout,
	}

	if err := client.connect(sockPath); err != nil {
		return nil, err
	}

	return client, nil
}

// Close closes the underlying connection of the JSONRPCSnapClient.
func (client *JSONRPCSnapClient) Close() error {
	if client.Sock != nil {
		err := client.Sock.Close()
		client.Sock = nil
		return err
	}
	return nil
}

// connect establishes a connection to the server (TCP or Unix socket)
func (client *JSONRPCSnapClient) connect(uri string) error {
	var err error

	if uri[0] == '/' || uri[:5] == "unix:" {
		path := uri
		if uri[:5] == "unix:" {
			path = uri[5:]
		}
		client.Sock, err = net.Dial("unix", path)
	} else if uri[:6] == "tcp://" {
		client.Sock, err = net.DialTimeout("tcp", uri[6:], client.timeout)
	} else {
		return errors.New("unsupported socket address")
	}

	if err != nil {
		klog.Errorf("Error while connecting to %s: %v", uri, err)
		return fmt.Errorf("error while connecting to %s: %v", uri, err)
	}

	return nil
}

// Send sends a JSON-RPC request with the given method and parameters
func (client *JSONRPCSnapClient) Send(method string, params map[string]interface{}) (int, error) {
	client.requestID++
	req := map[string]interface{}{
		"jsonrpc": "2.0",
		"method":  method,
		"id":      client.requestID,
	}
	if params != nil {
		req["params"] = params
	}

	reqBytes, err := json.Marshal(req)
	if err != nil {
		klog.Errorf("Failed to marshal request: %v", err)
		return 0, fmt.Errorf("failed to marshal request: %v", err)
	}

	_, err = client.Sock.Write(reqBytes)
	if err != nil {
		klog.Errorf("Failed to send request: %v", err)
		return 0, fmt.Errorf("failed to send request: %v", err)
	}

	return client.requestID, nil
}

// Recv reads a JSON-RPC response from the socket, decodes it, and returns the result
func (client *JSONRPCSnapClient) Recv() (map[string]interface{}, error) {
	var response map[string]interface{}

	reader := bufio.NewReader(client.Sock)
	decoder := json.NewDecoder(reader)

	if err := decoder.Decode(&response); err != nil {
		klog.Errorf("Failed to decode response: %v", err)
		return nil, fmt.Errorf("failed to decode response: %v", err)
	}

	if errField, ok := response["error"]; ok {
		klog.Errorf("RPC error: %v", errField)
		return nil, fmt.Errorf("RPC error: %v", errField)
	}

	return response, nil
}

// Call combines Send and Recv for a single RPC call
func (client *JSONRPCSnapClient) Call(method string, params map[string]interface{}) (interface{}, error) {
	_, err := client.Send(method, params)

	if err != nil {
		return nil, err
	}

	response, err := client.Recv()

	if err != nil {
		return nil, err
	}

	return response["result"], nil
}

// NvmeSubsystemList retrieves the list of NVMe subsystems
func NvmeSubsystemList(client JSONRPCClient) (NvmeSubsystemListResponse, error) {
	result, err := client.Call("nvme_subsystem_list", nil)

	if err != nil {
		return nil, err
	}

	if result == nil {
		klog.Error("Received empty response from nvme_subsystem_list RPC call")
		return nil, fmt.Errorf("received empty response from RPC call")
	}

	resultBytes, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		klog.Errorf("Failed to marshal response for debugging: %v", err)
		return nil, fmt.Errorf("failed to marshal response for debugging: %v", err)
	}

	var subsystems NvmeSubsystemListResponse
	if err := json.Unmarshal(resultBytes, &subsystems); err != nil {
		klog.Errorf("Failed to unmarshal response: %v", err)
		return nil, fmt.Errorf("failed to unmarshal response: %v", err)
	}

	return subsystems, nil
}

// NvmeSubsystemCreate creates the subsystem that will hold a single volume's
// namespace.
//
// A subsystem that is already there is not an error: expose is replayed on every
// reconcile and after a SNAP restart, and has to converge on whatever state it
// finds.
func NvmeSubsystemCreate(client JSONRPCClient, nqn string, subsystems NvmeSubsystemListResponse) error {
	if nqn == "" {
		return errSubsystemNQNRequired
	}

	if subsystemExists(subsystems, nqn) {
		klog.Infof("NVMe subsystem %s already exists, continuing...", nqn)
		return nil
	}

	// Only nqn is passed, leaving the rest at SNAP's defaults. In particular the
	// maximal namespace ID, nn, defaults to 0xFFFFFFFE, which is what lets a
	// namespace recorded under the previous shared-subsystem model be recreated
	// here at its original NSID rather than being forced down to 1.
	params := map[string]interface{}{
		"nqn": nqn,
	}

	result, err := client.Call("nvme_subsystem_create", params)
	if err != nil {
		// The listing can already be stale by the time the create runs, for
		// instance for a subsystem carried over by a SNAP live update. Asking
		// SNAP again decides whether that happened, which keeps the outcome
		// independent of how SNAP words an already-exists error.
		live, listErr := NvmeSubsystemList(client)
		if listErr == nil && subsystemExists(live, nqn) {
			klog.Infof("NVMe subsystem %s exists despite %v, continuing...", nqn, err)
			return nil
		}
		return fmt.Errorf("failed to create subsystem %s: %v", nqn, err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("Subsystem %s created successfully: %s", nqn, string(resultBytes))

	return nil
}

// NvmeSubsystemDestroy removes a volume's subsystem.
//
// force is deliberately not set. A subsystem that still holds a controller or a
// namespace means teardown ran out of order, and cascading the delete would hide
// that instead of surfacing it.
func NvmeSubsystemDestroy(client JSONRPCClient, nqn string) error {
	if nqn == "" {
		return errSubsystemNQNRequired
	}

	params := map[string]interface{}{
		"nqn": nqn,
	}

	result, err := client.Call("nvme_subsystem_destroy", params)
	if err != nil {
		return fmt.Errorf("failed to destroy subsystem %s: %v", nqn, err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("Subsystem %s destroyed successfully: %s", nqn, string(resultBytes))

	return nil
}

// EmulationFunctionList retrieves and prints the list of emulation functions
func EmulationFunctionList(client JSONRPCClient) (EmulationFunctionListResponse, error) {
	params := map[string]interface{}{
		"all": true,
	}

	result, err := client.Call("emulation_function_list", params)
	if err != nil {
		return nil, err
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")

	var emulationFunctions EmulationFunctionListResponse
	if err := json.Unmarshal(resultBytes, &emulationFunctions); err != nil {
		klog.Errorf("Failed to unmarshal response: %v", err)
		return nil, fmt.Errorf("failed to unmarshal response: %v", err)
	}

	return emulationFunctions, nil
}

// NvmeNamespaceCreate creates a new NVMe namespace for a given device name inside
// the subsystem identified by nqn.
//
// The namespace ID is a constant: the subsystem holds this volume alone, so there
// is no shared ID space to pick a free slot out of. A namespace recorded by an
// earlier attach keeps its ID and UUID so the host sees the same namespace across
// a re-attach, including one recorded under the previous shared-subsystem model.
func NvmeNamespaceCreate(client JSONRPCClient, crdDeviceName string, nqn string,
	dpuStatus snapstoragev1.VolumeAttachmentStatusDPU) (int, string, error) {
	if nqn == "" {
		return 0, "", errSubsystemNQNRequired
	}

	nsid := volumeNSID
	var uuidStr string
	if recorded := dpuStatus.PrimaryPCIDevice().BdevAttrs; recorded.NVMeNsID > 0 && recorded.NVMeUUID != "" {
		nsid = int(recorded.NVMeNsID)
		uuidStr = recorded.NVMeUUID
	} else {
		uuidStr = uuid.Must(uuid.NewRandom()).String()
	}

	params := map[string]interface{}{
		"bdev_type": "spdk",
		"nqn":       nqn,
		"nsid":      nsid,
		"uuid":      uuidStr,
		"bdev_name": crdDeviceName,
	}

	result, err := client.Call("nvme_namespace_create", params)

	if err != nil {
		return 0, "", fmt.Errorf("RPC call failed: %v", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("Namespace created successfully: %s", string(resultBytes))

	return nsid, uuidStr, nil
}

// NvmeControllerCreate creates a new NVMe controller in the subsystem identified
// by nqn, on the function selectNVMeFunction picks, and returns the controller
// ID and that function. A new static function is picked on pciLink, or on any
// link when pciLink is anyPCILink.
func NvmeControllerCreate(client JSONRPCClient, nqn string, emulationFunctions EmulationFunctionListResponse,
	dpuStatus snapstoragev1.VolumeAttachmentStatusDPU, parameters map[string]string, functionType string,
	pciLink int) (string, nvmeFunction, error) {
	if nqn == "" {
		return "", nvmeFunction{}, errSubsystemNQNRequired
	}

	function, err := selectNVMeFunction(emulationFunctions, dpuStatus, parameters, functionType, pciLink)
	if err != nil {
		return "", nvmeFunction{}, err
	}

	params := getControllerParams(nqn, function, parameters)
	klog.Infof("Creating controller with params: %v", params)

	result, err := client.Call("nvme_controller_create", params)
	if err != nil {
		return "", nvmeFunction{}, fmt.Errorf("failed to create controller: %v", err)
	}

	ctrlID, ok := result.(map[string]interface{})["ctrl_id"].(string)
	if !ok {
		klog.Errorf("ctrl_id not found or not a string in response")
		return "", nvmeFunction{}, fmt.Errorf("ctrl_id not found or not a string in response")
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("Controller created successfully: %s", string(resultBytes))

	return ctrlID, function, nil
}

// NvmeControllerAttachNs attaches a namespace to a controller
func NvmeControllerAttachNs(client JSONRPCClient, ctrlID string, nsid int) error {
	params := map[string]interface{}{
		"nsid":    nsid,
		"ctrl_id": ctrlID,
	}

	result, err := client.Call("nvme_controller_attach_ns", params)
	if err != nil {
		return fmt.Errorf("failed to attach namespace: %v", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("Namespace attached successfully: %s", string(resultBytes))

	return nil
}

// NvmeControllerResume resumes a controller
func NvmeControllerResume(client JSONRPCClient, ctrlID string) error {
	// Prepare parameters
	params := map[string]interface{}{
		"ctrl_id": ctrlID,
	}

	result, err := client.Call("nvme_controller_resume", params)
	if err != nil {
		return fmt.Errorf("failed to resume controller: %v", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("Controller resumed successfully: %s", string(resultBytes))

	return nil
}

// NvmeFunctionCreate creates (attaches/plugs) an NVMe device in POWER_OFF state (not visible to host yet)
// on pciLink, or on the link SNAP picks when pciLink is anyPCILink.
func NvmeFunctionCreate(client JSONRPCClient, pciLink int) (string, error) {
	var params map[string]interface{}
	if pciLink != anyPCILink {
		params = map[string]interface{}{"host_number": pciLink}
	}

	result, err := client.Call("nvme_function_create", params)
	if err != nil {
		return "", fmt.Errorf("failed to create NVMe function: %v", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("NVMe function created successfully: %s", string(resultBytes))

	resultMap, ok := result.(map[string]interface{})
	if !ok {
		return "", fmt.Errorf("unexpected response format")
	}

	vuid, ok := resultMap["vuid"].(string)
	if !ok {
		return "", fmt.Errorf("vuid not found or not a string in response")
	}

	return vuid, nil
}

// NvmeControllerHotplug hot-plugs an NVMe controller to make it visible to the host PCI subsystem
func NvmeControllerHotplug(client JSONRPCClient, ctrlID string) error {
	params := map[string]interface{}{
		"ctrl_id":       ctrlID,
		"wait_for_done": true,
	}

	result, err := client.Call("nvme_controller_hotplug", params)
	if err != nil {
		return fmt.Errorf("failed to hotplug controller: %v", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("Controller hotplugged successfully: %s", string(resultBytes))

	return nil
}

// NvmeControllerHotunplug hot-unplugs an NVMe controller to make it not visible to the host PCI subsystem
func NvmeControllerHotunplug(client JSONRPCClient, ctrlID string) error {
	params := map[string]interface{}{
		"ctrl_id":       ctrlID,
		"wait_for_done": true,
	}

	result, err := client.Call("nvme_controller_hotunplug", params)
	if err != nil {
		return fmt.Errorf("failed to hotunplug controller: %v", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("Controller hotunplugged successfully: %s", string(resultBytes))

	return nil
}

// NvmeFunctionDestroy destroys (detaches/unplugs) an NVMe device
func NvmeFunctionDestroy(client JSONRPCClient, vuid string) error {
	params := map[string]interface{}{
		"vuid": vuid,
	}

	result, err := client.Call("nvme_function_destroy", params)
	if err != nil {
		return fmt.Errorf("failed to destroy NVMe function: %v", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("NVMe function destroyed successfully: %s", string(resultBytes))

	return nil
}

// NvmeControllerDestroy destroys an NVMe controller
func NvmeControllerDestroy(client JSONRPCClient, ctrlID string) error {
	params := map[string]interface{}{
		"ctrl_id": ctrlID,
		"force":   true,
	}

	result, err := client.Call("nvme_controller_destroy", params)
	if err != nil {
		return fmt.Errorf("failed to destroy controller: %v", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("Controller destroyed successfully: %s", string(resultBytes))

	return nil
}

// NvmeNamespaceDestroy destroys an NVMe namespace in the subsystem identified by
// nqn.
func NvmeNamespaceDestroy(client JSONRPCClient, nqn string, nsid int) error {
	if nqn == "" {
		return errSubsystemNQNRequired
	}

	params := map[string]interface{}{
		"nqn":  nqn,
		"nsid": nsid,
	}

	result, err := client.Call("nvme_namespace_destroy", params)
	if err != nil {
		return fmt.Errorf("failed to destroy namespace: %v", err)
	}

	resultBytes, _ := json.MarshalIndent(result, "", "  ")
	klog.Infof("Namespace destroyed successfully: %s", string(resultBytes))

	return nil
}

// NvmeControllerDetachNs detaches a namespace to a controller
func NvmeControllerDetachNs(client JSONRPCClient, ctrlID string, nsid int) error {
	params := map[string]interface{}{
		"nsid":    nsid,
		"ctrl_id": ctrlID,
	}

	result, err := client.Call("nvme_controller_detach_ns", params)
	if err != nil {
		return fmt.Errorf("failed to detach namespace: %v", err)
	}

	resultBytes, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		klog.Errorf("Failed to marshal response: %v", err)
		return fmt.Errorf("failed to marshal response: %v", err)
	}

	klog.Infof("Namespace detached successfully: %s", string(resultBytes))

	return nil
}

// nvmeFunction is an NVMe emulation function in the listing: a PF, or one of
// its VFs when vf is set. With socket direct the same PCI BDF can be listed
// once per host PCI link, so a function is identified by its VUID or by its
// controller, and its BDF is only the address the host sees it at.
type nvmeFunction struct {
	pf EmulationFunction
	vf *VF
}

// bdf returns the PCI address the host sees the function at.
func (f nvmeFunction) bdf() string {
	if f.vf != nil {
		return f.vf.PCIBDF
	}
	return f.pf.PCIBDF
}

// vuid returns the VUID SNAP identifies the function itself by.
func (f nvmeFunction) vuid() string {
	if f.vf != nil {
		return f.vf.VUID
	}
	return f.pf.VUID
}

// funcVUID returns the VUID recorded for the function. The host matches it
// against the VPD of the PF, so for a VF it is the VUID of its PF.
func (f nvmeFunction) funcVUID() string {
	return f.pf.VUID
}

// ctrlID returns the controller on the function, or "" when it has none.
func (f nvmeFunction) ctrlID() string {
	if f.vf != nil {
		return f.vf.CtrlID
	}
	return f.pf.CtrlID
}

// pciController returns the host PCI controller (link) of the function,
// counting from 1 where SNAP counts from 0. A VF is on the link of its PF.
func (f nvmeFunction) pciController() int32 {
	return pciControllerOfLink(f.pf.PCILink)
}

// findNVMeFunctionByCtrlID finds the function carrying ctrlID.
func findNVMeFunctionByCtrlID(emulationFunctions EmulationFunctionListResponse, ctrlID string) (nvmeFunction, bool) {
	if ctrlID == "" {
		return nvmeFunction{}, false
	}
	for _, pf := range emulationFunctions {
		if pf.EmulationType != NVMeProtocol {
			continue
		}
		if pf.CtrlID == ctrlID {
			return nvmeFunction{pf: pf}, true
		}
		for i := range pf.VFs {
			if pf.VFs[i].CtrlID == ctrlID {
				return nvmeFunction{pf: pf, vf: &pf.VFs[i]}, true
			}
		}
	}
	return nvmeFunction{}, false
}

// getNVMeFunctionByCtrlID finds the function carrying ctrlID. With hotplug, a
// controller on a static PF is an error; VFs are never hotplugged and are
// returned either way.
func getNVMeFunctionByCtrlID(emulationFunctions EmulationFunctionListResponse, ctrlID string, hotplug bool) (nvmeFunction, error) {
	function, found := findNVMeFunctionByCtrlID(emulationFunctions, ctrlID)
	if !found {
		return nvmeFunction{}, fmt.Errorf("no NVMe function found for controller ID %s", ctrlID)
	}
	if hotplug && function.vf == nil && !function.pf.Hotplugged {
		return nvmeFunction{}, fmt.Errorf("found non-hotplugged function with ctrl ID %s while searching for hotplugged device", ctrlID)
	}
	return function, nil
}

// findRecordedNVMeFunction finds the function a status entry records: the PF
// with funcVUID, or the VF at bdf under it. An entry without a funcVUID,
// written before the field existed, is matched by bdf alone, which fails when
// more than one PCI link lists that address.
func findRecordedNVMeFunction(emulationFunctions EmulationFunctionListResponse, funcVUID, bdf string) (nvmeFunction, bool, error) {
	var matches []nvmeFunction
	for _, pf := range emulationFunctions {
		if pf.EmulationType != NVMeProtocol || (funcVUID != "" && pf.VUID != funcVUID) {
			continue
		}
		if pf.PCIBDF == bdf || (funcVUID != "" && bdf == "") {
			matches = append(matches, nvmeFunction{pf: pf})
		}
		for i := range pf.VFs {
			if pf.VFs[i].PCIBDF == bdf {
				matches = append(matches, nvmeFunction{pf: pf, vf: &pf.VFs[i]})
			}
		}
	}
	switch len(matches) {
	case 0:
		return nvmeFunction{}, false, nil
	case 1:
		return matches[0], true, nil
	default:
		return nvmeFunction{}, false, fmt.Errorf("NVMe function at PCI address %s (VUID %q) is listed %d times, on more than one PCI link",
			bdf, funcVUID, len(matches))
	}
}

// checkControllerMatchesSpec fails when the function holding ctrlID is not the
// one the attachment asks for, so a controller left behind under another spec is
// never adopted. A hotplug attachment always sits on a hotplugged PF; a static
// one sits on a static PF for "pf" and on a VF otherwise, as getPCI picks them.
func checkControllerMatchesSpec(ctrlID string, emulationFunctions EmulationFunctionListResponse,
	functionType string, hotplug bool, pciLink int) error {
	for _, pf := range emulationFunctions {
		if pf.EmulationType != NVMeProtocol {
			continue
		}

		onVF := false
		if pf.CtrlID != ctrlID {
			for _, vf := range pf.VFs {
				if vf.CtrlID == ctrlID {
					onVF = true
					break
				}
			}
			if !onVF {
				continue
			}
		}

		wantVF := !hotplug && functionType != "pf"
		if onVF != wantVF || pf.Hotplugged != hotplug || (pciLink != anyPCILink && pf.PCILink != pciLink) {
			return fmt.Errorf("existing controller %s is on %s (hotplugged=%t, PCI controller %d) but the attachment asks for %s (hotplugged=%t, PCI controller %s); detach the attachment that created it first",
				ctrlID, functionKind(onVF), pf.Hotplugged, pciControllerOfLink(pf.PCILink), functionKind(wantVF), hotplug, pciControllerString(pciLink))
		}
		return nil
	}
	return fmt.Errorf("no NVMe function found for controller %s", ctrlID)
}

// checkFunctionOnPCILink fails when a function selectNVMeFunction took from the
// status or from a persisted VUID is not on pciLink, since neither goes through
// the link filter of the selectors.
func checkFunctionOnPCILink(function nvmeFunction, pciLink int) error {
	if pciLink == anyPCILink || function.pf.PCILink == pciLink {
		return nil
	}
	return fmt.Errorf("%w: NVMe function %s (VUID %q) is on PCI controller %d but the attachment asks for PCI controller %d",
		ErrPCILinkMismatch, function.bdf(), function.vuid(), function.pciController(), pciControllerOfLink(pciLink))
}

// checkPCILinkExists fails when no NVMe PF, static or hotplugged, is listed on
// pciLink, so the selectors could never find a function there. VFs are listed
// under their PF and share its link.
func checkPCILinkExists(emulationFunctions EmulationFunctionListResponse, pciLink int) error {
	if pciLink == anyPCILink {
		return nil
	}
	links := []int32{}
	for _, pf := range emulationFunctions {
		if pf.EmulationType != NVMeProtocol {
			continue
		}
		if pf.PCILink == pciLink {
			return nil
		}
		if link := pciControllerOfLink(pf.PCILink); !slices.Contains(links, link) {
			links = append(links, link)
		}
	}
	slices.Sort(links)
	return fmt.Errorf("%w: PCI link %d is not available, the DPU has NVMe functions only on PCI links %v",
		ErrPCILinkMismatch, pciControllerOfLink(pciLink), links)
}

// functionKind returns "a VF" or "a PF" for use in error messages.
func functionKind(vf bool) string {
	if vf {
		return "a VF"
	}
	return "a PF"
}

// pciControllerOfLink returns the host PCI controller of a SNAP PCI link,
// counting from 1 as pciControllers does where SNAP counts from 0.
func pciControllerOfLink(pciLink int) int32 {
	return int32(pciLink) + 1
}

// pciControllerString returns the PCI controller of pciLink as text for error
// messages, or "any" when the attachment does not pin a link.
func pciControllerString(pciLink int) string {
	if pciLink == anyPCILink {
		return "any"
	}
	return strconv.Itoa(int(pciControllerOfLink(pciLink)))
}

// getNamespaceByDeviceName retrieves the namespace ID (NSID) and UUID associated with a given block device name.
// Returns an NSID of -1 when no namespace matches the device.
// The owning NQN is returned alongside the namespace so callers can address it
// without assuming which subsystem it lives in. A volume attached before the
// driver moved to a subsystem per volume is still found in the shared subsystem.
func getNamespaceByDeviceName(deviceName string, subsystems NvmeSubsystemListResponse) (string, int, string) {
	for _, subsystem := range subsystems {
		for _, ns := range subsystem.Namespaces {
			if ns.Bdev == deviceName {
				klog.Infof("Namespace found for device %s: NQN=%s, NSID=%d, UUID=%s",
					deviceName, subsystem.NQN, ns.NSID, ns.UUID)
				return subsystem.NQN, ns.NSID, ns.UUID
			}
		}
	}

	klog.Infof("No namespace found for device %s", deviceName)
	return "", -1, ""
}

// checkNamespaceAttached checks if the namespace exists and if it is attached to the specified controller.
// Returns: namespaceExists (true if nsid is found in the nqn subsystem), attachedToCtrl (true if that namespace is attached to ctrlID).
//
// The search is scoped to a single subsystem: every volume now owns a subsystem
// and its namespace sits at the same ID, so an NSID on its own no longer
// identifies a namespace.
func checkNamespaceAttached(nqn string, nsid int, ctrlID string, subsystems NvmeSubsystemListResponse) (namespaceExists bool, attachedToCtrl bool) {
	namespaceExists = false
	attachedToCtrl = false

	for _, subsystem := range subsystems {
		if subsystem.NQN != nqn {
			continue
		}
		for _, ns := range subsystem.Namespaces {
			if ns.NSID != nsid {
				continue
			}
			namespaceExists = true

			// Found matching namespace, now check if it's attached to the controller
			for _, ctrl := range ns.Controllers {
				ctrlMap, ok := ctrl.(map[string]interface{})
				if !ok {
					continue
				}

				attachedCtrlID, exists := ctrlMap["ctrl_id"].(string)
				if !exists {
					continue
				}
				if attachedCtrlID == ctrlID {
					attachedToCtrl = true
					return namespaceExists, attachedToCtrl
				}
			}
			return namespaceExists, attachedToCtrl
		}
	}

	return namespaceExists, attachedToCtrl
}

// getCtrlByDeviceName retrieves the controller ID associated with a given block device name
func getCtrlByDeviceName(deviceName string, subsystems NvmeSubsystemListResponse) string {
	for _, subsystem := range subsystems {
		for _, ns := range subsystem.Namespaces {
			if ns.Bdev != deviceName {
				continue
			}
			for _, ctrl := range ns.Controllers {
				ctrlMap, ok := ctrl.(map[string]interface{})
				if !ok {
					continue
				}
				ctrlID, exists := ctrlMap["ctrl_id"].(string)
				if !exists {
					continue
				}
				klog.Infof("Controller found for device %s: CtrlID=%s", deviceName, ctrlID)
				return ctrlID
			}
		}
	}

	klog.Infof("No controller found for device %s", deviceName)
	return ""
}

// isControllerAttachedToNamespace checks if a controller is already attached to a namespace.
//
// Like checkNamespaceAttached, the namespace is identified by subsystem and NSID
// together, because the same NSID now appears in every volume's subsystem.
func isControllerAttachedToNamespace(ctrlID string, nqn string, nsid int, subsystems NvmeSubsystemListResponse) bool {
	for _, subsystem := range subsystems {
		if subsystem.NQN != nqn {
			continue
		}
		for _, ns := range subsystem.Namespaces {
			if ns.NSID != nsid {
				continue
			}

			// Found the namespace, now check if the controller is attached
			for _, ctrl := range ns.Controllers {
				ctrlMap, ok := ctrl.(map[string]interface{})
				if !ok {
					continue
				}

				attachedCtrlID, exists := ctrlMap["ctrl_id"].(string)
				if !exists {
					continue
				}

				if attachedCtrlID == ctrlID {
					return true
				}
			}
			return false
		}
	}
	return false
}

// controllerSubsystemNQN returns the NQN of the subsystem holding ctrlID, or an
// empty string when no subsystem in the listing claims it.
func controllerSubsystemNQN(ctrlID string, subsystems NvmeSubsystemListResponse) string {
	for _, subsystem := range subsystems {
		for _, ctrl := range subsystem.Controllers {
			ctrlMap, ok := ctrl.(map[string]interface{})
			if !ok {
				continue
			}

			subsystemCtrlID, exists := ctrlMap["ctrl_id"].(string)
			if !exists {
				continue
			}

			if subsystemCtrlID == ctrlID {
				return subsystem.NQN
			}
		}
	}
	return ""
}

// resolveOwnedController returns the controller to tear down for deviceName,
// along with the function it actually sits on. The function is the one the
// status records by funcVUID and pciAddr, unless its controller belongs to
// another subsystem. Otherwise the controller of the device's namespace is
// used, so an attachment that failed before its PCI address was recorded can
// still be torn down; found is false when no function could be resolved.
func resolveOwnedController(deviceName string, nqn string, pciAddr string, funcVUID string,
	subsystems NvmeSubsystemListResponse, emulationFunctions EmulationFunctionListResponse,
) (ctrlID string, function nvmeFunction, found bool) {
	if pciAddr != "" {
		function, found, err := findRecordedNVMeFunction(emulationFunctions, funcVUID, pciAddr)
		switch {
		case err != nil:
			klog.Errorf("Cannot tell the recorded function of device %s apart, using the controller of the device: %v",
				deviceName, err)
		case !found:
			klog.Infof("No NVMe function is listed at recorded PCI address %s, using the controller of device %s",
				pciAddr, deviceName)
		default:
			// Only proven foreign ownership makes the recorded controller untouchable.
			// An empty ctrlID means the function carries no controller and so belongs
			// to nobody, and an owner the listing does not report leaves the function
			// as trustworthy as it was before.
			ctrlID = function.ctrlID()
			owner := controllerSubsystemNQN(ctrlID, subsystems)
			if ctrlID == "" || owner == "" || owner == nqn {
				return ctrlID, function, true
			}
			klog.Infof("Controller %s at recorded PCI address %s belongs to subsystem %s, not %s, leaving it to its owner",
				ctrlID, pciAddr, owner, nqn)
		}
	}

	ctrlID = getCtrlByDeviceName(deviceName, subsystems)
	if ctrlID == "" {
		return "", nvmeFunction{}, false
	}

	function, found = findNVMeFunctionByCtrlID(emulationFunctions, ctrlID)
	if !found {
		klog.Errorf("No NVMe function for controller %s of device %s", ctrlID, deviceName)
	}
	return ctrlID, function, found
}

// getVUIDByCtrlID retrieves the emulated function VUID for a controller ID.
// For VFs this returns the parent PF VUID.
func getVUIDByCtrlID(ctrlID string, emulationFunctions EmulationFunctionListResponse, hotplug bool) (string, error) {
	function, err := getNVMeFunctionByCtrlID(emulationFunctions, ctrlID, hotplug)
	if err != nil {
		return "", err
	}
	if function.funcVUID() == "" {
		return "", fmt.Errorf("VUID is empty for the NVMe PF of controller %s", ctrlID)
	}
	return function.funcVUID(), nil
}

// isFreeHotplugFunction reports whether vuid names a hotplugged NVMe function
// that has no controller.
func isFreeHotplugFunction(vuid string, emulationFunctions EmulationFunctionListResponse) bool {
	for _, emFunc := range emulationFunctions {
		if emFunc.EmulationType == NVMeProtocol && emFunc.Hotplugged && emFunc.VUID == vuid {
			return emFunc.CtrlID == ""
		}
	}
	return false
}

// findHotplugNVMeFunction finds the hotplugged NVMe PF with vuid.
func findHotplugNVMeFunction(emulationFunctions EmulationFunctionListResponse, vuid string) (nvmeFunction, error) {
	for _, emFunc := range emulationFunctions {
		if emFunc.EmulationType == NVMeProtocol && emFunc.Hotplugged && emFunc.VUID == vuid {
			return nvmeFunction{pf: emFunc}, nil
		}
	}
	return nvmeFunction{}, fmt.Errorf("no device found with VUID %s", vuid)
}

// anyPCILink disables PCI link filtering in the function selectors.
const anyPCILink = -1

// selectStaticPF finds first available NVMe Physical Function without a controller
// on pciLink, or on any link when pciLink is anyPCILink.
func selectStaticPF(emulationFunctions EmulationFunctionListResponse, pciLink int) (nvmeFunction, error) {
	for _, emFunc := range emulationFunctions {
		if emFunc.EmulationType == NVMeProtocol && !emFunc.Hotplugged && emFunc.CtrlID == "" &&
			(pciLink == anyPCILink || emFunc.PCILink == pciLink) {
			return nvmeFunction{pf: emFunc}, nil
		}
	}
	return nvmeFunction{}, fmt.Errorf("no available pci bdf found for pf")
}

// selectVF finds first available NVMe Virtual Function without a controller
// whose parent PF is static and on pciLink, or on any link when pciLink is
// anyPCILink.
func selectVF(emulationFunctions EmulationFunctionListResponse, pciLink int) (nvmeFunction, error) {
	for _, emFunc := range emulationFunctions {
		if emFunc.EmulationType != NVMeProtocol || emFunc.Hotplugged ||
			(pciLink != anyPCILink && emFunc.PCILink != pciLink) {
			continue
		}
		for i := range emFunc.VFs {
			if emFunc.VFs[i].CtrlID == "" {
				return nvmeFunction{pf: emFunc, vf: &emFunc.VFs[i]}, nil
			}
		}
	}
	return nvmeFunction{}, fmt.Errorf("no available pci bdf found for vf")
}

// selectNVMeFunction selects the function to create a controller on, based on
// the following priority:
// 1. The function the DPU status records, found by its funcVUID and PCI address
// 2. The hotplugged function with the VUID parameter (fails if not found)
// 3. For PF: the first available NVMe PF without a controller
// 4. For VF: the first available NVMe VF without a controller
// Steps 1 and 2 fail when the function is not on pciLink; steps 3 and 4 only
// consider functions on pciLink and fail when the DPU has none on it.
func selectNVMeFunction(emulationFunctions EmulationFunctionListResponse, dpuStatus snapstoragev1.VolumeAttachmentStatusDPU,
	parameters map[string]string, functionType string, pciLink int) (nvmeFunction, error) {
	if recorded := dpuStatus.PrimaryPCIDevice(); recorded.PCIDeviceAddress != "" {
		function, found, err := findRecordedNVMeFunction(emulationFunctions, recorded.FuncVUID, recorded.PCIDeviceAddress)
		if err != nil {
			return nvmeFunction{}, err
		}
		if !found {
			return nvmeFunction{}, fmt.Errorf("recorded NVMe function at PCI address %s (VUID %q) is not listed",
				recorded.PCIDeviceAddress, recorded.FuncVUID)
		}
		if err := checkFunctionOnPCILink(function, pciLink); err != nil {
			return nvmeFunction{}, err
		}
		return function, nil
	}

	if vuid := parameters["vuid"]; vuid != "" {
		function, err := findHotplugNVMeFunction(emulationFunctions, vuid)
		if err != nil {
			return nvmeFunction{}, err
		}
		if err := checkFunctionOnPCILink(function, pciLink); err != nil {
			return nvmeFunction{}, err
		}
		return function, nil
	}

	if err := checkPCILinkExists(emulationFunctions, pciLink); err != nil {
		return nvmeFunction{}, err
	}

	if functionType == "pf" {
		return selectStaticPF(emulationFunctions, pciLink)
	}

	// Handle VF case
	return selectVF(emulationFunctions, pciLink)
}

// convertStringMapToInterfaceMap converts a map[string]string to map[string]interface{}
func convertStringMapToInterfaceMap(input map[string]string) map[string]interface{} {
	result := make(map[string]interface{})
	for key, value := range input {
		if intVal, err := strconv.Atoi(value); err == nil {
			result[key] = intVal
			continue
		}
		if boolVal, err := strconv.ParseBool(value); err == nil {
			result[key] = boolVal
			continue
		}
		result[key] = value
	}
	return result
}

// getControllerParams builds the parameters for a controller creation request
// on function. The function is named by its own VUID, since with socket direct
// its PCI BDF can be listed on both links; the BDF is only sent for a function
// SNAP lists without a VUID.
func getControllerParams(nqn string, function nvmeFunction, parameters map[string]string) map[string]interface{} {
	params := convertStringMapToInterfaceMap(parameters)

	params["nqn"] = nqn
	params["suspended"] = true

	delete(params, "vuid")
	delete(params, "pci_bdf")
	if vuid := function.vuid(); vuid != "" {
		params["vuid"] = vuid
	} else {
		params["pci_bdf"] = function.bdf()
	}

	return params
}
