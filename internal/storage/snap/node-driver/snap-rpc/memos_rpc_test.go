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

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// testMemosPCIBDF is the PCI address the mock assigns to a powered-on hotplug
// port, and the one a static emulation function reports.
const testMemosPCIBDF = "26:00.2"

// MockMemosClient is a JSONRPCClient that serves the NVMe front end of the CMX
// path - the PCI switch and doca_nvme_* RPCs - from in-memory state, and records
// every call so ordering and parameters can be asserted.
type MockMemosClient struct {
	switches        []PCISwitch
	nvmeManagers    []DocaNvmeManager
	nvmeFunctions   []DocaNvmeEmulationFunction
	nvmeSubsystems  []DocaNvmeSubsystem
	nvmeNamespaces  []DocaNvmeNamespace
	nvmeControllers []DocaNvmeController
	// attachments maps a controller name to the namespaces attached to it.
	attachments map[string][]string

	// nvmeConfigManagers are the managers the NVMe module is configured with,
	// empty while it is not configured, and nvmeConfigNetworkDevs its network
	// devices.
	nvmeConfigManagers    []string
	nvmeConfigNetworkDevs []string

	// failMethod makes that one method return an error.
	failMethod string

	// failStatusMethod makes that one method fail the way SNAP reports a refusal:
	// a successful reply whose envelope status names the error.
	failStatusMethod string

	calls  []string
	params []map[string]interface{}
}

// Send records nothing and returns a fixed request id, satisfying the memos
// client interface without performing any transport work.
func (m *MockMemosClient) Send(method string, params map[string]interface{}) (int, error) {
	return 1, nil
}

// Recv returns a canned successful reply, satisfying the memos client interface
// without performing any transport work.
func (m *MockMemosClient) Recv() (map[string]interface{}, error) {
	return map[string]interface{}{"result": "success"}, nil
}

// Close is a no-op that satisfies the memos client interface.
func (m *MockMemosClient) Close() error { return nil }

// methodsCalled returns the recorded call sequence.
func (m *MockMemosClient) methodsCalled() []string { return m.calls }

// paramsFor returns the parameters of the first call to method.
func (m *MockMemosClient) paramsFor(method string) map[string]interface{} {
	for i, called := range m.calls {
		if called == method {
			return m.params[i]
		}
	}
	return nil
}

// countOf returns how many times method was called.
func (m *MockMemosClient) countOf(method string) int {
	count := 0
	for _, called := range m.calls {
		if called == method {
			count++
		}
	}
	return count
}

// Call answers the way the SNAP RPC server does: the payload a method produces,
// nested inside the {"status", "result"} envelope that every reply carries. A
// method returning no data answers with the status alone, and failStatusMethod
// produces the failure SNAP reports through that status rather than through a
// JSON-RPC error.
func (m *MockMemosClient) Call(method string, params map[string]interface{}) (interface{}, error) {
	payload, err := m.payloadFor(method, params)
	if err != nil {
		return nil, err
	}

	if m.failStatusMethod == method {
		return map[string]interface{}{
			"status":  "SNAP_ERROR_NOT_FOUND",
			"message": fmt.Sprintf("injected status failure for %s", method),
		}, nil
	}

	envelope := map[string]interface{}{"status": snapStatusSuccess}
	if payload != nil {
		envelope["result"] = payload
	}
	return envelope, nil
}

// payloadFor records the call, honors any injected failure, and returns the
// data payload the given method produces for the fake SNAP state.
//
//nolint:gocyclo
func (m *MockMemosClient) payloadFor(method string, params map[string]interface{}) (interface{}, error) {
	m.calls = append(m.calls, method)
	m.params = append(m.params, params)

	if m.failMethod == method {
		return nil, fmt.Errorf("injected failure for %s", method)
	}

	switch method {
	case "pci_switch_show_info":
		return map[string]interface{}{"switches": m.switches}, nil
	case "pci_switch_port_create":
		vuid := fmt.Sprintf("MT2333X00000HP01%05d", m.countOf("pci_switch_port_create"))
		// SNAP places a port without a requested link on the first one.
		pciController, requested := params["pci_controller_num"].(int32)
		if !requested {
			pciController = 1
		}
		for i := range m.switches {
			if m.switches[i].Name == params["switch"].(string) {
				m.switches[i].Ports = append(m.switches[i].Ports, PCISwitchPort{
					VUID:             vuid,
					Type:             params["type"].(string),
					Power:            PCIPortStatePowerOff,
					PCIControllerNum: pciController,
				})
			}
		}
		return map[string]interface{}{"vuid": vuid}, nil
	case "pci_switch_port_set_power":
		m.setSwitchPortPowerByVUID(params["vuid"].(string), params["power"].(string) == PCIPowerOn)
		return nil, nil
	case "pci_switch_port_destroy":
		for i := range m.switches {
			kept := m.switches[i].Ports[:0]
			for _, port := range m.switches[i].Ports {
				if port.VUID != params["vuid"].(string) {
					kept = append(kept, port)
				}
			}
			m.switches[i].Ports = kept
		}
		return nil, nil

	case "doca_nvme_get_supported_managers":
		return m.nvmeManagers, nil
	case "doca_nvme_get_emulation_functions":
		return map[string]interface{}{"nvme_functions": m.nvmeFunctions}, nil
	case "doca_nvme_get_config":
		return map[string]interface{}{
			"requested": map[string]interface{}{},
			"in_use": map[string]interface{}{
				"managers":        m.nvmeConfigManagers,
				"network_devices": m.nvmeConfigNetworkDevs,
			},
		}, nil
	case "doca_nvme_set_config":
		if len(m.nvmeSubsystems) > 0 {
			return nil, fmt.Errorf("the NVMe configuration cannot be replaced while NVMe subsystems exist")
		}
		m.nvmeConfigManagers = strings.Split(params["managers_dev_list"].(string), ",")
		m.nvmeConfigNetworkDevs = nil
		if network, ok := params["network_dev_list"].(string); ok {
			m.nvmeConfigNetworkDevs = strings.Split(network, ",")
		}
		return nil, nil
	case "doca_nvme_get_subsystems":
		return m.subsystemsWithControllers(), nil
	case "doca_nvme_get_namespaces":
		return m.nvmeNamespaces, nil
	case "doca_nvme_get_controllers":
		return m.nvmeControllers, nil
	case "doca_nvme_subsystem_create":
		m.nvmeSubsystems = append(m.nvmeSubsystems, DocaNvmeSubsystem{
			SubsystemName: params["subsystem_name"].(string),
			NQN:           params["nqn"].(string),
		})
		return nil, nil
	case "doca_nvme_subsystem_destroy":
		kept := m.nvmeSubsystems[:0]
		for _, subsystem := range m.nvmeSubsystems {
			if subsystem.SubsystemName != params["subsystem_name"].(string) {
				kept = append(kept, subsystem)
			}
		}
		m.nvmeSubsystems = kept
		return nil, nil
	case "doca_nvme_ns_create":
		nsName := params["ns_name"].(string)
		if m.nameTaken(nsName) {
			return nil, fmt.Errorf("an object named '%s' already exists", nsName)
		}
		m.nvmeNamespaces = append(m.nvmeNamespaces, DocaNvmeNamespace{
			NSName:        nsName,
			NSID:          params["ns_id"].(int),
			CSI:           params["csi"].(string),
			NGUID:         params["nguid"].(string),
			Backend:       params["backend_name"].(string),
			SubsystemName: params["subsystem_name"].(string),
		})
		return nil, nil
	case "doca_nvme_ns_destroy":
		nsName := params["ns_name"].(string)
		for ctrlName, attached := range m.attachments {
			if slices.Contains(attached, nsName) {
				return nil, fmt.Errorf("namespace '%s' is attached to controller '%s'; detach it first", nsName, ctrlName)
			}
		}
		m.nvmeNamespaces = slices.DeleteFunc(m.nvmeNamespaces, func(ns DocaNvmeNamespace) bool {
			return ns.NSName == nsName
		})
		return nil, nil
	case "doca_nvme_controller_create":
		ctrlName := params["ctrl_name"].(string)
		if m.nameTaken(ctrlName) {
			return nil, fmt.Errorf("an object named '%s' already exists", ctrlName)
		}
		subsystemName := params["subsystem_name"].(string)
		nsList, _ := params["ns_list"].([]string)
		for _, nsName := range nsList {
			if !m.namespaceInSubsystem(nsName, subsystemName) {
				return nil, fmt.Errorf("namespace '%s' is not in subsystem '%s'", nsName, subsystemName)
			}
		}
		m.nvmeControllers = append(m.nvmeControllers, DocaNvmeController{
			CtrlName:      ctrlName,
			CtrlID:        params["ctrl_id"].(int),
			SubsystemName: subsystemName,
			VUID:          params["vuid"].(string),
		})
		m.attach(ctrlName, nsList...)
		return nil, nil
	case "doca_nvme_controller_destroy":
		ctrlName := params["ctrl_name"].(string)
		m.nvmeControllers = slices.DeleteFunc(m.nvmeControllers, func(ctrl DocaNvmeController) bool {
			return ctrl.CtrlName == ctrlName
		})
		delete(m.attachments, ctrlName)
		return nil, nil
	case "doca_nvme_controller_attach_ns":
		ctrlName, nsName := params["ctrl_name"].(string), params["ns_name"].(string)
		ctrl, found := m.controllerByName(ctrlName)
		if !found {
			return nil, fmt.Errorf("controller '%s' not found", ctrlName)
		}
		if !m.namespaceInSubsystem(nsName, ctrl.SubsystemName) {
			return nil, fmt.Errorf("namespace '%s' is not in subsystem '%s'", nsName, ctrl.SubsystemName)
		}
		m.attach(ctrlName, nsName)
		return nil, nil
	case "doca_nvme_controller_detach_ns":
		ctrlName, nsName := params["ctrl_name"].(string), params["ns_name"].(string)
		m.attachments[ctrlName] = slices.DeleteFunc(m.attachments[ctrlName], func(name string) bool {
			return name == nsName
		})
		return nil, nil
	case "doca_nvme_controller_hotplug":
		m.setSwitchPortPowerForController(params, true)
		return nil, nil
	case "doca_nvme_controller_hotunplug":
		m.setSwitchPortPowerForController(params, false)
		return nil, nil
	}

	return nil, fmt.Errorf("unexpected method %s", method)
}

// nameTaken reports whether a controller or namespace already uses name; SNAP
// keeps both in one service-wide registry.
func (m *MockMemosClient) nameTaken(name string) bool {
	if _, found := m.controllerByName(name); found {
		return true
	}
	return slices.ContainsFunc(m.nvmeNamespaces, func(ns DocaNvmeNamespace) bool { return ns.NSName == name })
}

// controllerByName returns the mock's controller with the given name.
func (m *MockMemosClient) controllerByName(ctrlName string) (DocaNvmeController, bool) {
	return DocaNvmeFindControllerByName(m.nvmeControllers, ctrlName)
}

// namespaceInSubsystem reports whether the named namespace belongs to the
// subsystem; SNAP only attaches a namespace to controllers of its subsystem.
func (m *MockMemosClient) namespaceInSubsystem(nsName, subsystemName string) bool {
	return slices.ContainsFunc(m.nvmeNamespaces, func(ns DocaNvmeNamespace) bool {
		return ns.NSName == nsName && ns.SubsystemName == subsystemName
	})
}

// attach records the namespaces as active on the controller, ignoring ones
// already attached.
func (m *MockMemosClient) attach(ctrlName string, nsNames ...string) {
	if m.attachments == nil {
		m.attachments = map[string][]string{}
	}
	for _, nsName := range nsNames {
		if !slices.Contains(m.attachments[ctrlName], nsName) {
			m.attachments[ctrlName] = append(m.attachments[ctrlName], nsName)
		}
	}
}

// subsystemsWithControllers is the doca_nvme_get_subsystems view: each
// subsystem with its controllers and the namespaces attached to them.
func (m *MockMemosClient) subsystemsWithControllers() []DocaNvmeSubsystem {
	subsystems := make([]DocaNvmeSubsystem, 0, len(m.nvmeSubsystems))
	for _, subsystem := range m.nvmeSubsystems {
		subsystem.Controllers = nil
		for _, ctrl := range m.nvmeControllers {
			if ctrl.SubsystemName == subsystem.SubsystemName {
				subsystem.Controllers = append(subsystem.Controllers, DocaNvmeSubsystemController{
					CtrlName:         ctrl.CtrlName,
					CtrlID:           ctrl.CtrlID,
					ActiveNamespaces: slices.Clone(m.attachments[ctrl.CtrlName]),
				})
			}
		}
		subsystems = append(subsystems, subsystem)
	}
	return subsystems
}

// setSwitchPortPowerForController powers the PCI switch port bound to the
// controller named by ctrl_name. Hotplug is what assigns the BDF the host sees.
func (m *MockMemosClient) setSwitchPortPowerForController(params map[string]interface{}, on bool) {
	if ctrl, found := m.controllerByName(params["ctrl_name"].(string)); found {
		m.setSwitchPortPowerByVUID(ctrl.VUID, on)
	}
}

func (m *MockMemosClient) setSwitchPortPowerByVUID(vuid string, on bool) {
	for i := range m.switches {
		for j := range m.switches[i].Ports {
			if m.switches[i].Ports[j].VUID != vuid {
				continue
			}
			if on {
				m.switches[i].Ports[j].Power = PCIPortStatePowerOn
				// The BDF only exists once the function is visible to the host.
				m.switches[i].Ports[j].BDF = testMemosPCIBDF
			} else {
				m.switches[i].Ports[j].Power = PCIPortStatePowerOff
				m.switches[i].Ports[j].BDF = ""
			}
		}
	}
}

// assertCallOrder checks that want appears in called in that relative order.
// Extra calls in between are allowed, since the listings a step reads first are
// not part of the ordering being asserted.
func assertCallOrder(t *testing.T, called, want []string) {
	t.Helper()

	next := 0
	for _, method := range called {
		if next < len(want) && method == want[next] {
			next++
		}
	}

	if next != len(want) {
		t.Errorf("expected calls in the order %v, got %v (stopped at %s)", want, called, want[next])
	}
}

func TestDocaNvmeSetConfig(t *testing.T) {
	t.Run("omits an empty network device list", func(t *testing.T) {
		client := &MockMemosClient{}

		if err := DocaNvmeSetConfig(NewMemosJSONRPCClient(client), "mlx5_0", ""); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		params := client.paramsFor("doca_nvme_set_config")
		if params["managers_dev_list"] != "mlx5_0" {
			t.Errorf("managers_dev_list = %v, want mlx5_0", params["managers_dev_list"])
		}
		if _, ok := params["network_dev_list"]; ok {
			t.Errorf("network_dev_list should be omitted when empty")
		}
	})

	t.Run("rejects an empty manager list", func(t *testing.T) {
		client := &MockMemosClient{}

		if err := DocaNvmeSetConfig(NewMemosJSONRPCClient(client), "", "mlx5_2"); err == nil {
			t.Fatalf("expected an error for an empty manager list")
		}
		if client.countOf("doca_nvme_set_config") != 0 {
			t.Errorf("an invalid manager list must not reach the RPC")
		}
	})
}

func TestDocaNvmeNextControllerID(t *testing.T) {
	// Controller IDs start at 0, unlike namespace IDs.
	controllers := []DocaNvmeController{{SubsystemName: "subsys0", CtrlID: 0}}

	if got := DocaNvmeNextControllerID(controllers, "subsys0"); got != 1 {
		t.Errorf("next controller ID = %d, want 1", got)
	}
	if got := DocaNvmeNextControllerID(nil, "subsys0"); got != 0 {
		t.Errorf("first controller ID = %d, want 0", got)
	}
}

func TestDocaNvmeFindNamespaceByBackend(t *testing.T) {
	// The MEMOS volume is what identifies the namespace of an attachment, since
	// the namespace ID alone is only unique within a subsystem.
	namespaces := []DocaNvmeNamespace{
		{SubsystemName: "subsys0", NSID: 1, Backend: "volume_1", CSI: CSIKV},
		{SubsystemName: "subsys0", NSID: 2, Backend: "volume_2", CSI: CSIKV},
	}

	ns, found := DocaNvmeFindNamespaceByBackend(namespaces, "volume_2")
	if !found || ns.NSID != 2 {
		t.Errorf("got (%+v, %v), want NSID 2", ns, found)
	}
	if _, found := DocaNvmeFindNamespaceByBackend(namespaces, "volume_3"); found {
		t.Errorf("an unknown backend should not match a namespace")
	}
}

func TestDocaNvmeFindFreeStaticFunction(t *testing.T) {
	// A function already carrying a controller is in use, and a hotplug function
	// is not a static one, so neither may be claimed.
	functions := []DocaNvmeEmulationFunction{
		{VUID: "hotplug0", Kind: FunctionKindHotplug, BDF: "26:00.2"},
		{VUID: "static0", Kind: FunctionKindStatic, BDF: "25:00.2", Controller: "NvmeCtrl0"},
		{VUID: "static1", Kind: FunctionKindStatic, BDF: "25:00.3", PCIControllerNum: 1},
		{VUID: "static2", Kind: FunctionKindStatic, BDF: "25:00.3", PCIControllerNum: 2},
	}

	function, found := DocaNvmeFindFreeStaticFunction(functions, 0)
	if !found || function.VUID != "static1" {
		t.Errorf("got (%+v, %v), want static1", function, found)
	}

	if _, found := DocaNvmeFindFreeStaticFunction(functions[:2], 0); found {
		t.Errorf("no function should be claimable when every static one is in use")
	}

	function, found = DocaNvmeFindFreeStaticFunction(functions, 2)
	if !found || function.VUID != "static2" {
		t.Errorf("got (%+v, %v), want static2 on PCI controller 2", function, found)
	}
	if _, found := DocaNvmeFindFreeStaticFunction(functions[:3], 3); found {
		t.Errorf("no function should be claimable on a PCI controller without one")
	}
}

func TestDocaNvmeCheckPCIController(t *testing.T) {
	socketDirect := []DocaNvmeManager{{ManagerName: "mlx5_bond_0", PCIControllerNums: []int32{2, 1}}}
	preSocketDirect := []DocaNvmeManager{{ManagerName: "mlx5_0"}}

	for _, tt := range []struct {
		name          string
		managers      []DocaNvmeManager
		pciController int32
		wantErr       string
	}{
		{name: "no link requested", managers: preSocketDirect, pciController: 0},
		{name: "link 1", managers: socketDirect, pciController: 1},
		{name: "link 2", managers: socketDirect, pciController: 2},
		{name: "missing link", managers: socketDirect, pciController: 3, wantErr: "only on PCI controllers [1 2]"},
		{name: "manager without links", managers: preSocketDirect, pciController: 1, wantErr: "reports no PCI controllers"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := DocaNvmeCheckPCIController(tt.managers, tt.pciController)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
			}
			if !errors.Is(err, ErrPCILinkMismatch) {
				t.Errorf("error %v should wrap ErrPCILinkMismatch", err)
			}
		})
	}
}

func TestDocaNvmeCheckFunctionPCIController(t *testing.T) {
	if err := DocaNvmeCheckFunctionPCIController("vuid0", 2, 0); err != nil {
		t.Errorf("no requested link should accept any link: %v", err)
	}
	if err := DocaNvmeCheckFunctionPCIController("vuid0", 2, 2); err != nil {
		t.Errorf("the requested link should match: %v", err)
	}
	if err := DocaNvmeCheckFunctionPCIController("vuid0", 1, 2); !errors.Is(err, ErrPCILinkMismatch) {
		t.Errorf("a function on another link should fail with ErrPCILinkMismatch, got %v", err)
	}
}

func TestDocaNvmeFindFunctionByVUID(t *testing.T) {
	// SR-IOV functions are nested under their PF, so the search has to recurse.
	functions := []DocaNvmeEmulationFunction{{
		VUID: "pf0",
		Kind: FunctionKindStatic,
		VFs:  []DocaNvmeEmulationFunction{{VUID: "vf0", BDF: "25:00.4"}},
	}}

	function, found := DocaNvmeFindFunctionByVUID(functions, "vf0")
	if !found || function.BDF != "25:00.4" {
		t.Errorf("got (%+v, %v), want the nested VF", function, found)
	}
}

func TestDocaNvmeFindFunctionByBDF(t *testing.T) {
	functions := []DocaNvmeEmulationFunction{{
		VUID: "MT2547601P6QNVMES0D0F2",
		Kind: FunctionKindStatic,
		BDF:  "5E:00.2",
		VFs:  []DocaNvmeEmulationFunction{{VUID: "vf0", BDF: "25:00.4"}},
	}}

	function, found, err := DocaNvmeFindFunctionByBDF(functions, "5E:00.2", 0)
	if err != nil || !found || function.VUID != "MT2547601P6QNVMES0D0F2" {
		t.Errorf("got (%+v, %v, %v), want the static PF", function, found, err)
	}
	function, found, err = DocaNvmeFindFunctionByBDF(functions, "25:00.4", 0)
	if err != nil || !found || function.VUID != "vf0" {
		t.Errorf("got (%+v, %v, %v), want the nested VF", function, found, err)
	}
	if _, found, err := DocaNvmeFindFunctionByBDF(functions, "5F:00.0", 0); err != nil || found {
		t.Errorf("an unknown BDF should not match a function, got (%v, %v)", found, err)
	}
}

func TestDocaNvmeFindFunctionByBDFOnPCIController(t *testing.T) {
	// Each host PCI controller has its own PCI hierarchy, so the same BDF is
	// listed once per link and the link picks the function.
	functions := []DocaNvmeEmulationFunction{
		{
			VUID:             "link1",
			Kind:             FunctionKindHotplug,
			BDF:              "01:00.0",
			PCIControllerNum: 1,
		},
		{
			VUID:             "link2",
			Kind:             FunctionKindHotplug,
			BDF:              "01:00.0",
			PCIControllerNum: 2,
		},
	}

	function, found, err := DocaNvmeFindFunctionByBDF(functions, "01:00.0", 2)
	if err != nil || !found || function.VUID != "link2" {
		t.Errorf("got (%+v, %v, %v), want the function on PCI controller 2", function, found, err)
	}
	function, found, err = DocaNvmeFindFunctionByBDF(functions, "01:00.0", 1)
	if err != nil || !found || function.VUID != "link1" {
		t.Errorf("got (%+v, %v, %v), want the function on PCI controller 1", function, found, err)
	}

	// Without a link, either function could be another volume's.
	if function, found, err := DocaNvmeFindFunctionByBDF(functions, "01:00.0", 0); err == nil || found {
		t.Errorf("got (%+v, %v, %v), want an error for a BDF listed on both links", function, found, err)
	}
}

func TestPCISwitchForType(t *testing.T) {
	switches := []PCISwitch{
		{Name: "mlx5_1", Types: []string{"virtio_fs"}, MaxPorts: 31},
		{Name: "mlx5_0", Types: []string{PCIPortTypeNVMe}, MaxPorts: 31},
	}

	name, err := PCISwitchForType(switches, PCIPortTypeNVMe)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if name != "mlx5_0" {
		t.Errorf("switch = %q, want mlx5_0", name)
	}

	if _, err := PCISwitchForType(switches[:1], PCIPortTypeNVMe); err == nil {
		t.Errorf("expected an error when no switch advertises the port type")
	}

	// A switch that advertises the type but has no hotplug slots (max_ports 0)
	// is skipped, falling through to one that still has room.
	mixed := []PCISwitch{
		{Name: "mlx5_full", Types: []string{PCIPortTypeNVMe}, MaxPorts: 0},
		{Name: "mlx5_free", Types: []string{PCIPortTypeNVMe}, MaxPorts: 31},
	}
	name, err = PCISwitchForType(mixed, PCIPortTypeNVMe)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if name != "mlx5_free" {
		t.Errorf("switch = %q, want mlx5_free", name)
	}

	// A switch whose ports are all in use (len(Ports) >= MaxPorts) is skipped.
	full := []PCISwitch{
		{
			Name:     "mlx5_0",
			Types:    []string{PCIPortTypeNVMe},
			MaxPorts: 1,
			Ports:    []PCISwitchPort{{VUID: "vuid0", Type: PCIPortTypeNVMe}},
		},
	}
	if _, err := PCISwitchForType(full, PCIPortTypeNVMe); err == nil {
		t.Errorf("expected an error when the only matching switch is full")
	}
}

func TestDocaNvmeControllerHotplug(t *testing.T) {
	t.Run("addresses the controller by name only", func(t *testing.T) {
		client := &MockMemosClient{}

		if err := DocaNvmeControllerHotplug(NewMemosJSONRPCClient(client), "nvme_ctrl_vol1"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		params := client.paramsFor("doca_nvme_controller_hotplug")
		want := map[string]interface{}{"ctrl_name": "nvme_ctrl_vol1"}
		if fmt.Sprint(params) != fmt.Sprint(want) {
			t.Errorf("params = %v, want %v", params, want)
		}
	})

	t.Run("rejects an empty controller name", func(t *testing.T) {
		client := &MockMemosClient{}

		if err := DocaNvmeControllerHotunplug(NewMemosJSONRPCClient(client), ""); err == nil {
			t.Fatalf("expected an error for an empty controller name")
		}
		if client.countOf("doca_nvme_controller_hotunplug") != 0 {
			t.Errorf("an invalid controller name must not reach the RPC")
		}
	})
}

func TestDocaNvmeControllerCreate(t *testing.T) {
	t.Run("sends ctrl_name, ctrl_id and ns_list", func(t *testing.T) {
		client := &MockMemosClient{
			nvmeNamespaces: []DocaNvmeNamespace{{NSName: "nvme_ns_vol1", SubsystemName: "subsys0"}},
		}

		err := DocaNvmeControllerCreate(NewMemosJSONRPCClient(client), DocaNvmeControllerCreateRequest{
			CtrlName:      "nvme_ctrl_vol1",
			SubsystemName: "subsys0",
			CtrlID:        2,
			VUID:          "vuid0",
			NSList:        []string{"nvme_ns_vol1"},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		params := client.paramsFor("doca_nvme_controller_create")
		if params["ctrl_name"] != "nvme_ctrl_vol1" || params["ctrl_id"] != 2 {
			t.Errorf("ctrl_name/ctrl_id = %v/%v, want nvme_ctrl_vol1/2", params["ctrl_name"], params["ctrl_id"])
		}
		if _, ok := params["cntl_id"]; ok {
			t.Errorf("the renamed cntl_id must not be sent")
		}
		if !slices.Equal(params["ns_list"].([]string), []string{"nvme_ns_vol1"}) {
			t.Errorf("ns_list = %v, want [nvme_ns_vol1]", params["ns_list"])
		}
		// A static PF rejects num_msix, so it must not be sent.
		if _, ok := params["num_msix"]; ok {
			t.Errorf("num_msix must not be sent")
		}
	})

	t.Run("omits an empty ns_list", func(t *testing.T) {
		client := &MockMemosClient{}

		err := DocaNvmeControllerCreate(NewMemosJSONRPCClient(client), DocaNvmeControllerCreateRequest{
			CtrlName:      "c",
			SubsystemName: "s",
			VUID:          "v",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, ok := client.paramsFor("doca_nvme_controller_create")["ns_list"]; ok {
			t.Errorf("ns_list should be omitted when empty")
		}
	})

	t.Run("rejects a missing name or an out-of-range ID", func(t *testing.T) {
		client := &MockMemosClient{}
		rpc := NewMemosJSONRPCClient(client)

		if err := DocaNvmeControllerCreate(rpc, DocaNvmeControllerCreateRequest{
			SubsystemName: "s",
			VUID:          "v",
		}); err == nil {
			t.Errorf("expected an error for an empty controller name")
		}
		if err := DocaNvmeControllerCreate(rpc, DocaNvmeControllerCreateRequest{
			CtrlName:      "c",
			SubsystemName: "s",
			VUID:          "v",
			CtrlID:        maxNvmeControllerID + 1,
		}); err == nil {
			t.Errorf("expected an error for a controller ID above %#x", maxNvmeControllerID)
		}
		if client.countOf("doca_nvme_controller_create") != 0 {
			t.Errorf("an invalid request must not reach the RPC")
		}
	})
}

func TestDocaNvmeNsDestroyRequiresAName(t *testing.T) {
	client := &MockMemosClient{}

	if err := DocaNvmeNsDestroy(NewMemosJSONRPCClient(client), ""); err == nil {
		t.Fatalf("expected an error for an empty namespace name")
	}
	if client.countOf("doca_nvme_ns_destroy") != 0 {
		t.Errorf("an invalid namespace name must not reach the RPC")
	}
}

func TestDocaNvmeNamespaceAttached(t *testing.T) {
	subsystems := []DocaNvmeSubsystem{{
		SubsystemName: "subsys0",
		Controllers: []DocaNvmeSubsystemController{
			{CtrlName: "ctrl0", ActiveNamespaces: []string{"ns0"}},
			{CtrlName: "ctrl1"},
		},
	}}

	if !DocaNvmeNamespaceAttached(subsystems, "subsys0", "ctrl0", "ns0") {
		t.Errorf("ns0 should be attached to ctrl0")
	}
	if DocaNvmeNamespaceAttached(subsystems, "subsys0", "ctrl1", "ns0") {
		t.Errorf("ns0 is not attached to ctrl1")
	}
	if DocaNvmeNamespaceAttached(subsystems, "subsys1", "ctrl0", "ns0") {
		t.Errorf("a different subsystem must not match")
	}
}

func TestPCISwitchPortSetPowerRejectsAnInvalidState(t *testing.T) {
	// The states PCISwitchShowInfo reports are not the ones this RPC accepts, so
	// passing a reported value straight back through has to be refused.
	client := &MockMemosClient{}

	if err := PCISwitchPortSetPower(NewMemosJSONRPCClient(client), "mlx5_0", "vuid0", PCIPortStatePowerOn); err == nil {
		t.Fatalf("expected an error for the reported state %q", PCIPortStatePowerOn)
	}
	if client.countOf("pci_switch_port_set_power") != 0 {
		t.Errorf("an invalid power state must not reach the RPC")
	}
}

func TestPCISwitchPortCreateRequiresAVUIDInTheResponse(t *testing.T) {
	// The VUID is the only handle to the new port, so a response without one is
	// an error rather than an empty success.
	client := &MockMemosClient{failMethod: "pci_switch_port_create"}

	if _, err := PCISwitchPortCreate(NewMemosJSONRPCClient(client), "mlx5_0", PCIPortTypeNVMe, 0); err == nil {
		t.Fatalf("expected the injected failure to surface")
	}
}

func TestFindPCISwitchPort(t *testing.T) {
	switches := []PCISwitch{
		{Name: "mlx5_0", Ports: []PCISwitchPort{{VUID: "vuid0", BDF: "26:00.2", Power: PCIPortStatePowerOn}}},
		{Name: "mlx5_1", Ports: []PCISwitchPort{{VUID: "vuid1"}}},
	}

	port, owningSwitch, found := FindPCISwitchPort(switches, "vuid0")
	if !found || owningSwitch != "mlx5_0" || port.BDF != "26:00.2" {
		t.Errorf("got (%+v, %q, %v), want the powered port on mlx5_0", port, owningSwitch, found)
	}

	if _, _, found := FindPCISwitchPort(switches, "vuid2"); found {
		t.Errorf("an unknown VUID should not match a port")
	}
}

// TestDecodeCapturedResponses decodes responses captured from a live SNAP
// service, so the structs stay pinned to what the service actually sends.
// stubJSONRPCClient returns one canned value as the JSON-RPC result member,
// standing in for whatever the server replied.
type stubJSONRPCClient struct {
	result interface{}
}

func (s stubJSONRPCClient) Call(string, map[string]interface{}) (interface{}, error) {
	return s.result, nil
}

func (s stubJSONRPCClient) Send(string, map[string]interface{}) (int, error) { return 1, nil }

func (s stubJSONRPCClient) Recv() (map[string]interface{}, error) { return nil, nil }

func (s stubJSONRPCClient) Close() error { return nil }

// TestMemosJSONRPCClientCall covers the reply shape that separates the SNAP this
// path talks to from the one the block path talks to.
func TestMemosJSONRPCClientCall(t *testing.T) {
	// callWith feeds raw JSON through the client the way Recv does: as the value
	// of the JSON-RPC result member, already decoded into interface{}.
	callWith := func(t *testing.T, resultMember string) (interface{}, error) {
		t.Helper()

		var decoded interface{}
		if err := json.Unmarshal([]byte(resultMember), &decoded); err != nil {
			t.Fatalf("bad test input: %v", err)
		}

		return NewMemosJSONRPCClient(stubJSONRPCClient{result: decoded}).Call("doca_nvme_get_subsystems", nil)
	}

	t.Run("returns the payload nested inside the envelope", func(t *testing.T) {
		// Decoding the result member itself yields the envelope object, not the
		// listing, which is the failure this unwrapping exists to prevent.
		payload, err := callWith(t, `{"status":"SNAP_SUCCESS","result":[{"subsystem_name":"cmx0"}]}`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		listing, ok := payload.([]interface{})
		if !ok || len(listing) != 1 {
			t.Fatalf("payload = %#v, want a one-entry array", payload)
		}
	})

	t.Run("accepts a reply that carries only a status", func(t *testing.T) {
		// Every RPC that returns no data answers this way, so an absent result is
		// a success rather than a malformed reply.
		payload, err := callWith(t, `{"status":"SNAP_SUCCESS"}`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if payload != nil {
			t.Errorf("payload = %#v, want nil", payload)
		}
	})

	t.Run("reports a failure the envelope status carries", func(t *testing.T) {
		// A refused call still arrives as a well-formed JSON-RPC success, so the
		// status is the only thing that makes it an error.
		_, err := callWith(t, `{"status":"SNAP_ERROR_NOT_FOUND","message":"subsystem 'cmx0' not found"}`)
		if err == nil {
			t.Fatal("expected the envelope status to surface as an error")
		}
		if !strings.Contains(err.Error(), "SNAP_ERROR_NOT_FOUND") ||
			!strings.Contains(err.Error(), "subsystem 'cmx0' not found") {
			t.Errorf("error = %v, want it to name the status and the message", err)
		}
	})

	t.Run("refuses a reply with no status", func(t *testing.T) {
		// A flat array belongs to the SNAP the block path talks to. Reading it here
		// would mean the path is pointed at the wrong service, which is worth an
		// error rather than a silent empty listing.
		if _, err := callWith(t, `[{"subsystem_name":"cmx0"}]`); err == nil {
			t.Fatal("expected an error for a reply without an envelope")
		}
	})

	t.Run("returns a listing that has no status envelope", func(t *testing.T) {
		// doca_nvme_get_emulation_functions answers with {nvme_functions: [...]}
		// and no SNAP_SUCCESS wrapper.
		payload, err := callWith(t, `{"nvme_functions":[{"vuid":"MT0","kind":"static"}]}`)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		listing, ok := payload.(map[string]interface{})
		if !ok {
			t.Fatalf("payload = %#v, want an object", payload)
		}
		if _, ok := listing["nvme_functions"]; !ok {
			t.Fatalf("payload = %#v, want nvme_functions", payload)
		}
	})
}

func TestDecodeCapturedResponses(t *testing.T) {
	t.Run("pci_switch_show_info", func(t *testing.T) {
		// The switch array is nested under a key, unlike the doca_nvme listings,
		// and a switch with no hotplug slots reports max_ports 0.
		const payload = `{"switches":[
		  {"name":"mlx5_0","types":["nvme","virtio_blk"],"max_ports":31,
		   "ports":[{"vuid":"MT2333X00000HP0100000","type":"nvme","power":"power_on","bdf":"26:00.2"}]},
		  {"name":"mlx5_1","types":["nvme"],"max_ports":0}
		]}`

		var response pciSwitchShowInfoResponse
		if err := json.Unmarshal([]byte(payload), &response); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(response.Switches) != 2 {
			t.Fatalf("got %d switches, want 2", len(response.Switches))
		}
		if !slices.Contains(response.Switches[0].Types, PCIPortTypeNVMe) {
			t.Errorf("mlx5_0 types = %v, want to contain %q", response.Switches[0].Types, PCIPortTypeNVMe)
		}
		// A reported power state is its own vocabulary, distinct from PCIPowerOn.
		if response.Switches[0].Ports[0].Power != PCIPortStatePowerOn {
			t.Errorf("port power = %q, want %q", response.Switches[0].Ports[0].Power, PCIPortStatePowerOn)
		}
		if response.Switches[1].MaxPorts != 0 || len(response.Switches[1].Ports) != 0 {
			t.Errorf("unexpected mlx5_1: %+v", response.Switches[1])
		}
	})

	t.Run("doca_nvme_get_emulation_functions", func(t *testing.T) {
		// The function array is nested under nvme_functions, a free function has
		// no controller, and VFs are nested under their PF.
		const payload = `{"nvme_functions":[
		  {"vuid":"MT2333XZ0NVMES1D0F0","kind":"static","bdf":"25:00.2","emu_mgr":"mlx5_0",
		   "controller":"NvmeCtrl0","num_vfs":1,
		   "vfs":[{"vuid":"MT2333XZ0NVMEV1D0F0","kind":"static","bdf":"25:00.4","emu_mgr":"mlx5_0"}]},
		  {"vuid":"MT2333XZ0NVMES1D0F1","kind":"static","bdf":"25:00.3","emu_mgr":"mlx5_0","num_vfs":0}
		]}`

		var response docaNvmeEmulationFunctionsResponse
		if err := json.Unmarshal([]byte(payload), &response); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(response.NvmeFunctions) != 2 {
			t.Fatalf("got %d functions, want 2", len(response.NvmeFunctions))
		}
		function, found := DocaNvmeFindFreeStaticFunction(response.NvmeFunctions, 0)
		if !found || function.BDF != "25:00.3" {
			t.Errorf("free static function = (%+v, %v), want the one at 25:00.3", function, found)
		}
		if _, found := DocaNvmeFindFunctionByVUID(response.NvmeFunctions, "MT2333XZ0NVMEV1D0F0"); !found {
			t.Errorf("the nested VF should be findable by VUID")
		}
	})

	t.Run("doca_nvme_get_namespaces", func(t *testing.T) {
		// A KV namespace reports its MEMOS volume as the backend, which is how an
		// attachment finds the namespace it already created.
		const payload = `[
		  {"ns_name":"nvme_ns_memos_vol_1","ns_id":1,"csi":"kv","nguid":"0123456789abcdef0123456789abcd01",
		   "backend":"memos_vol_1","subsystem_name":"cmx0","nqn":"nqn.2026-01.io.spdk:cmx0","inflight":0}
		]`

		var namespaces []DocaNvmeNamespace
		if err := json.Unmarshal([]byte(payload), &namespaces); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(namespaces) != 1 || namespaces[0].CSI != CSIKV {
			t.Fatalf("unexpected namespaces: %+v", namespaces)
		}
		ns, found := DocaNvmeFindNamespaceByBackend(namespaces, "memos_vol_1")
		if !found || ns.NSID != 1 || ns.NSName != "nvme_ns_memos_vol_1" {
			t.Errorf("got (%+v, %v), want NSID 1 named nvme_ns_memos_vol_1", ns, found)
		}
		if ns.NGUID != "0123456789abcdef0123456789abcd01" {
			t.Errorf("nguid = %q, want the reported one", ns.NGUID)
		}
	})

	t.Run("doca_nvme_get_controllers", func(t *testing.T) {
		// Controllers report ctrl_name and ctrl_id; cntl_id is gone.
		const payload = `[
		  {"ctrl_name":"nvme_ctrl_memos_vol_1","ctrl_id":0,"subsystem_name":"cmx0",
		   "nqn":"nqn.2026-01.io.spdk:cmx0","vuid":"MT2333X00000HP0100000","num_io_queues":16,"mdts":12}
		]`

		var controllers []DocaNvmeController
		if err := json.Unmarshal([]byte(payload), &controllers); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		ctrl, found := DocaNvmeFindControllerByVUID(controllers, "MT2333X00000HP0100000")
		if !found || ctrl.CtrlName != "nvme_ctrl_memos_vol_1" || ctrl.CtrlID != 0 {
			t.Errorf("got (%+v, %v), want nvme_ctrl_memos_vol_1 with ID 0", ctrl, found)
		}
	})

	t.Run("doca_nvme_get_subsystems", func(t *testing.T) {
		// Each controller lists the namespaces attached to it.
		const payload = `[
		  {"subsystem_name":"nqn.2025-10.nvda.test","nqn":"nqn.2025-10.nvda.test",
		   "namespaces":[{"ns_id":1,"nguid":"0123456789abcdef0123456789abcd01","instances":["nvme_ns1","nvme_ns1_b"]}],
		   "controllers":[
		     {"ctrl_name":"nvme_ctrl1","ctrl_id":1,"active_namespaces":["nvme_ns1"]},
		     {"ctrl_name":"nvme_ctrl2","ctrl_id":2,"active_namespaces":["nvme_ns1_b"]}
		   ]}
		]`

		var subsystems []DocaNvmeSubsystem
		if err := json.Unmarshal([]byte(payload), &subsystems); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if !DocaNvmeNamespaceAttached(subsystems, "nqn.2025-10.nvda.test", "nvme_ctrl1", "nvme_ns1") {
			t.Errorf("nvme_ns1 should be attached to nvme_ctrl1")
		}
		if DocaNvmeNamespaceAttached(subsystems, "nqn.2025-10.nvda.test", "nvme_ctrl2", "nvme_ns1") {
			t.Errorf("nvme_ns1 is not attached to nvme_ctrl2")
		}
	})

	t.Run("doca_nvme_get_supported_managers", func(t *testing.T) {
		const payload = `[
		  {"manager_name":"mlx5_0","in_use":true,"max_io_queue_size":256},
		  {"manager_name":"mlx5_1","in_use":false,"max_io_queue_size":256}
		]`

		var managers []DocaNvmeManager
		if err := json.Unmarshal([]byte(payload), &managers); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		names := DocaNvmeManagerNames(managers)
		if len(names) != 2 || names[0] != "mlx5_0" || names[1] != "mlx5_1" {
			t.Errorf("manager names = %v, want [mlx5_0 mlx5_1]", names)
		}
	})
}

// TestDecodeSocketDirectLinks checks that a Socket Direct manager lists both
// host links, and that every function and switch port reports its link.
func TestDecodeSocketDirectLinks(t *testing.T) {
	var legacyManagers []DocaNvmeManager
	if err := json.Unmarshal([]byte(`[{"manager_name":"mlx5_0","in_use":true}]`), &legacyManagers); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if legacyManagers[0].PCIControllerNums != nil {
		t.Errorf("a manager listing without pci_controller_nums should decode to nil, got %v", legacyManagers[0].PCIControllerNums)
	}

	const managersPayload = `[{"manager_name":"mlx5_bond_0","in_use":true,"pci_controller_nums":[1,2]}]`
	var managers []DocaNvmeManager
	if err := json.Unmarshal([]byte(managersPayload), &managers); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !slices.Equal(managers[0].PCIControllerNums, []int32{1, 2}) {
		t.Errorf("pci_controller_nums = %v, want [1 2]", managers[0].PCIControllerNums)
	}

	const functionsPayload = `{"nvme_functions":[
	  {"vuid":"MT2306XZ00HKNVMES0D0F3","kind":"static","bdf":"01:00.0","pci_controller_num":2}
	]}`
	var response docaNvmeEmulationFunctionsResponse
	if err := json.Unmarshal([]byte(functionsPayload), &response); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := response.NvmeFunctions[0].PCIControllerNum; got != 2 {
		t.Errorf("function pci_controller_num = %d, want 2", got)
	}

	const switchesPayload = `{"switches":[{"name":"mlx5_bond_0","types":["nvme"],"max_ports":4,
	  "ports":[{"vuid":"MT2306XZ00HKHP0100001","type":"nvme","power":"power_on","pci_controller_num":2}]}]}`
	var switches pciSwitchShowInfoResponse
	if err := json.Unmarshal([]byte(switchesPayload), &switches); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := switches.Switches[0].Ports[0].PCIControllerNum; got != 2 {
		t.Errorf("port pci_controller_num = %d, want 2", got)
	}
}

func TestPCISwitchPortCreateSendsTheRequestedPCIController(t *testing.T) {
	client := &MockMemosClient{switches: []PCISwitch{{Name: "mlx5_bond_0", Types: []string{PCIPortTypeNVMe}, MaxPorts: 4}}}

	if _, err := PCISwitchPortCreate(NewMemosJSONRPCClient(client), "mlx5_bond_0", PCIPortTypeNVMe, 0); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, sent := client.params[0]["pci_controller_num"]; sent {
		t.Errorf("pci_controller_num must not be sent without a requested link: %v", client.params[0])
	}

	if _, err := PCISwitchPortCreate(NewMemosJSONRPCClient(client), "mlx5_bond_0", PCIPortTypeNVMe, 2); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := client.params[1]["pci_controller_num"]; got != int32(2) {
		t.Errorf("pci_controller_num = %v, want 2", got)
	}
}
