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

package mock

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"

	"k8s.io/klog/v2"
)

// Constants for repeated strings
const (
	forceRestartResetType = "ForceRestart"
	defaultBMCPassword    = "0penBmc"
	DpuSerialNumber       = "MT25066004C7"
	DpuPSID74             = "MT_0000001774"
	DpuPSID75             = "MT_0000001875"
	DpuOPN                = "900-9D3B4-00SV-EA0"
)

// RedfishMockServer represents a mock Redfish server for testing
type RedfishMockServer struct {
	networkDeviceFunctionStatus     int // Optional PF0 HTTP status override; zero uses 200.
	server                          *httptest.Server
	bmcVersion                      string
	bmcErotVersion                  string
	sbiosVersion                    string
	nicVersion                      string
	pendingBMCVersion               string
	pendingBMCErotVersion           string
	pendingSBIOSVersion             string
	pendingNICVersion               string
	password                        string
	dpuMode                         string                   // Current DPU mode: "NicMode" or "DpuMode"
	secureBootEnable                bool                     // Configured/desired Secure Boot state (for next boot)
	secureBootCurrentBoot           bool                     // Actual Secure Boot state of current boot session
	secureBootError                 bool                     // Simulate Secure Boot endpoint error for testing
	secureBootPatchError            bool                     // Simulate Secure Boot PATCH-only error for testing
	systemError                     bool                     // Simulate GetSystem endpoint error for testing
	systemPowerState                string                   // Override GET System PowerState; empty uses On / Paused from armPoweredOff
	resetSystemError                bool                     // Simulate ResetSystem endpoint error for testing
	lastResetType                   string                   // Last ComputerSystem.Reset ResetType or SOC.ForceReset
	productDescriptionError         bool                     // Simulate GetProductDescription endpoint error for testing
	taskProgressError               bool                     // Simulate CheckTaskProgress endpoint error for testing
	chassisError                    bool                     // Simulate GetChassis endpoint error for testing
	cxChassisError                  bool                     // Simulate GetChassis endpoint error for CX chassis on CMX
	chassisStatus                   int                      // Optional GetChassis HTTP status override; zero uses 200.
	erotChassisError                bool                     // Simulate GetErotChassis endpoint error for testing
	erotChassisOemPresent           bool                     // Include Oem.Nvidia in ERoT chassis response
	erotBackgroundCopyStatus        string                   // BackgroundCopyStatus value in ERoT chassis Oem.Nvidia
	erotBackgroundCopyStatusPresent bool                     // Include BackgroundCopyStatus in ERoT chassis Oem.Nvidia
	oemLastState                    string                   // Current ARM OS boot state: "OsIsRunning", "OsStarting", etc.
	bootLastState                   string                   // BootProgress.LastState for GET System (e.g. OSRunning on BF4)
	dpuVersion                      DpuVersion               // Current DPU version
	model                           string                   // DPU model string (optional override)
	chassisSerial                   string                   // chassis serial number (optional override)
	taskState                       string                   // Current task state: "Completed", "Exception", etc.
	taskStatus                      string                   // Task health: "OK", "Critical", etc. Omitted when empty.
	taskPercentComplete             int                      // PercentComplete of GET task; defaults to 100
	updateTaskID                    string                   // task Id the PLDM multipart upload answers with; defaults to "0"
	taskMessages                    []map[string]interface{} // Task messages for Exception state or Critical status
	concurrentUpdateBusyRemaining   int                      // Number of InstallBFB calls that return HTTP 400 "Another update is in progress"
	concurrentUpdateBusyServed      int                      // How many 400 "Another update" responses were actually sent
	installBFBStatus                int                      // Override HTTP status returned by InstallBFB; 0 means default 202
	installBFBBody                  string                   // Override raw body when installBFBStatus != 0
	taskHTTPStatus                  int                      // Override HTTP status returned by GET task; 0 means default 200
	taskHTTPBody                    string                   // Override raw body when taskHTTPStatus != 0
	selEntries                      []client.SELEntry        // System Event Log entries returned by GET SEL/Entries
	hostPrivilegeError              bool                     // Simulate HostPrivilegeConfig PATCH endpoint error for testing
	hostPrivilegeGetError           bool                     // Simulate HostPrivilegeConfig GET endpoint error for testing
	hostPrivilegeIgnorePatchCount   int                      // Number of PATCH calls that return 200 without updating hostPrivilegeMode
	hostPrivilegePatchCount         atomic.Int32             // Number of HostPrivilegeConfig/Settings PATCHes received
	hostPrivilegeGetCount           atomic.Int32             // Number of HostPrivilegeConfig GETs received
	replaceCertError                bool                     // Simulate CertificateService.ReplaceCertificate returning 500 (BMC key mismatch)
	hostPrivilegeMode               string                   // Current host privilege mode: "Custom", "Privileged", or "Restricted"
	bootSourceOverrideTarget        string                   // BootSourceOverrideTarget returned by GET Settings
	bootSourceOverrideEnabled       string                   // BootSourceOverrideEnabled returned by GET Settings
	ignoreBootOverrideEnabled       bool                     // PATCH Settings leaves BootSourceOverrideEnabled as it is
	virtualMediaInserted            map[string]bool          // Inserted state per VirtualMedia ID (IMAGE, CONFIG)
	virtualMediaImages              map[string]string        // Image URI of the last InsertMedia per VirtualMedia ID
	time                            string                   // BMC time
	bmcRShimEnabled                 bool                     // BmcRShimEnabled reported by GET Oem/Nvidia
	bmcRShimPatchCount              atomic.Int32             // number of enable PATCHes received
	bmcRShimGetError                bool                     // Simulate GET Oem/Nvidia error for testing
	lastForceUpdate                 atomic.Bool              // ForceUpdate requested by the most recent PLDM multipart update, read from the test goroutine
	pldmMultipartPOSTs              atomic.Int64             // Number of PLDM update-multipart POSTs accepted
	simpleUpdatePOSTs               atomic.Int64             // Number of SimpleUpdate POSTs accepted (BFB, BF4 ISO and config)
	lastUpdateParameters            atomic.Value             // raw UpdateParameters JSON of that update
	lastUpdateFile                  atomic.Value             // UpdateFile body of that update
	armPoweredOff                   atomic.Bool              // DPU Arm reported as shut down by GET System, toggled by NvidiaChassis.Reset from another goroutine
	armResetRequests                atomic.Int64             // Accepted ARM reset requests across BF3/BF4 endpoints
	armShutdownRequests             atomic.Int64             // Number of NvidiaChassis.Reset ArmShutdown requests received
	networkDeviceFunctionRequests   atomic.Int64             // Number of PF0 GET requests received
	defaultPasswordAttempts         atomic.Int64             // Requests that presented the factory default password
	credentialPasswordAttempts      atomic.Int64             // Requests that presented some other password
	factoryDefaultProbeUnavailable  atomic.Bool              // Factory-default logins answer 503 instead of a rejection
	cmxFirmware                     map[string]CMXFirmwareMember

	// mu guards the account and factory-reset state below, which tests mutate while requests are
	// in flight and which the crawler exercises from several goroutines at once.
	mu sync.RWMutex
	// enforceBasicAuth makes every endpoint answer 401 unless the request carries the Redfish
	// user's current credentials. It is off by default so tests written against the permissive
	// mock keep passing; tests that exercise authentication failures turn it on.
	enforceBasicAuth       bool
	serviceAccountPassword string        // Password of the BF4 ssh-only service account
	factoryResetRequests   int           // Number of ResetToDefaults requests the mock accepted
	factoryResetStatus     int           // Override the status returned by ResetToDefaults; 0 means 200
	factoryResetBody       string        // Override the body when factoryResetStatus is set
	factoryResetOffline    time.Duration // How long the BMC is unreachable after accepting a reset
	offlineUntil           time.Time     // Deadline of the current simulated reboot
	bmcLastResetTime       string        // LastResetTime reported by GET Managers/<id>
	bmcManagerDown         bool          // GET Managers/<id> answers 503, like a BMC that is rebooting
	bmcResetRequests       int           // Number of well-formed Manager.Reset requests the mock received
	bmcResetStatus         int           // Override the status returned by Manager.Reset; 0 means 200
	bmcResetTypes          []string      // ResetType of every accepted Manager.Reset, in order
	auxPowerResetRequests  int           // Number of accepted NvidiaChassis.AuxPowerReset requests
	auxPowerResetStatus    int           // Override the status returned by AuxPowerReset; 0 means 200
	lastAuxPowerResetType  string        // ResetType of the most recent accepted AuxPowerReset
	commitImageRequests    int           // Number of accepted NvidiaUpdateService.CommitImage requests
	commitImageStatus      int           // Override the status returned by CommitImage; 0 means 200
	accountPatches         []string      // Accounts whose password was PATCHed, in order
	// passwordChangeRequired mirrors a post-ResetToDefaults BlueField BMC: the factory default
	// password authenticates, but every Redfish resource except the root and account PATCH
	// returns 403 PasswordChangeRequired until the password is changed.
	passwordChangeRequired bool
	// truststore holds the installed CA certificates by member index, so that a caller sees what
	// it installed and has to delete to make room. A BlueField BMC never makes room on its own.
	truststore       map[int]string
	nextTruststoreID int
	// uefi is the UEFI menu password state (see uefi_password.go).
	uefi uefiPasswordState
	// uefiClock dates the boots the UEFI password state records (BF3 Bios DateTime, BF4
	// BootProgress.LastStateTime). Nil means time.Now; tests set it with SetUEFIClock. Guarded by mu.
	uefiClock func() time.Time
}

// TruststoreCapacity is how many certificates the truststore holds. A BlueField BMC refuses the
// install of one beyond this with HTTP 500 instead of evicting anything, so a caller that installs
// before it deletes cannot converge a store this full.
const TruststoreCapacity = 10

type DpuVersion int

const (
	BF3 DpuVersion = 3
	BF4 DpuVersion = 4
	CMX DpuVersion = 5
)

// NewRedfishMockServer creates a new mock Redfish server
func NewRedfishMockServer(bmcVersion, password string) *RedfishMockServer {
	mock := &RedfishMockServer{
		bmcVersion:                      bmcVersion,
		password:                        password,
		dpuMode:                         "DpuMode",     // Default to DpuMode
		dpuVersion:                      BF3,           // Default to BF3
		hostPrivilegeMode:               "Privileged",  // Default to Privileged
		secureBootEnable:                true,          // Default configured state: enabled
		secureBootCurrentBoot:           true,          // Default current boot state: enabled
		oemLastState:                    "OsIsRunning", // Default to OS running
		erotChassisOemPresent:           true,
		erotBackgroundCopyStatus:        "Completed",
		erotBackgroundCopyStatusPresent: true,
		taskPercentComplete:             100, // Default to a finished task
		updateTaskID:                    "0",
		taskState:                       "Completed",                // Default task state
		taskMessages:                    []map[string]interface{}{}, // Default empty messages
		bootSourceOverrideTarget:        "None",                     // Default boot target
		bootSourceOverrideEnabled:       "Disabled",                 // Default boot override state
		virtualMediaInserted:            map[string]bool{},          // Default: nothing inserted
		virtualMediaImages:              map[string]string{},        // Default: no image URI recorded
		serviceAccountPassword:          defaultBMCPassword,         // Out of the box, like a real BMC
		truststore:                      map[int]string{},           // Empty, like a BMC before bootstrap
		nextTruststoreID:                1,                          // Member indexes start at 1
		// Booted well before the test, so any recorded factory-reset request is after it
		bmcLastResetTime: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
	}

	mux := http.NewServeMux()

	// Systems collection (must be registered before the /redfish/v1/ prefix handler)
	mux.HandleFunc("/redfish/v1/Systems", mock.handleGetSystems)

	// Root service
	mux.HandleFunc("/redfish/v1", mock.handleRootService)
	mux.HandleFunc("/redfish/v1/", mock.handleRootService)

	// Chassis
	mux.HandleFunc("/redfish/v1/Chassis", mock.handleGetChassisCollection)
	mux.HandleFunc("/redfish/v1/Chassis/Card1", mock.handleGetChassis)
	mux.HandleFunc("/redfish/v1/Chassis/BlueField_0", mock.handleGetChassis)
	mux.HandleFunc("/redfish/v1/Chassis/Chassis_0", mock.handleGetChassis)
	mux.HandleFunc("/redfish/v1/Chassis/CX_0", mock.handleGetCXChassis)
	mux.HandleFunc("/redfish/v1/Chassis/CX_1", mock.handleGetCXChassis)
	mux.HandleFunc("/redfish/v1/Chassis/BlueField_ERoT_BMC_0", mock.handleGetErotChassis)
	mux.HandleFunc("/redfish/v1/Chassis/"+client.CMXERoTChassisID, mock.handleGetErotChassis)
	mux.HandleFunc("/redfish/v1/Chassis/"+client.CMXBMCChassisID+"/Actions/Oem/NvidiaChassis.AuxPowerReset", mock.handleAuxPowerReset)
	mux.HandleFunc("/"+client.RedfishAPIs.Path("APICommitImage"), mock.handleCommitImage)

	// UpdateService
	mux.HandleFunc("/"+client.RedfishAPIs.Path("APIUpdateFW"), mock.handleUpdateService)
	mux.HandleFunc("/redfish/v1/UpdateService/Actions/UpdateService.SimpleUpdate", mock.handleInstallBFB)

	// FirmwareInventory (prefix handler avoids Go ServeMux wildcard conflicts between inventory IDs)
	mux.HandleFunc("/redfish/v1/UpdateService/FirmwareInventory", mock.handleFirmwareInventoryCollection)
	mux.HandleFunc("/redfish/v1/UpdateService/FirmwareInventory/", mock.handleCheckFirmwareInventory)
	mux.HandleFunc("/"+client.RedfishAPIs.Path("APIUpdateBluefieldFWMultipart"), mock.handleUpdateBluefieldFirmwareMultipart)
	mux.HandleFunc("/"+client.RedfishAPIs.Path("APIActivatePendingBundle"), mock.handleActivatePendingBundle)

	// TaskService
	mux.HandleFunc("/redfish/v1/TaskService/Tasks/", mock.handleGetTask)

	// Managers
	mux.HandleFunc("/redfish/v1/Managers", mock.handleGetManagers)

	// BMC Manager
	mux.HandleFunc("/redfish/v1/Managers/{manager_id}", mock.handleGetBmcManager)

	// ResetBMC
	mux.HandleFunc("/redfish/v1/Managers/{manager_id}/Actions/Manager.Reset", mock.handleResetBMC)

	// Factory reset and account management
	mux.HandleFunc("/redfish/v1/Managers/{manager_id}/Actions/Manager.ResetToDefaults", mock.handleFactoryReset)
	mux.HandleFunc("/redfish/v1/AccountService/Accounts/", mock.handleAccount)

	// Server certificate management (mTLS server cert rotation)
	mux.HandleFunc("/redfish/v1/Managers/Bluefield_BMC/NetworkProtocol/HTTPS/Certificates/1", mock.handleGetServerCert)
	mux.HandleFunc("/redfish/v1/Managers/Bluefield_BMC/Truststore/Certificates", mock.handleInstallTruststoreCert)
	mux.HandleFunc("/redfish/v1/Managers/Bluefield_BMC/Truststore/Certificates/", mock.handleTruststoreCert)
	mux.HandleFunc("/"+client.RedfishAPIs.Path("APIReplaceCert"), mock.handleReplaceCert)
	mux.HandleFunc("/"+client.RedfishAPIs.Path("APIEnableMTLS"), mock.handleEnableMTLS)

	// NetworkDeviceFunctions
	mux.HandleFunc("/redfish/v1/Chassis/Card1/NetworkAdapters/NvidiaNetworkAdapter/NetworkDeviceFunctions/eth0f0", mock.handleGetNetworkDeviceFunction)
	mux.HandleFunc("/redfish/v1/Chassis/BlueField_0/NetworkAdapters/BlueField_NIC_0/NetworkDeviceFunctions/0", mock.handleGetNetworkDeviceFunctionBF4)

	// System endpoints (BF3 uses Bluefield; BF4 uses BlueField_0)
	for _, systemID := range []string{"Bluefield", "BlueField_0", client.CMXSystemID} {
		mux.HandleFunc("/redfish/v1/Systems/"+systemID, mock.handleGetSystem)
		mux.HandleFunc("/redfish/v1/Systems/"+systemID+"/Bios", mock.handleGetBios)
		mux.HandleFunc("/redfish/v1/Systems/"+systemID+"/Bios/Settings", mock.handleSetBiosSettings)
		mux.HandleFunc("/redfish/v1/Systems/"+systemID+"/Oem/Nvidia/Actions/Mode.Set", mock.handleSetMode)
		mux.HandleFunc("/redfish/v1/Systems/"+systemID+"/Oem/Nvidia", mock.handleGetProductDescription)
		mux.HandleFunc("/redfish/v1/Systems/"+systemID+"/Oem/Nvidia/Actions/HostRshim.Set", mock.handleHostRshimSet)
		mux.HandleFunc("/redfish/v1/Systems/"+systemID+"/SecureBoot", mock.handleSecureBoot)
		mux.HandleFunc("/redfish/v1/Systems/"+systemID+"/Actions/ComputerSystem.Reset", mock.handleResetSystem)
		mux.HandleFunc("/redfish/v1/Systems/"+systemID+"/Oem/Nvidia/SOC.ForceReset", mock.handleSOCForceReset)
		mux.HandleFunc("/redfish/v1/Systems/"+systemID+"/LogServices/SEL/Entries", mock.handleGetSELEntries)
		mux.HandleFunc("/redfish/v1/Systems/"+systemID+"/Settings", mock.handleBluefieldSystemSettings)
	}

	// UEFI menu password change (BF4 ArmBios; BF3 answers 500)
	for _, systemID := range []string{"Bluefield", "BlueField_0"} {
		mux.HandleFunc("/redfish/v1/Systems/"+systemID+"/Bios/Actions/Bios.ChangePassword", mock.handleBiosChangePassword)
	}

	// Host Privilege Config
	mux.HandleFunc("/"+client.RedfishAPIs.Path("APIHostPrivilegeConfigSettings"), mock.handleHostPrivilegeConfigSettings)

	// BMC RShim Oem (BF3 Zero Trust enable / status poll)
	mux.HandleFunc("/"+client.RedfishAPIs.Path("APIEnableBMCRshim"), mock.handleBMCRShimOem)

	// BlueField 4 OS install (virtual media, boot settings, chassis reset)
	mux.HandleFunc("/redfish/v1/Managers/Bluefield_BMC/VirtualMedia/", mock.handleVirtualMedia)
	mux.HandleFunc("/redfish/v1/Chassis/BlueField_0/Actions/Oem/NvidiaChassis.Reset", mock.handleChassisReset)

	mock.server = httptest.NewUnstartedServer(mock.withBMCState(mux))
	return mock
}

// withBMCState wraps the route table with the behaviors a real BMC applies to every request:
// it is unreachable while rebooting after a factory reset, it rejects unauthenticated requests,
// and after a factory reset it answers PasswordChangeRequired until the account password is changed.
func (r *RedfishMockServer) withBMCState(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.isOffline() || r.factoryDefaultPasswordUnavailable(req) {
			// A rebooting BMC does not answer at all. 503 with a Redfish error body is close
			// enough for the client, which treats any non-200 as "not reachable". The factory-default
			// probe can be made unavailable on its own so a rejected Secret password is not forgotten
			// when only that probe times out.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{
					"code":    "Base.1.18.1.ServiceUnavailable",
					"message": "The BMC is rebooting after a factory reset.",
				},
			})
			return
		}
		if !r.requestAuthorized(req) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{
					"code":    "Base.1.18.1.InsufficientPrivilege",
					"message": "The credentials provided are invalid.",
				},
			})
			return
		}
		if r.isPasswordChangeRequired() && !passwordChangeAllowed(req) {
			writePasswordChangeRequired(w)
			return
		}
		next.ServeHTTP(w, req)
	})
}

func (r *RedfishMockServer) isOffline() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return !r.offlineUntil.IsZero() && time.Now().Before(r.offlineUntil)
}

func (r *RedfishMockServer) isPasswordChangeRequired() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.passwordChangeRequired
}

// passwordChangeAllowed is the narrow set of Redfish requests a BlueField BMC still honors while
// PasswordChangeRequired is set: the unauthenticated-looking root (needed to detect BF3 vs BF4)
// and the account PATCH that clears the requirement.
func passwordChangeAllowed(req *http.Request) bool {
	path := req.URL.Path
	if req.Method == http.MethodGet && (path == "/redfish/v1" || path == "/redfish/v1/") {
		return true
	}
	return req.Method == http.MethodPatch && strings.Contains(path, "/AccountService/Accounts/")
}

// requestAuthorized reports whether the request may proceed. Only the Redfish user (root on BF3,
// admin on BF4) can authenticate: the service account is ssh-only and has no Redfish session.
func (r *RedfishMockServer) requestAuthorized(req *http.Request) bool {
	r.mu.RLock()
	enforce, expected := r.enforceBasicAuth, r.password
	r.mu.RUnlock()
	if !enforce {
		return true
	}
	// The service root is unauthenticated on a BMC. VerifyBMCCredential reads it to choose the
	// Redfish user before any password is sent.
	if req.Method == http.MethodGet && (req.URL.Path == "/redfish/v1" || req.URL.Path == "/redfish/v1/") {
		return true
	}
	user, password, ok := req.BasicAuth()
	if !ok {
		return false
	}
	if password == client.BMCDefaultPassword {
		r.defaultPasswordAttempts.Add(1)
	} else {
		r.credentialPasswordAttempts.Add(1)
	}
	return user == r.redfishUser() && password == expected
}

// factoryDefaultPasswordUnavailable reports whether this request presented the factory default
// password and the test wants it answered 503 rather than as a rejected password.
func (r *RedfishMockServer) factoryDefaultPasswordUnavailable(req *http.Request) bool {
	if !r.factoryDefaultProbeUnavailable.Load() {
		return false
	}
	_, password, ok := req.BasicAuth()
	return ok && password == client.BMCDefaultPassword
}

func (r *RedfishMockServer) redfishUser() string {
	if r.dpuVersion == BF4 || r.dpuVersion == CMX {
		return client.BF4BMCUser
	}
	return client.BF3BMCUser
}

// Start starts the mock server
func (r *RedfishMockServer) Start() {
	r.server.StartTLS()
}

// Stop stops the mock server
func (r *RedfishMockServer) Stop() {
	r.server.Close()
}

// URL returns the server URL
func (r *RedfishMockServer) URL() string {
	return r.server.URL
}

// Listener returns the server listener
func (r *RedfishMockServer) Listener() net.Listener {
	return r.server.Listener
}

// GetIPAddress returns the IP address of the mock server
func (r *RedfishMockServer) GetIPAddress() string {
	if r.server == nil || r.server.Listener == nil {
		return ""
	}
	addr := r.server.Listener.Addr()
	if tcpAddr, ok := addr.(*net.TCPAddr); ok {
		return tcpAddr.IP.String()
	}
	return ""
}

// GetServerCertPEM returns the PEM-encoded leaf certificate the mock TLS server is serving.
// Tests use it as the trust anchor (it carries the 127.0.0.1 IP SAN) so the verified mTLS client
// can validate the mock without InsecureSkipVerify. Returns nil before the server is started.
func (r *RedfishMockServer) GetServerCertPEM() []byte {
	if r.server == nil {
		return nil
	}
	cert := r.server.Certificate()
	if cert == nil {
		return nil
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
}

// GetPort returns the port of the mock server
func (r *RedfishMockServer) GetPort() int {
	if r.server == nil || r.server.Listener == nil {
		return 0
	}
	addr := r.server.Listener.Addr()
	if tcpAddr, ok := addr.(*net.TCPAddr); ok {
		return tcpAddr.Port
	}
	return 0
}

// GetAddress returns the full address (IP:port) of the mock server
func (r *RedfishMockServer) GetAddress() string {
	if r.server == nil || r.server.Listener == nil {
		return ""
	}
	addr := r.server.Listener.Addr()
	if tcpAddr, ok := addr.(*net.TCPAddr); ok {
		return tcpAddr.String()
	}
	return ""
}

// GetClient returns a Redfish client configured to connect to this mock server.
// The root service names the product, and the client derives BF3 or BF4 from that.
func (r *RedfishMockServer) GetClient() (*client.Client, error) {
	return client.NewBasicAuthClient(context.Background(), r.server.URL, r.redfishUser(), r.password)
}

// writeJSONResponse writes a JSON response to the HTTP writer with error handling
func writeJSONResponse(w http.ResponseWriter, response interface{}) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		http.Error(w, "Failed to encode response", http.StatusInternalServerError)
	}
}

// handleRootService handles the root service endpoint
func (r *RedfishMockServer) handleRootService(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	product := "BlueField-3 DPU"
	switch r.dpuVersion {
	case BF4:
		product = "B4240"
	case CMX:
		product = "MGX CMX"
	}

	response := map[string]interface{}{
		"@odata.context": "/redfish/v1/$metadata#ServiceRoot.ServiceRoot",
		"@odata.id":      "/redfish/v1",
		"@odata.type":    "#ServiceRoot.v1_15_0.ServiceRoot",
		"Id":             "RootService",
		"Name":           "Root Service",
		"RedfishVersion": "1.15.0",
		"UUID":           "12345678-1234-1234-1234-123456789abc",
		"Product":        product,
		"Systems": map[string]interface{}{
			"@odata.id": "/redfish/v1/Systems",
		},
		"Managers": map[string]interface{}{
			"@odata.id": "/redfish/v1/Managers",
		},
		"UpdateService": map[string]interface{}{
			"@odata.id": client.RedfishAPIs.Path("APIUpdateFW"),
		},
		"TaskService": map[string]interface{}{
			"@odata.id": "/redfish/v1/TaskService",
		},
	}

	writeJSONResponse(w, response)
}

func getSystemID(r *RedfishMockServer) string {
	switch r.dpuVersion {
	case BF4:
		return "BlueField_0"
	case CMX:
		return client.CMXSystemID
	default:
		return "Bluefield"
	}
}

// handleGetSystems handles GET requests to /redfish/v1/Systems
func (r *RedfishMockServer) handleGetSystems(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	systemID := getSystemID(r)

	response := map[string]interface{}{
		"@odata.id": "/redfish/v1/Systems",
		"Members": []map[string]interface{}{
			{
				"@odata.id": "/redfish/v1/Systems/" + systemID,
			},
		},
	}

	writeJSONResponse(w, response)
}

// handleGetChassisCollection returns the chassis collection. A CMX BMC lists
// Chassis_0 and both CX chassis, with CX_1 first so callers must sort.
func (r *RedfishMockServer) handleGetChassisCollection(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	members := []map[string]string{{"@odata.id": "/redfish/v1/Chassis/Card1"}}
	if r.dpuVersion == BF4 {
		members = []map[string]string{{"@odata.id": "/redfish/v1/Chassis/BlueField_0"}}
	}
	if r.dpuVersion == CMX {
		members = []map[string]string{
			{"@odata.id": "/redfish/v1/Chassis/Chassis_0"},
			{"@odata.id": "/redfish/v1/Chassis/CX_1"},
			{"@odata.id": "/redfish/v1/Chassis/CX_0"},
		}
	}
	writeJSONResponse(w, map[string]interface{}{
		"@odata.id": "/redfish/v1/Chassis",
		"Members":   members,
	})
}

// handleGetCXChassis returns one ConnectX chassis on a CMX node.
func (r *RedfishMockServer) handleGetCXChassis(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.cxChassisError {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	id := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
	label := "NIC 0"
	ordinal := 0
	serial := "MT2510CX0"
	if id == "CX_1" {
		label = "NIC 1"
		ordinal = 1
		serial = "MT2510CX1"
	}
	writeJSONResponse(w, map[string]interface{}{
		"@odata.id":    "/redfish/v1/Chassis/" + id,
		"Id":           id,
		"Model":        "ConnectX-9 800GE 2P NIC",
		"PartNumber":   "900-9X9CX-00CX-ST0",
		"SerialNumber": serial,
		"Location": map[string]interface{}{
			"PartLocation": map[string]interface{}{
				"ServiceLabel":         label,
				"LocationOrdinalValue": ordinal,
			},
		},
	})
}

// handleGetChassis handles chassis information requests
func (r *RedfishMockServer) handleGetChassis(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.chassisError {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("BMC chassis endpoint unavailable"))
		return
	}
	if r.chassisStatus != 0 && r.chassisStatus != http.StatusOK {
		writeRedfishError(w, r.chassisStatus, "Base.1.18.1.ResourceMissingAtURI", "Chassis resource unavailable")
		return
	}

	chassisID := "Card1"
	defaultModel := "BlueField-3 DPU"
	switch r.dpuVersion {
	case BF4:
		chassisID = "BlueField_0"
		defaultModel = "BlueField-4"
	case CMX:
		chassisID = "Chassis_0"
		defaultModel = "MGX CMX"
	}

	model := r.model
	if model == "" {
		model = defaultModel
	}

	serial := DpuSerialNumber
	if r.chassisSerial != "" {
		serial = r.chassisSerial
	}

	response := map[string]interface{}{
		"@odata.context": "/redfish/v1/$metadata#Chassis.Chassis",
		"@odata.id":      "/redfish/v1/Chassis/" + chassisID,
		"@odata.type":    "#Chassis.v1_20_0.Chassis",
		"Id":             chassisID,
		"Name":           "BlueField DPU Card",
		"Model":          model,
		"PartNumber":     DpuOPN,
		"SerialNumber":   serial,
		"Status": map[string]interface{}{
			"State":  "Enabled",
			"Health": "OK",
		},
	}

	writeJSONResponse(w, response)
}

// handleGetErotChassis handles ERoT chassis information requests.
func (r *RedfishMockServer) handleGetErotChassis(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.erotChassisError {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("ERoT chassis endpoint unavailable"))
		return
	}

	response := map[string]interface{}{
		"@odata.context": "/redfish/v1/$metadata#Chassis.Chassis",
		"@odata.id":      "/redfish/v1/Chassis/BlueField_ERoT_BMC_0",
		"@odata.type":    "#Chassis.v1_20_0.Chassis",
		"Id":             "BlueField_ERoT_BMC_0",
		"Name":           "BlueField ERoT BMC",
	}

	if r.erotChassisOemPresent {
		nvidiaOem := map[string]interface{}{}
		if r.erotBackgroundCopyStatusPresent {
			status := r.erotBackgroundCopyStatus
			if status == "" {
				status = "Completed"
			}
			nvidiaOem["BackgroundCopyStatus"] = status
		}
		response["Oem"] = map[string]interface{}{"Nvidia": nvidiaOem}
	}

	writeJSONResponse(w, response)
}

// handleInstallBFB handles BFB installation requests
func (r *RedfishMockServer) handleInstallBFB(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.installBFBStatus != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(r.installBFBStatus)
		if r.installBFBBody != "" {
			_, _ = w.Write([]byte(r.installBFBBody))
		}
		return
	}

	if r.concurrentUpdateBusyRemaining > 0 {
		r.concurrentUpdateBusyRemaining--
		r.concurrentUpdateBusyServed++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		writeJSONResponse(w, map[string]interface{}{
			"error": map[string]interface{}{
				"message": "Another update is in progress",
			},
		})
		return
	}

	r.bmcVersion = "24.10-17"
	r.simpleUpdatePOSTs.Add(1)

	taskInfo := map[string]interface{}{
		"@odata.context": "/redfish/v1/$metadata#Task.Task",
		"@odata.id":      "/redfish/v1/TaskService/Tasks/0",
		"@odata.type":    "#Task.v1_10_0.Task",
		"Id":             "0",
		"Name":           "BFB Install Task",
	}

	w.WriteHeader(http.StatusAccepted)
	writeJSONResponse(w, taskInfo)
}

// GetSimpleUpdatePOSTs returns how many SimpleUpdate requests (BFB, BF4 ISO and config) the mock
// accepted.
func (r *RedfishMockServer) GetSimpleUpdatePOSTs() int {
	return int(r.simpleUpdatePOSTs.Load())
}

// handleUpdateService handles GET (info) and POST (firmware push) requests
func (r *RedfishMockServer) handleUpdateService(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodGet:
		response := map[string]interface{}{
			"@odata.context": "/redfish/v1/$metadata#UpdateService.UpdateService",
			"@odata.id":      client.RedfishAPIs.Path("APIUpdateFW"),
			"@odata.type":    "#UpdateService.v1_10_0.UpdateService",
			"Id":             "UpdateService",
			"Name":           "Update Service",
		}
		writeJSONResponse(w, response)
	case http.MethodPost:
		w.WriteHeader(http.StatusAccepted)
		writeJSONResponse(w, map[string]interface{}{
			"@odata.id": "/redfish/v1/TaskService/Tasks/0",
			"Id":        "0",
		})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// CMXFirmwareMember is one CMX FirmwareInventory member the mock serves.
type CMXFirmwareMember struct {
	Version         string
	InactiveVersion string
}

// handleFirmwareInventoryCollection serves the FirmwareInventory collection.
func (r *RedfishMockServer) handleFirmwareInventoryCollection(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ids := r.firmwareInventoryIDs()
	members := make([]map[string]interface{}, 0, len(ids))
	for _, id := range ids {
		members = append(members, map[string]interface{}{
			"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory/" + id,
		})
	}
	writeJSONResponse(w, map[string]interface{}{
		"@odata.id":           "/redfish/v1/UpdateService/FirmwareInventory",
		"Members":             members,
		"Members@odata.count": len(members),
	})
}

// firmwareInventoryIDs lists the firmware members GET FirmwareInventory returns.
func (r *RedfishMockServer) firmwareInventoryIDs() []string {
	if r.cmxFirmware != nil {
		ids := make([]string, 0, len(r.cmxFirmware))
		for id := range r.cmxFirmware {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		return ids
	}
	if r.dpuVersion == CMX {
		return []string{
			client.CMXFirmwareBMC,
			client.CMXFirmwareERoT,
			client.CMXFirmwareSBIOS,
			client.CMXFirmwareSBIOSFMC,
			client.CMXFirmwareCX0,
			client.CMXFirmwareCX1,
		}
	}
	return []string{"BlueField_FW_BMC_0", "BlueField_FW_ERoT_BMC_0", "BlueField_FW_CPU_0", "BlueField_FW_NIC_0"}
}

// handleCheckFirmwareInventory handles firmware inventory version requests.
func (r *RedfishMockServer) handleCheckFirmwareInventory(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := path.Base(req.URL.Path)
	if member, ok := r.cmxFirmware[id]; ok {
		writeJSONResponse(w, firmwareMemberResponse(id, member.Version, member.InactiveVersion))
		return
	}
	if r.cmxFirmware != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"Base.1.0.ResourceMissingAtURI"}}`))
		return
	}
	version := r.firmwareVersionForPath(req.URL.Path)
	// A BMC with nothing staged - or one that does not implement the _pending members at all -
	// answers with a Redfish error rather than an inventory entry.
	if version == "" && strings.HasSuffix(req.URL.Path, "_pending") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"Base.1.0.ResourceMissingAtURI"}}`))
		return
	}
	writeJSONResponse(w, firmwareMemberResponse(id, version, ""))
}

// firmwareMemberResponse is one FirmwareInventory member.
func firmwareMemberResponse(id, version, inactive string) map[string]interface{} {
	body := map[string]interface{}{
		"@odata.id": "/redfish/v1/UpdateService/FirmwareInventory/" + id,
		"Id":        id,
		"Version":   version,
	}
	if inactive != "" {
		body["Oem"] = map[string]interface{}{
			"Nvidia": map[string]interface{}{
				"InactiveFirmwareSlot": map[string]interface{}{"Version": inactive},
			},
		}
	}
	return body
}

// SetCMXFirmware replaces the CMX FirmwareInventory the mock serves. An empty map serves an empty
// inventory; the default inventory is served only until SetCMXFirmware is first called.
func (r *RedfishMockServer) SetCMXFirmware(members map[string]CMXFirmwareMember) {
	copied := make(map[string]CMXFirmwareMember, len(members))
	for id, member := range members {
		copied[id] = member
	}
	r.cmxFirmware = copied
}

func (r *RedfishMockServer) firmwareVersionForPath(path string) string {
	switch {
	case strings.HasSuffix(path, "BlueField_FW_BMC_0_pending"):
		return r.pendingBMCVersion
	case strings.HasSuffix(path, "BlueField_FW_ERoT_BMC_0_pending"):
		return r.pendingBMCErotVersion
	case strings.HasSuffix(path, "BlueField_FW_CPU_0_pending"):
		return r.pendingSBIOSVersion
	case strings.HasSuffix(path, "BlueField_FW_NIC_0_pending"):
		return r.pendingNICVersion
	case strings.HasSuffix(path, "BlueField_FW_ERoT_BMC_0"):
		return r.bmcErotVersionOrDefault()
	case strings.HasSuffix(path, "BlueField_FW_CPU_0"), strings.HasSuffix(path, "DPU_UEFI"):
		return r.sbiosVersionOrDefault()
	case strings.HasSuffix(path, "BlueField_FW_NIC_0"), strings.HasSuffix(path, "DPU_NIC"):
		return r.nicVersionOrDefault()
	case strings.HasSuffix(path, "BlueField_FW_BMC_0"), strings.HasSuffix(path, "BMC_Firmware"):
		return r.bmcVersion
	case strings.HasSuffix(path, "DPU_BOARD"):
		// On BF3 the DPU_BOARD inventory reports the board PSID, not a firmware version.
		return DpuPSID75
	default:
		return r.bmcVersion
	}
}

func (r *RedfishMockServer) bmcErotVersionOrDefault() string {
	if r.bmcErotVersion != "" {
		return r.bmcErotVersion
	}
	return r.bmcVersion
}

func (r *RedfishMockServer) sbiosVersionOrDefault() string {
	if r.sbiosVersion != "" {
		return r.sbiosVersion
	}
	return r.bmcVersion
}

func (r *RedfishMockServer) nicVersionOrDefault() string {
	if r.nicVersion != "" {
		return r.nicVersion
	}
	return r.bmcVersion
}

// handleUpdateBluefieldFirmwareMultipart handles PLDM firmware multipart upload requests.
func (r *RedfishMockServer) handleUpdateBluefieldFirmwareMultipart(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.pldmMultipartPOSTs.Add(1)
	r.captureMultipartUpdate(req)

	taskInfo := map[string]interface{}{
		"@odata.context": "/redfish/v1/$metadata#Task.Task",
		"@odata.id":      "/redfish/v1/TaskService/Tasks/0",
		"@odata.type":    "#Task.v1_10_0.Task",
		"Id":             r.updateTaskID,
		"Name":           "PLDM Firmware Update Task",
	}

	w.WriteHeader(http.StatusAccepted)
	writeJSONResponse(w, taskInfo)
}

// GetPldmMultipartPOSTs returns how many update-multipart POSTs the mock has accepted.
func (r *RedfishMockServer) GetPldmMultipartPOSTs() int {
	return int(r.pldmMultipartPOSTs.Load())
}

// captureMultipartUpdate records the UpdateParameters and UpdateFile of one multipart push.
func (r *RedfishMockServer) captureMultipartUpdate(req *http.Request) {
	r.lastForceUpdate.Store(false)
	reader, err := req.MultipartReader()
	if err != nil {
		return
	}
	for {
		part, err := reader.NextPart()
		if err != nil {
			return
		}
		body, err := io.ReadAll(part)
		if err != nil {
			return
		}
		switch part.FormName() {
		case "UpdateParameters":
			var params struct {
				ForceUpdate bool `json:"ForceUpdate"`
			}
			if err := json.Unmarshal(body, &params); err != nil {
				return
			}
			r.lastForceUpdate.Store(params.ForceUpdate)
			r.lastUpdateParameters.Store(string(body))
		case "UpdateFile":
			// body is owned by this handler, so it is stored without a second copy of the package.
			r.lastUpdateFile.Store(body)
		}
	}
}

// GetLastForceUpdate reports whether the most recent PLDM multipart update requested ForceUpdate.
func (r *RedfishMockServer) GetLastForceUpdate() bool {
	return r.lastForceUpdate.Load()
}

// GetLastUpdateParameters returns the UpdateParameters JSON of the most recent multipart update.
func (r *RedfishMockServer) GetLastUpdateParameters() string {
	parameters, _ := r.lastUpdateParameters.Load().(string)
	return parameters
}

// GetLastUpdateFile returns a copy of the UpdateFile body of the most recent multipart update, so
// a caller cannot change the stored upload.
func (r *RedfishMockServer) GetLastUpdateFile() []byte {
	file, _ := r.lastUpdateFile.Load().([]byte)
	return append([]byte(nil), file...)
}

// handleActivatePendingBundle handles pending bundle activation requests.
func (r *RedfishMockServer) handleActivatePendingBundle(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	w.WriteHeader(http.StatusOK)
	writeJSONResponse(w, map[string]interface{}{
		"@odata.id": "/" + client.RedfishAPIs.Path("APIActivatePendingBundle"),
	})
}

// handleGetTask handles task information requests
func (r *RedfishMockServer) handleGetTask(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Allow tests to inject a non-200 response (e.g., 404 / 500) plus an
	// arbitrary body to exercise the error-classification paths.
	if r.taskHTTPStatus != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(r.taskHTTPStatus)
		if r.taskHTTPBody != "" {
			_, _ = w.Write([]byte(r.taskHTTPBody))
		}
		return
	}

	if r.taskProgressError {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		writeJSONResponse(w, map[string]interface{}{"error": "BMC task endpoint unavailable"})
		return
	}

	taskInfo := map[string]interface{}{
		"@odata.context":  "/redfish/v1/$metadata#Task.Task",
		"@odata.id":       "/redfish/v1/TaskService/Tasks/0",
		"@odata.type":     "#Task.v1_10_0.Task",
		"Id":              "0",
		"Name":            "Update Service",
		"TaskState":       r.taskState,
		"PercentComplete": r.taskPercent(),
	}
	if r.taskStatus != "" {
		taskInfo["TaskStatus"] = r.taskStatus
	}

	// Add messages if the task failed
	if (r.taskState == "Exception" || r.taskStatus == "Critical") && len(r.taskMessages) > 0 {
		taskInfo["Messages"] = r.taskMessages
	}

	writeJSONResponse(w, taskInfo)
}

// handleGetSELEntries handles GET requests to LogServices/SEL/Entries.
// Returns an empty Members[] when the test hasn't injected entries.
func (r *RedfishMockServer) handleGetSELEntries(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	members := r.selEntries
	if members == nil {
		members = []client.SELEntry{}
	}

	systemID := "Bluefield"
	url := strings.ReplaceAll(client.RedfishAPIs.Path("APIGetSELEntries"), "{SYSTEM_ID}", systemID)
	writeJSONResponse(w, map[string]interface{}{
		"@odata.id":           "/" + url,
		"@odata.type":         "#LogEntryCollection.LogEntryCollection",
		"Description":         "Collection of System Event Log Entries",
		"Members":             members,
		"Members@odata.count": len(members),
		"Name":                "System Event Log Entries",
	})
}

func (r *RedfishMockServer) handleGetManagers(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	response := map[string]interface{}{
		"@odata.context": "/redfish/v1/$metadata#Managers.Managers",
		"@odata.id":      "/redfish/v1/Managers",
		"@odata.type":    "#Managers.v1_10_0.Managers",
		"Id":             "Managers",
		"Name":           "Managers",
		"Members": []map[string]interface{}{
			{
				"@odata.id": "/redfish/v1/Managers/Bluefield_BMC",
			},
		},
	}

	writeJSONResponse(w, response)
}

// handleGetServerCert returns the certificate the mock BMC is "serving" on its HTTPS endpoint.
// It echoes the mock TLS server's own leaf certificate so cold-start expiry backfill in rotation
// tests parses a real, far-future NotAfter.
func (r *RedfishMockServer) handleGetServerCert(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSONResponse(w, map[string]interface{}{
		"@odata.id":         "/redfish/v1/Managers/Bluefield_BMC/NetworkProtocol/HTTPS/Certificates/1",
		"CertificateString": string(r.GetServerCertPEM()),
		"CertificateType":   "PEM",
	})
}

// handleInstallTruststoreCert serves the BMC truststore certificate collection (setUpMTLS step 1).
// GET lists what is installed, which is nothing until something installs it; POST installs one, or
// refuses with HTTP 500 once the store holds TruststoreCapacity of them, as the BMC does.
func (r *RedfishMockServer) handleInstallTruststoreCert(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodGet:
		r.mu.RLock()
		ids := make([]int, 0, len(r.truststore))
		for id := range r.truststore {
			ids = append(ids, id)
		}
		r.mu.RUnlock()
		sort.Ints(ids)

		members := make([]interface{}, 0, len(ids))
		for _, id := range ids {
			members = append(members, map[string]interface{}{"@odata.id": truststoreCertURI(id)})
		}
		writeJSONResponse(w, map[string]interface{}{
			"Members":             members,
			"Members@odata.count": len(members),
		})
	case http.MethodPost:
		var body struct {
			CertificateString string `json:"CertificateString"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			http.Error(w, "Malformed JSON", http.StatusBadRequest)
			return
		}

		r.mu.Lock()
		if len(r.truststore) >= TruststoreCapacity {
			r.mu.Unlock()
			klog.InfoS("Mock BMC refused truststore install, store is full", "capacity", TruststoreCapacity)
			http.Error(w, "The truststore is full", http.StatusInternalServerError)
			return
		}
		id := r.nextTruststoreID
		r.nextTruststoreID++
		r.truststore[id] = body.CertificateString
		r.mu.Unlock()

		writeJSONResponse(w, map[string]interface{}{"@odata.id": truststoreCertURI(id)})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleTruststoreCert serves one member of the truststore collection: GET returns the certificate
// so a caller can fingerprint what is installed, DELETE frees the slot.
func (r *RedfishMockServer) handleTruststoreCert(w http.ResponseWriter, req *http.Request) {
	id, err := strconv.Atoi(path.Base(req.URL.Path))
	if err != nil {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}

	switch req.Method {
	case http.MethodGet:
		r.mu.RLock()
		certPEM, found := r.truststore[id]
		r.mu.RUnlock()
		if !found {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		writeJSONResponse(w, map[string]interface{}{
			"@odata.id":         truststoreCertURI(id),
			"Id":                strconv.Itoa(id),
			"CertificateString": certPEM,
			"CertificateType":   "PEM",
		})
	case http.MethodDelete:
		r.mu.Lock()
		_, found := r.truststore[id]
		delete(r.truststore, id)
		r.mu.Unlock()
		if !found {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// truststoreCertURI returns the Redfish URL of the truststore certificate member with the given index.
func truststoreCertURI(id int) string {
	return fmt.Sprintf("/redfish/v1/Managers/Bluefield_BMC/Truststore/Certificates/%d", id)
}

// SeedTruststoreCerts installs certificates without going through Redfish, for tests that need the
// store to already hold something, a full one included.
func (r *RedfishMockServer) SeedTruststoreCerts(certPEMs ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, certPEM := range certPEMs {
		r.truststore[r.nextTruststoreID] = certPEM
		r.nextTruststoreID++
	}
}

// TruststoreCerts returns the installed certificates by member index.
func (r *RedfishMockServer) TruststoreCerts() map[int]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	installed := make(map[int]string, len(r.truststore))
	for id, certPEM := range r.truststore {
		installed[id] = certPEM
	}
	return installed
}

// handleEnableMTLS acknowledges enabling mTLS on the BMC (setUpMTLS step 3).
func (r *RedfishMockServer) handleEnableMTLS(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPatch {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSONResponse(w, map[string]interface{}{})
}

// handleReplaceCert acknowledges a server-certificate replacement request used by rotation tests.
// When replaceCertError is set it returns 500 to emulate a BMC rejecting the certificate (e.g. the
// issued cert no longer matches the BMC's current key pair).
func (r *RedfishMockServer) handleReplaceCert(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.replaceCertError {
		// Mirror a real BMC: a JSON error body with a 500 status (e.g. issued cert/key mismatch).
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": map[string]interface{}{
				"code":    "Base.1.18.1.InternalError",
				"message": "The request failed due to an internal service error.",
			},
		})
		return
	}
	writeJSONResponse(w, map[string]interface{}{})
}

// handleFactoryReset implements Manager.ResetToDefaults. It returns every managed account to the
// factory default password, moves LastResetTime to the reboot, and takes the BMC offline for the
// configured reboot window, which is how DPF detects that the reset landed.
func (r *RedfishMockServer) handleFactoryReset(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.mu.Lock()
	if r.factoryResetStatus != 0 {
		status, body := r.factoryResetStatus, r.factoryResetBody
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if body == "" {
			body = "{}"
		}
		_, _ = w.Write([]byte(body))
		return
	}
	r.factoryResetRequests++
	r.password = defaultBMCPassword
	r.serviceAccountPassword = defaultBMCPassword
	r.passwordChangeRequired = true
	r.uefiFactoryResetLocked()
	r.bmcLastResetTime = time.Now().UTC().Format(time.RFC3339)
	if r.factoryResetOffline > 0 {
		r.offlineUntil = time.Now().Add(r.factoryResetOffline)
	}
	r.mu.Unlock()

	writeJSONResponse(w, map[string]interface{}{})
}

// handleAccount serves the Redfish account resources DPF writes passwords to. Only PATCH is
// implemented, which is all the client uses.
func (r *RedfishMockServer) handleAccount(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPatch {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	account := path.Base(req.URL.Path)
	var body struct {
		Password string `json:"Password"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.accountPatches = append(r.accountPatches, account)

	switch account {
	case client.BF4ServiceUser:
		if r.dpuVersion != BF4 {
			writeRedfishError(w, http.StatusNotFound,
				"Base.1.18.1.ResourceMissingAtURI", "The resource at the URI /redfish/v1/AccountService/Accounts/service was not found.")
			return
		}
		r.serviceAccountPassword = body.Password
	case r.redfishUser():
		r.password = body.Password
		// Changing the Redfish user password is what clears PasswordChangeRequired on a real BMC.
		r.passwordChangeRequired = false
	default:
		writeRedfishError(w, http.StatusNotFound,
			"Base.1.18.1.ResourceMissingAtURI", "The resource at the URI "+req.URL.Path+" was not found.")
		return
	}

	writeJSONResponse(w, map[string]interface{}{})
}

// writePasswordChangeRequired writes the top-level @Message.ExtendedInfo body BlueField BMCs
// return on Managers / UpdateService / FirmwareInventory after a factory reset.
func writePasswordChangeRequired(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"@Message.ExtendedInfo": []map[string]interface{}{
			{
				"@odata.type":     "#Message.v1_1_1.Message",
				"Message":         "The password provided for this account must be changed before access is granted.  PATCH the Password property for this account located at the target URI '/redfish/v1/AccountService/Accounts/root' to complete this process.",
				"MessageArgs":     []string{"/redfish/v1/AccountService/Accounts/root"},
				"MessageId":       "Base.1.18.1.PasswordChangeRequired",
				"MessageSeverity": "Critical",
				"Resolution":      "Change the password for this account using a PATCH to the Password property at the URI provided.",
			},
		},
	})
}

// writeRedfishError writes a DMTF-shaped Redfish error body, so error-message extraction in the
// client is exercised the same way a real BMC would exercise it.
func writeRedfishError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{
			"code":    code,
			"message": message,
			"@Message.ExtendedInfo": []map[string]interface{}{
				{"Message": message, "MessageId": code},
			},
		},
	})
}

// SetPasswordChangeRequired forces the PasswordChangeRequired gate on or off. Factory reset turns
// it on automatically; tests that start the BMC already on the factory default use this to skip
// the reset.
func (r *RedfishMockServer) SetPasswordChangeRequired(required bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.passwordChangeRequired = required
}

// SetEnforceBasicAuth makes the mock reject requests that do not carry the Redfish user's current
// credentials, so 401 paths are actually exercised.
func (r *RedfishMockServer) SetEnforceBasicAuth(enforce bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.enforceBasicAuth = enforce
}

// SetFactoryResetOfflineDuration sets how long the mock BMC is unreachable after it accepts a
// factory reset, emulating the reboot.
func (r *RedfishMockServer) SetFactoryResetOfflineDuration(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factoryResetOffline = d
}

// SetFactoryResetResponse overrides the response to ResetToDefaults. A status of 0 restores the
// default behavior of accepting the reset.
func (r *RedfishMockServer) SetFactoryResetResponse(status int, body string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.factoryResetStatus = status
	r.factoryResetBody = body
}

// DefaultPasswordAttempts returns how many requests presented the factory default password.
func (r *RedfishMockServer) DefaultPasswordAttempts() int64 {
	return r.defaultPasswordAttempts.Load()
}

// CredentialPasswordAttempts returns how many requests presented a password other than the factory default.
func (r *RedfishMockServer) CredentialPasswordAttempts() int64 {
	return r.credentialPasswordAttempts.Load()
}

// SetFactoryDefaultProbeUnavailable makes logins that present the factory default password get 503
// instead of a rejection, as if that probe timed out. Other passwords are unaffected.
func (r *RedfishMockServer) SetFactoryDefaultProbeUnavailable(unavailable bool) {
	r.factoryDefaultProbeUnavailable.Store(unavailable)
}

// GetFactoryResetRequests returns how many ResetToDefaults requests the mock has accepted.
func (r *RedfishMockServer) GetFactoryResetRequests() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.factoryResetRequests
}

// GetAccountPatches returns the accounts whose password was PATCHed, in the order the mock saw them.
func (r *RedfishMockServer) GetAccountPatches() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.accountPatches...)
}

// GetServiceAccountPassword returns the password currently set on the ssh-only service account.
func (r *RedfishMockServer) GetServiceAccountPassword() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.serviceAccountPassword
}

// GetPassword returns the password currently set on the Redfish user.
func (r *RedfishMockServer) GetPassword() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.password
}

// SetPassword sets the password the mock expects for the Redfish user.
func (r *RedfishMockServer) SetPassword(password string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.password = password
}

// handleResetBMC implements Manager.Reset. It only records the request: the BMC going away and
// LastResetTime moving on are driven by the test through SetBMCManagerDown and
// BumpBMCLastResetTime, so a test can hold the BMC in every intermediate state.
// handleAuxPowerReset serves NvidiaChassis.AuxPowerReset on the CMX BMC chassis.
func (r *RedfishMockServer) handleAuxPowerReset(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		ResetType string `json:"ResetType"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	status := r.auxPowerResetStatus
	// The client treats 200, 202 and 204 as an accepted reset, so only those are counted.
	accepted := status == 0 || status == http.StatusOK || status == http.StatusAccepted || status == http.StatusNoContent
	if accepted {
		r.auxPowerResetRequests++
		r.lastAuxPowerResetType = body.ResetType
	}
	r.mu.Unlock()
	if status != 0 && status != http.StatusOK {
		w.WriteHeader(status)
		return
	}
	w.WriteHeader(http.StatusOK)
	writeJSONResponse(w, map[string]interface{}{})
}

// SetAuxPowerResetStatus overrides the status returned by AuxPowerReset. Zero restores 200 with an
// empty JSON body. Any other status is sent as it is, with no body. A request answered with 200,
// 202 or 204 is counted as accepted; a request answered with any other status is not counted.
func (r *RedfishMockServer) SetAuxPowerResetStatus(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.auxPowerResetStatus = status
}

// GetAuxPowerResetRequests returns how many AuxPowerReset requests the mock accepted.
func (r *RedfishMockServer) GetAuxPowerResetRequests() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.auxPowerResetRequests
}

// GetLastAuxPowerResetType returns the ResetType of the most recent accepted AuxPowerReset.
func (r *RedfishMockServer) GetLastAuxPowerResetType() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.lastAuxPowerResetType
}

// handleCommitImage serves NvidiaUpdateService.CommitImage on the CMX BMC.
func (r *RedfishMockServer) handleCommitImage(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.mu.Lock()
	status := r.commitImageStatus
	// The client accepts 200, 202 and 204, so the mock counts all three. Other statuses are errors.
	if status == 0 || status == http.StatusOK || status == http.StatusAccepted || status == http.StatusNoContent {
		r.commitImageRequests++
	}
	r.mu.Unlock()
	if status != 0 && status != http.StatusOK {
		w.WriteHeader(status)
		return
	}
	w.WriteHeader(http.StatusOK)
	writeJSONResponse(w, map[string]interface{}{})
}

// SetCommitImageStatus overrides the status returned by CommitImage. Zero restores 200. A request
// answered with 200, 202 or 204 is counted as accepted; any other status is not counted.
func (r *RedfishMockServer) SetCommitImageStatus(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commitImageStatus = status
}

// GetCommitImageRequests returns how many CommitImage requests the mock accepted.
func (r *RedfishMockServer) GetCommitImageRequests() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.commitImageRequests
}

func (r *RedfishMockServer) handleResetBMC(w http.ResponseWriter, req *http.Request) {
	var body struct {
		ResetType string `json:"ResetType"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		writeRedfishError(w, http.StatusBadRequest, "Base.1.18.1.MalformedJSON", err.Error())
		return
	}
	switch body.ResetType {
	case forceRestartResetType, "GracefulRestart":
	default:
		writeRedfishError(w, http.StatusBadRequest, "Base.1.18.1.ActionParameterNotSupported", "Unsupported ResetType "+body.ResetType)
		return
	}

	r.mu.Lock()
	r.bmcResetRequests++
	r.bmcResetTypes = append(r.bmcResetTypes, body.ResetType)
	status := r.bmcResetStatus
	r.mu.Unlock()
	if status != 0 && status != http.StatusOK {
		writeRedfishError(w, status, "Base.1.18.1.InternalError", "Manager.Reset failed")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	response := map[string]interface{}{
		"@Message.ExtendedInfo": []map[string]interface{}{
			{
				"@odata.type":     "#Message.v1_1_1.Message",
				"Message":         "The request completed successfully.",
				"MessageId":       "Base.1.18.1.Success",
				"MessageSeverity": "OK",
				"Resolution":      "None.",
			},
		},
	}
	json.NewEncoder(w).Encode(response) //nolint: errcheck
}

// SetBMCResetStatus overrides the status Manager.Reset answers with. A status of 0 restores the
// default of accepting the reset with 200. Failed requests still count in GetBMCResetRequests.
func (r *RedfishMockServer) SetBMCResetStatus(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bmcResetStatus = status
}

// GetBMCResetRequests returns how many well-formed Manager.Reset requests the mock received.
func (r *RedfishMockServer) GetBMCResetRequests() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.bmcResetRequests
}

// GetBMCResetTypes returns the ResetType of every accepted Manager.Reset, in order.
func (r *RedfishMockServer) GetBMCResetTypes() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]string(nil), r.bmcResetTypes...)
}

// SetBMCManagerDown makes GET Managers/<id> answer 503, like a BMC that is still rebooting.
func (r *RedfishMockServer) SetBMCManagerDown(down bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bmcManagerDown = down
}

// GetBMCLastResetTime returns the Manager LastResetTime the mock currently reports.
func (r *RedfishMockServer) GetBMCLastResetTime() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.bmcLastResetTime
}

// SetIgnoreBootOverrideEnabled makes PATCH Settings leave BootSourceOverrideEnabled as it is, like a
// BMC that accepts the boot override target but does not arm it for one boot. GET Settings then
// reports Disabled.
func (r *RedfishMockServer) SetIgnoreBootOverrideEnabled(ignore bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ignoreBootOverrideEnabled = ignore
	if ignore {
		r.bootSourceOverrideEnabled = "Disabled"
	}
}

// SetBMCLastResetTime overrides the Manager LastResetTime the mock reports. An empty value is a
// manager response that carries no LastResetTime.
func (r *RedfishMockServer) SetBMCLastResetTime(lastResetTime string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bmcLastResetTime = lastResetTime
}

// BumpBMCLastResetTime moves the Manager LastResetTime forward, like a BMC that has rebooted.
func (r *RedfishMockServer) BumpBMCLastResetTime() {
	r.mu.Lock()
	defer r.mu.Unlock()
	last, err := time.Parse(time.RFC3339, r.bmcLastResetTime)
	if err != nil {
		last = time.Now().UTC()
	}
	r.bmcLastResetTime = last.Add(time.Minute).UTC().Format(time.RFC3339)
}

// SetNetworkDeviceFunctionStatus overrides the PF0 GET status for BF3 and BF4.
func (r *RedfishMockServer) SetNetworkDeviceFunctionStatus(status int) {
	r.networkDeviceFunctionStatus = status
}

// GetNetworkDeviceFunctionRequests returns how many PF0 GET requests the mock received.
func (r *RedfishMockServer) GetNetworkDeviceFunctionRequests() int {
	return int(r.networkDeviceFunctionRequests.Load())
}

func (r *RedfishMockServer) handleGetNetworkDeviceFunction(w http.ResponseWriter, req *http.Request) {
	r.networkDeviceFunctionRequests.Add(1)
	if r.networkDeviceFunctionStatus != 0 && r.networkDeviceFunctionStatus != http.StatusOK {
		writeRedfishError(w, r.networkDeviceFunctionStatus, "Base.1.18.1.GeneralError", "PF0 resource unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	response := map[string]interface{}{
		"@odata.id":      "/redfish/v1/Chassis/Card1/NetworkAdapters/NvidiaNetworkAdapter/NetworkDeviceFunctions/eth0f0",
		"Id":             "eth0f0",
		"NetDevFuncType": "Ethernet",
		"Ethernet": map[string]interface{}{
			"MACAddress": "00:1B:21:C0:8F:32",
			"MTUSize":    1500,
		},
	}
	json.NewEncoder(w).Encode(response) //nolint: errcheck
}

func (r *RedfishMockServer) handleGetNetworkDeviceFunctionBF4(w http.ResponseWriter, req *http.Request) {
	r.networkDeviceFunctionRequests.Add(1)
	if r.networkDeviceFunctionStatus != 0 && r.networkDeviceFunctionStatus != http.StatusOK {
		writeRedfishError(w, r.networkDeviceFunctionStatus, "Base.1.18.1.GeneralError", "PF0 resource unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	response := map[string]interface{}{
		"@odata.id":      "/redfish/v1/Chassis/BlueField_0/NetworkAdapters/BlueField_NIC_0/NetworkDeviceFunctions/0",
		"Id":             "0",
		"NetDevFuncType": "Ethernet",
		"Ethernet": map[string]interface{}{
			"PermanentMACAddress": "00:1B:21:C0:8F:32",
			"MTUSize":             1500,
		},
	}
	json.NewEncoder(w).Encode(response) //nolint: errcheck
}

func (r *RedfishMockServer) handleGetProductDescription(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.productDescriptionError {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		writeJSONResponse(w, map[string]interface{}{"error": "BMC unreachable"})
		return
	}
	systemID := getSystemID(r)

	response := map[string]interface{}{
		"@odata.id":   "/redfish/v1/Systems/" + systemID + "/Oem/Nvidia",
		"@odata.type": "#NvidiaComputerSystem.v1_0_0.NvidiaComputerSystem",
	}
	if r.dpuVersion == BF4 {
		// BF4 BMC does not expose Description or Mode on this resource.
		response["Actions"] = map[string]interface{}{
			"#SOC.ForceReset": map[string]interface{}{
				"target": "/redfish/v1/Systems/" + systemID + "/Oem/Nvidia/SOC.ForceReset",
			},
		}
	} else {
		response["Id"] = "NvidiaComputerSystem"
		response["Name"] = "Nvidia Computer System"
		response["Mode"] = r.dpuMode
	}
	writeJSONResponse(w, response)
}

func (r *RedfishMockServer) handleGetBios(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	attributes := map[string]interface{}{
		"NicMode":            r.dpuMode,
		"HostPrivilegeLevel": "Privileged",
	}
	r.addUEFIBiosAttributes(attributes)
	response := map[string]interface{}{
		"@odata.context": "/redfish/v1/$metadata#Bios.Bios",
		"@odata.id":      "/redfish/v1/Systems/Bluefield/Bios",
		"@odata.type":    "#Bios.v1_2_0.Bios",
		"Id":             "Bios",
		"Name":           "BIOS Configuration",
		"Attributes":     attributes,
	}

	writeJSONResponse(w, response)
}

func (r *RedfishMockServer) handleSetBiosSettings(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodGet {
		r.handleGetBiosSettings(w, req)
		return
	}
	if req.Method != http.MethodPatch {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if body, err := io.ReadAll(req.Body); err == nil && r.stageUEFIPasswordSettings(w, body) {
		return
	}

	w.WriteHeader(http.StatusOK)
	response := map[string]interface{}{
		"@odata.id": "/redfish/v1/Systems/Bluefield/Bios/Settings",
	}
	writeJSONResponse(w, response)
}

func (r *RedfishMockServer) handleSetMode(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var body map[string]interface{}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if mode, ok := body["Mode"].(string); ok {
		r.dpuMode = mode
	}

	w.WriteHeader(http.StatusOK)
	response := map[string]interface{}{
		"@odata.id": "/redfish/v1/Systems/Bluefield/Oem/Nvidia/Actions/Mode.Set",
	}
	writeJSONResponse(w, response)
}

// SetNicMode sets the current NIC mode for the mock server
func (r *RedfishMockServer) SetNicMode(mode string) {
	r.dpuMode = mode
}

// GetNicMode returns the current NIC mode
func (r *RedfishMockServer) GetNicMode() string {
	return r.dpuMode
}

// SetSecureBootEnable sets the configured Secure Boot state (for next boot)
func (r *RedfishMockServer) SetSecureBootEnable(enabled bool) {
	r.secureBootEnable = enabled
}

// GetSecureBootEnable returns the configured Secure Boot state
func (r *RedfishMockServer) GetSecureBootEnable() bool {
	return r.secureBootEnable
}

// SetSecureBootCurrentBoot sets the current boot session's Secure Boot state
func (r *RedfishMockServer) SetSecureBootCurrentBoot(enabled bool) {
	r.secureBootCurrentBoot = enabled
}

// GetSecureBootCurrentBoot returns the current boot session's Secure Boot state
func (r *RedfishMockServer) GetSecureBootCurrentBoot() bool {
	return r.secureBootCurrentBoot
}

// ApplySecureBootAfterReboot simulates the second reboot that applies Secure Boot configuration.
// Test code should call this explicitly after simulating two reboots:
//  1. First reboot: client.ForceRestartDPUArm() - applies BIOS config
//  2. Second reboot: client.ForceRestartDPUArm() + mock.ApplySecureBootAfterReboot() - activates Secure Boot
func (r *RedfishMockServer) ApplySecureBootAfterReboot() {
	r.secureBootCurrentBoot = r.secureBootEnable
}

// SetSecureBootError enables or disables Secure Boot endpoint error simulation for testing
func (r *RedfishMockServer) SetSecureBootError(simulateError bool) {
	r.secureBootError = simulateError
}

// SetSecureBootPatchError enables or disables Secure Boot PATCH-only error simulation.
// GET requests still succeed, allowing detection to pass while staging fails.
func (r *RedfishMockServer) SetSecureBootPatchError(simulateError bool) {
	r.secureBootPatchError = simulateError
}

// SetSystemError enables or disables GetSystem endpoint error simulation for testing
func (r *RedfishMockServer) SetSystemError(simulateError bool) {
	r.systemError = simulateError
}

// SetSystemPowerState overrides PowerState on GET System. Empty restores the default
// derived from armPoweredOff (On, or Paused when the Arm is shut down).
func (r *RedfishMockServer) SetSystemPowerState(state string) {
	r.systemPowerState = state
}

// SetResetSystemError enables or disables ResetSystem endpoint error simulation for testing
func (r *RedfishMockServer) SetResetSystemError(simulateError bool) {
	r.resetSystemError = simulateError
}

// GetLastResetType returns the last ComputerSystem.Reset ResetType or SOC.ForceReset action received, or empty if none.
func (r *RedfishMockServer) GetLastResetType() string {
	return r.lastResetType
}

// GetVirtualMediaImage returns the Image URI of the last InsertMedia on mediaID.
func (r *RedfishMockServer) GetVirtualMediaImage(mediaID string) string {
	return r.virtualMediaImages[mediaID]
}

// SetReplaceCertError enables or disables CertificateService.ReplaceCertificate error simulation,
// emulating a BMC that rejects the issued server certificate (e.g. key mismatch after a reboot).
func (r *RedfishMockServer) SetReplaceCertError(simulateError bool) {
	r.replaceCertError = simulateError
}

// SetProductDescriptionError enables or disables GetProductDescription endpoint error simulation.
func (r *RedfishMockServer) SetProductDescriptionError(simulateError bool) {
	r.productDescriptionError = simulateError
}

// SetTaskProgressError enables or disables CheckTaskProgress endpoint error simulation for testing
func (r *RedfishMockServer) SetTaskProgressError(simulateError bool) {
	r.taskProgressError = simulateError
}

// SetChassisError enables or disables GetChassis endpoint error simulation for testing
func (r *RedfishMockServer) SetChassisError(simulateError bool) {
	r.chassisError = simulateError
}

// SetCXChassisError enables or disables GetChassis error simulation for the ConnectX chassis on a CMX node.
func (r *RedfishMockServer) SetCXChassisError(simulateError bool) {
	r.cxChassisError = simulateError
}

// SetChassisStatus overrides the GetChassis HTTP status; zero restores the default 200.
func (r *RedfishMockServer) SetChassisStatus(status int) {
	r.chassisStatus = status
}

// SetErotChassisError enables or disables GetErotChassis endpoint error simulation for testing.
func (r *RedfishMockServer) SetErotChassisError(simulateError bool) {
	r.erotChassisError = simulateError
}

// SetErotBackgroundCopyStatus sets the BackgroundCopyStatus value returned by GetErotChassis.
func (r *RedfishMockServer) SetErotBackgroundCopyStatus(status string) {
	r.erotBackgroundCopyStatus = status
}

// SetErotChassisOemPresent controls whether Oem.Nvidia is included in the GetErotChassis response.
func (r *RedfishMockServer) SetErotChassisOemPresent(present bool) {
	r.erotChassisOemPresent = present
}

// SetErotBackgroundCopyStatusPresent controls whether BackgroundCopyStatus is included in Oem.Nvidia.
func (r *RedfishMockServer) SetErotBackgroundCopyStatusPresent(present bool) {
	r.erotBackgroundCopyStatusPresent = present
}

// SetOemLastState sets the ARM OS boot state for the mock server
func (r *RedfishMockServer) SetOemLastState(state string) {
	r.oemLastState = state
}

// SetBootLastState sets BootProgress.LastState returned by GET System (used by BF4 installing).
func (r *RedfishMockServer) SetBootLastState(state string) {
	r.bootLastState = state
}

// GetOemLastState returns the current ARM OS boot state
func (r *RedfishMockServer) GetOemLastState() string {
	return r.oemLastState
}

// SetDpuVersion sets the DPU version (BF3, BF4, or CMX), which affects the root service product string
func (r *RedfishMockServer) SetDpuVersion(version DpuVersion) {
	r.dpuVersion = version
}

// SetModel sets the DPU model string
func (r *RedfishMockServer) SetModel(model string) {
	r.model = model
}

// SetChassisSerialNumber sets the chassis serial number returned by the mock server
func (r *RedfishMockServer) SetChassisSerialNumber(serial string) {
	r.chassisSerial = serial
}

// SetBMCVersion sets the BMC firmware version returned by the mock server
func (r *RedfishMockServer) SetBMCVersion(version string) {
	r.bmcVersion = version
}

// SetFirmwareVersions sets the firmware versions returned by firmware inventory endpoints.
func (r *RedfishMockServer) SetFirmwareVersions(bmc, bmcErot, sbios, nic string) {
	r.bmcVersion = bmc
	r.bmcErotVersion = bmcErot
	r.sbiosVersion = sbios
	r.nicVersion = nic
}

// SetPendingFirmwareVersions sets the firmware versions exposed by BF4 _pending inventory entries.
func (r *RedfishMockServer) SetPendingFirmwareVersions(bmc, bmcErot, sbios, nic string) {
	r.pendingBMCVersion = bmc
	r.pendingBMCErotVersion = bmcErot
	r.pendingSBIOSVersion = sbios
	r.pendingNICVersion = nic
}

// SetArmPoweredOff sets whether GET System reports the DPU Arm as shut down, letting a test
// put the Arm back in a running state the way a host power cycle does.
func (r *RedfishMockServer) SetArmPoweredOff(poweredOff bool) {
	r.armPoweredOff.Store(poweredOff)
}

// GetArmShutdownRequests returns how many NvidiaChassis.Reset ArmShutdown requests the mock saw.
func (r *RedfishMockServer) GetArmShutdownRequests() int {
	return int(r.armShutdownRequests.Load())
}

// SetTaskState sets the task state for the mock server
func (r *RedfishMockServer) SetTaskState(state string) {
	r.taskState = state
}

// SetTaskStatus sets the task health status (e.g. "OK", "Critical") for the mock server
func (r *RedfishMockServer) SetTaskStatus(status string) {
	r.taskStatus = status
}

// SetTaskPercentComplete sets PercentComplete for GET task. The default is 100, and 0 reports a
// task that has just started.
func (r *RedfishMockServer) SetTaskPercentComplete(percent int) {
	r.taskPercentComplete = percent
}

// SetUpdateTaskID sets the task Id the PLDM multipart upload answers with. The default is "0", and
// an empty id models a BMC that accepts the upload without naming a task.
func (r *RedfishMockServer) SetUpdateTaskID(id string) {
	r.updateTaskID = id
}

// taskPercent is the PercentComplete GET task reports.
func (r *RedfishMockServer) taskPercent() int {
	return r.taskPercentComplete
}

// SetTaskMessages sets the task messages for the mock server
func (r *RedfishMockServer) SetTaskMessages(messages []map[string]interface{}) {
	r.taskMessages = messages
}

// SetConcurrentUpdateBusy configures the mock server to return HTTP 400
// "Another update is in progress" for the next N InstallBFB calls.
// After N calls the server returns the normal HTTP 202 Accepted response.
// The served counter is reset to 0 each time this is called.
func (r *RedfishMockServer) SetConcurrentUpdateBusy(count int) {
	r.concurrentUpdateBusyRemaining = count
	r.concurrentUpdateBusyServed = 0
}

// GetConcurrentUpdateBusyServed returns how many HTTP 400 "Another update
// is in progress" responses the mock server has actually sent.
func (r *RedfishMockServer) GetConcurrentUpdateBusyServed() int {
	return r.concurrentUpdateBusyServed
}

// SetTaskHTTPResponse forces handleGetTask to return the given HTTP status
// and raw body, bypassing the default JSON. Pass status=0 to restore default.
func (r *RedfishMockServer) SetTaskHTTPResponse(status int, body string) {
	r.taskHTTPStatus = status
	r.taskHTTPBody = body
}

// SetInstallBFBResponse forces handleInstallBFB to return the given HTTP status
// and raw body, bypassing the default HTTP 202 Accepted. Pass status=0 to
// restore the default. Used to simulate BMC errors such as a 404 when the BMC
// does not own rshim.
func (r *RedfishMockServer) SetInstallBFBResponse(status int, body string) {
	r.installBFBStatus = status
	r.installBFBBody = body
}

// SetSELEntries sets the entries returned by GET LogServices/SEL/Entries.
func (r *RedfishMockServer) SetSELEntries(entries []client.SELEntry) {
	r.selEntries = entries
}

// SetHostPrivilegeError enables or disables HostPrivilegeConfig PATCH endpoint error simulation for testing
func (r *RedfishMockServer) SetHostPrivilegeError(simulateError bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hostPrivilegeError = simulateError
}

// SetHostPrivilegeGetError enables or disables HostPrivilegeConfig GET endpoint error simulation for testing
func (r *RedfishMockServer) SetHostPrivilegeGetError(simulateError bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hostPrivilegeGetError = simulateError
}

// SetHostPrivilegeIgnorePatchCount makes the next n HostPrivilegeConfig PATCH requests return HTTP 200
// without updating hostPrivilegeMode, simulating the BMC bug where the setting does not take effect.
func (r *RedfishMockServer) SetHostPrivilegeIgnorePatchCount(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hostPrivilegeIgnorePatchCount = n
}

// GetHostPrivilegePatchCount returns how many HostPrivilegeConfig/Settings PATCHes the mock received.
func (r *RedfishMockServer) GetHostPrivilegePatchCount() int {
	return int(r.hostPrivilegePatchCount.Load())
}

// GetHostPrivilegeGetCount returns how many HostPrivilegeConfig GETs the mock received.
func (r *RedfishMockServer) GetHostPrivilegeGetCount() int {
	return int(r.hostPrivilegeGetCount.Load())
}

// SetHostPrivilegeMode sets the host privilege mode that GET returns, simulating a change made
// outside of Redfish (for example the DPU agent resetting the host privilege NV parameters).
func (r *RedfishMockServer) SetHostPrivilegeMode(mode string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hostPrivilegeMode = mode
}

// GetHostPrivilegeMode returns the current host privilege mode
func (r *RedfishMockServer) GetHostPrivilegeMode() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.hostPrivilegeMode
}

// SetBMCRShimEnabled sets the BmcRShimEnabled flag reported by GET Oem/Nvidia.
// PATCH enable does not flip this flag so tests can simulate async lag.
func (r *RedfishMockServer) SetBMCRShimEnabled(enabled bool) {
	r.bmcRShimEnabled = enabled
}

// GetBMCRShimPatchCount returns how many BMC RShim enable PATCHes the mock received.
func (r *RedfishMockServer) GetBMCRShimPatchCount() int {
	return int(r.bmcRShimPatchCount.Load())
}

// SetBMCRShimGetError enables or disables GET Oem/Nvidia error simulation for testing.
func (r *RedfishMockServer) SetBMCRShimGetError(simulateError bool) {
	r.bmcRShimGetError = simulateError
}

// handleHostRshimSet handles POST HostRshim.Set (DisableHostRshim).
func (r *RedfishMockServer) handleHostRshimSet(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSONResponse(w, map[string]interface{}{
		"@Message.ExtendedInfo": []map[string]interface{}{
			{
				"@odata.type":     "#Message.v1_1_1.Message",
				"Message":         "The request completed successfully.",
				"MessageId":       "Base.1.18.1.Success",
				"MessageSeverity": "OK",
				"Resolution":      "None.",
			},
		},
	})
}

// handleBMCRShimOem handles GET/PATCH Managers/Bluefield_BMC/Oem/Nvidia for BmcRShim.
// PATCH returns success without flipping BmcRShimEnabled; tests call SetBMCRShimEnabled.
func (r *RedfishMockServer) handleBMCRShimOem(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodGet:
		if r.bmcRShimGetError {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": "BMC RShim Oem endpoint unavailable"})
			return
		}
		writeJSONResponse(w, map[string]interface{}{
			"BmcRShim": map[string]interface{}{
				"BmcRShimEnabled": r.bmcRShimEnabled,
			},
		})
	case http.MethodPatch:
		r.bmcRShimPatchCount.Add(1)
		writeJSONResponse(w, map[string]interface{}{
			"@Message.ExtendedInfo": []map[string]interface{}{
				{
					"@odata.type":     "#Message.v1_1_1.Message",
					"Message":         "The request completed successfully.",
					"MessageId":       "Base.1.18.1.Success",
					"MessageSeverity": "OK",
					"Resolution":      "None.",
				},
			},
		})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleHostPrivilegeConfigSettings handles GET and PATCH requests to the HostPrivilegeConfig/Settings endpoint
func (r *RedfishMockServer) handleHostPrivilegeConfigSettings(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodGet:
		r.hostPrivilegeGetCount.Add(1)

		r.mu.RLock()
		getErr := r.hostPrivilegeGetError
		mode := r.hostPrivilegeMode
		r.mu.RUnlock()

		if getErr {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			writeJSONResponse(w, map[string]interface{}{"error": "HostPrivilegeConfig GET endpoint unavailable"})
			return
		}

		writeJSONResponse(w, map[string]interface{}{
			"@odata.id":     req.URL.Path,
			"@odata.type":   "#NvidiaHostPrivilegeConfig.v1_0_0.NvidiaHostPrivilegeConfig",
			"Id":            "Settings",
			"Name":          "Host Privilege Configuration Settings",
			"PrivilegeMode": mode,
		})
		return
	case http.MethodPatch:
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.hostPrivilegePatchCount.Add(1)

	r.mu.RLock()
	patchErr := r.hostPrivilegeError
	r.mu.RUnlock()

	if patchErr {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		writeJSONResponse(w, map[string]interface{}{"error": "HostPrivilegeConfig endpoint unavailable"})
		return
	}

	var body map[string]interface{}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	if mode, ok := body["PrivilegeMode"].(string); ok {
		r.mu.Lock()
		if r.hostPrivilegeIgnorePatchCount > 0 {
			r.hostPrivilegeIgnorePatchCount--
		} else {
			r.hostPrivilegeMode = mode
		}
		r.mu.Unlock()
	}

	w.WriteHeader(http.StatusOK)
	writeJSONResponse(w, map[string]interface{}{
		"@odata.id": req.URL.Path,
	})
}

// GetCertificate returns the server's TLS certificate in PEM format
func (r *RedfishMockServer) GetCertificate() []byte {
	if r.server == nil || r.server.Certificate() == nil {
		return nil
	}
	return r.server.Certificate().Raw
}

func (r *RedfishMockServer) bootProgressLastState() string {
	if r.bootLastState != "" {
		return r.bootLastState
	}
	return "OEM"
}

// handleVirtualMedia handles GET VirtualMedia and InsertMedia/EjectMedia for BF4 OS install.
func (r *RedfishMockServer) handleVirtualMedia(w http.ResponseWriter, req *http.Request) {
	const prefix = "/redfish/v1/Managers/Bluefield_BMC/VirtualMedia/"
	rest := strings.TrimPrefix(req.URL.Path, prefix)
	parts := strings.Split(rest, "/")
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	mediaID := parts[0]

	switch req.Method {
	case http.MethodGet:
		if len(parts) != 1 {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		writeJSONResponse(w, map[string]interface{}{
			"@odata.id":  req.URL.Path,
			"Id":         mediaID,
			"Inserted":   r.virtualMediaInserted[mediaID],
			"Image":      r.virtualMediaImages[mediaID],
			"MediaTypes": []string{"CD", "USBStick"},
		})
	case http.MethodPost:
		if len(parts) != 3 || parts[1] != "Actions" {
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		switch parts[2] {
		case "VirtualMedia.InsertMedia":
			var body struct {
				Image string `json:"Image"`
			}
			// Older callers post InsertMedia with an empty body. A missing image must not fail them.
			if err := json.NewDecoder(req.Body).Decode(&body); err == nil && body.Image != "" {
				r.virtualMediaImages[mediaID] = body.Image
			}
			r.virtualMediaInserted[mediaID] = true
		case "VirtualMedia.EjectMedia":
			r.virtualMediaInserted[mediaID] = false
			delete(r.virtualMediaImages, mediaID)
		default:
			http.Error(w, "Not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		writeJSONResponse(w, map[string]interface{}{
			"@odata.id": req.URL.Path,
		})
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleBluefieldSystemSettings handles GET/PATCH boot settings for BF4 OS install.
func (r *RedfishMockServer) handleBluefieldSystemSettings(w http.ResponseWriter, req *http.Request) {
	switch req.Method {
	case http.MethodGet:
		w.WriteHeader(http.StatusOK)
		writeJSONResponse(w, map[string]interface{}{
			"@odata.id": req.URL.Path,
			"Boot": map[string]interface{}{
				"BootSourceOverrideTarget":  r.bootSourceOverrideTarget,
				"BootSourceOverrideMode":    "UEFI",
				"BootSourceOverrideEnabled": r.bootSourceOverrideEnabled,
			},
		})
	case http.MethodPatch:
		var body struct {
			Boot struct {
				BootSourceOverrideTarget  string `json:"BootSourceOverrideTarget"`
				BootSourceOverrideEnabled string `json:"BootSourceOverrideEnabled"`
			} `json:"Boot"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		if body.Boot.BootSourceOverrideTarget != "" {
			r.bootSourceOverrideTarget = body.Boot.BootSourceOverrideTarget
		}
		if body.Boot.BootSourceOverrideEnabled != "" && !r.ignoreBootOverrideEnabled {
			r.bootSourceOverrideEnabled = body.Boot.BootSourceOverrideEnabled
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleChassisReset handles BF4 chassis ARM reset during OS install and the
// ArmShutdown used before a System Level Reset.
func (r *RedfishMockServer) handleChassisReset(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var body map[string]interface{}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	switch resetType, _ := body["ResetType"].(string); resetType {
	case "ArmShutdown":
		r.armShutdownRequests.Add(1)
		r.armPoweredOff.Store(true)
	case "ArmReset":
		r.armResetRequests.Add(1)
		r.armPoweredOff.Store(false)
		r.uefiBoot()
	default:
		http.Error(w, "Invalid reset type", http.StatusBadRequest)
		return
	}

	w.WriteHeader(http.StatusOK)
	writeJSONResponse(w, map[string]interface{}{
		"@odata.id": req.URL.Path,
	})
}

// handleGetSystem handles GET requests to /redfish/v1/Systems/Bluefield
func (r *RedfishMockServer) handleGetSystem(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.systemError {
		// Return valid JSON with non-200 status to test the status code check path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]interface{}{"error": "System endpoint unavailable"}) //nolint:errcheck
		return
	}

	// A shut down Arm reports PowerState "Paused" and Status.State "StandbyOffline".
	powerState, statusState := "On", "Enabled"
	if r.systemPowerState != "" {
		powerState = r.systemPowerState
		if powerState == "Paused" || powerState == "Off" {
			statusState = "StandbyOffline"
		}
	} else if r.armPoweredOff.Load() {
		powerState, statusState = "Paused", "StandbyOffline"
	}

	// On BF4 the System AssetTag carries the board PSID; BF3 BMCs leave it unset.
	assetTag := "N/A"
	if r.dpuVersion == BF4 {
		assetTag = DpuPSID74
	}

	response := map[string]interface{}{
		"@odata.id":    "/redfish/v1/Systems/Bluefield",
		"@odata.type":  "#ComputerSystem.v1_22_0.ComputerSystem",
		"Id":           "Bluefield",
		"Name":         "Bluefield",
		"Description":  "This ComputerSystem resource represents the SoC that is part of the DPU found in Card1",
		"SystemType":   "Physical",
		"Manufacturer": "Nvidia",
		"Model":        "Bluefield 3 SmartNIC Main Card",
		"SerialNumber": DpuSerialNumber,
		"AssetTag":     assetTag,
		"PowerState":   powerState,
		"Status": map[string]interface{}{
			"State":      statusState,
			"Health":     "OK",
			"Conditions": []interface{}{},
		},
		"BootProgress": map[string]interface{}{
			"LastState":     r.bootProgressLastState(),
			"LastStateTime": r.bootProgressLastStateTime(),
			"OemLastState":  r.oemLastState,
		},
		"Boot": map[string]interface{}{
			"BootSourceOverrideEnabled": "Disabled",
			"BootSourceOverrideMode":    "UEFI",
			"BootSourceOverrideTarget":  "None",
		},
		"Bios": map[string]interface{}{
			"@odata.id": "/redfish/v1/Systems/Bluefield/Bios",
		},
		"SecureBoot": map[string]interface{}{
			"@odata.id": "/redfish/v1/Systems/Bluefield/SecureBoot",
		},
		"Links": map[string]interface{}{
			"Chassis": []map[string]interface{}{
				{"@odata.id": "/redfish/v1/Chassis/Card1"},
			},
			"ManagedBy": []map[string]interface{}{
				{"@odata.id": "/redfish/v1/Managers/Bluefield_BMC"},
			},
		},
		"Actions": map[string]interface{}{
			"#ComputerSystem.Reset": map[string]interface{}{
				"target":              "/redfish/v1/Systems/Bluefield/Actions/ComputerSystem.Reset",
				"@Redfish.ActionInfo": "/redfish/v1/Systems/Bluefield/ResetActionInfo",
			},
		},
	}
	writeJSONResponse(w, response)
}

// handleSecureBoot handles GET and PATCH requests to /redfish/v1/Systems/Bluefield/SecureBoot
func (r *RedfishMockServer) handleSecureBoot(w http.ResponseWriter, req *http.Request) {
	// Simulate error if flag is set
	if r.secureBootError {
		http.Error(w, "Secure Boot endpoint unavailable", http.StatusInternalServerError)
		return
	}

	switch req.Method {
	case http.MethodGet:
		// Return Secure Boot state - current boot vs configured state can differ
		currentBoot := "Disabled"
		if r.secureBootCurrentBoot {
			currentBoot = "Enabled"
		}

		response := map[string]interface{}{
			"@odata.id":             "/redfish/v1/Systems/Bluefield/SecureBoot",
			"@odata.type":           "#SecureBoot.v1_1_0.SecureBoot",
			"Id":                    "SecureBoot",
			"Name":                  "UEFI Secure Boot",
			"SecureBootCurrentBoot": currentBoot,        // What current boot session used
			"SecureBootEnable":      r.secureBootEnable, // What's configured for next boot
			"SecureBootMode":        "UserMode",
		}
		writeJSONResponse(w, response)

	case http.MethodPatch:
		if r.secureBootPatchError {
			http.Error(w, "Secure Boot PATCH endpoint unavailable", http.StatusInternalServerError)
			return
		}
		// Update Secure Boot setting (only changes SecureBootEnable, not SecureBootCurrentBoot)
		// SecureBootCurrentBoot will only update after system reboot
		var body map[string]interface{}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}

		if enabled, ok := body["SecureBootEnable"].(bool); ok {
			r.secureBootEnable = enabled
			// Note: secureBootCurrentBoot is NOT changed here - only updated on reboot
		}

		w.WriteHeader(http.StatusOK)
		response := map[string]interface{}{
			"@odata.id": "/redfish/v1/Systems/Bluefield/SecureBoot",
		}
		writeJSONResponse(w, response)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleResetSystem handles POST requests to /redfish/v1/Systems/Bluefield/Actions/ComputerSystem.Reset
func (r *RedfishMockServer) handleResetSystem(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.resetSystemError {
		http.Error(w, "Reset system endpoint unavailable", http.StatusInternalServerError)
		return
	}

	var body map[string]interface{}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Validate reset type
	resetType, ok := body["ResetType"].(string)
	if !ok || (resetType != forceRestartResetType && resetType != "GracefulRestart" && resetType != "PowerCycle") {
		http.Error(w, "Invalid reset type", http.StatusBadRequest)
		return
	}
	r.lastResetType = resetType
	if resetType == forceRestartResetType {
		r.armResetRequests.Add(1)
	}
	r.uefiBoot()

	// Note: Secure Boot requires TWO reboots to take effect
	// - First reboot: Apply BIOS configuration
	// - Second reboot: Boot with new Secure Boot state
	// Test code must explicitly call ApplySecureBootAfterReboot() at the right time

	// Return success message like real API
	w.WriteHeader(http.StatusOK)
	response := map[string]interface{}{
		"@Message.ExtendedInfo": []map[string]interface{}{
			{
				"@odata.type":     "#Message.v1_1_1.Message",
				"Message":         "The request completed successfully.",
				"MessageId":       "Base.1.18.1.Success",
				"MessageSeverity": "OK",
				"Resolution":      "None.",
			},
		},
	}
	writeJSONResponse(w, response)
}

// handleSOCForceReset handles POST /redfish/v1/Systems/{id}/Oem/Nvidia/SOC.ForceReset
func (r *RedfishMockServer) handleSOCForceReset(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if r.resetSystemError {
		http.Error(w, "SOC.ForceReset endpoint unavailable", http.StatusInternalServerError)
		return
	}

	r.lastResetType = "SOC.ForceReset"
	// The SoC reset reboots the Arm, so the UEFI boots too.
	r.uefiBoot()

	w.WriteHeader(http.StatusOK)
	response := map[string]interface{}{
		"@Message.ExtendedInfo": []map[string]interface{}{
			{
				"@odata.type":     "#Message.v1_1_1.Message",
				"Message":         "The request completed successfully.",
				"MessageId":       "Base.1.18.1.Success",
				"MessageSeverity": "OK",
				"Resolution":      "None.",
			},
		},
	}
	writeJSONResponse(w, response)
}

// SetTime overrides the BMC clock reported by GET Managers/<id>. An empty string restores
// the default of a clock synchronized with the host.
func (r *RedfishMockServer) SetTime(timeStr string) {
	r.time = timeStr
}

func (r *RedfishMockServer) handleGetBmcManager(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.mu.RLock()
	down, lastResetTime := r.bmcManagerDown, r.bmcLastResetTime
	r.mu.RUnlock()
	if down {
		writeRedfishError(w, http.StatusServiceUnavailable, "Base.1.18.1.ServiceTemporarilyUnavailable", "The BMC is rebooting")
		return
	}

	dateTime := r.time
	if dateTime == "" {
		dateTime = time.Now().Format(time.RFC3339)
	}

	response := map[string]interface{}{
		"@odata.id":       "/redfish/v1/Managers/Bluefield_BMC",
		"DateTime":        dateTime,
		"FirmwareVersion": r.bmcVersion,
		"LastResetTime":   lastResetTime,
	}

	writeJSONResponse(w, response)
}

// CreateMockRedfishServer creates and starts a mock Redfish server for testing
func CreateMockRedfishServer(bmcVersion, password string) (*RedfishMockServer, error) {
	if password == "" {
		password = defaultBMCPassword
	}

	server := NewRedfishMockServer(bmcVersion, password)
	server.Start()

	klog.Infof("Mock Redfish server started at %s", server.URL())
	return server, nil
}

// GetArmResetRequests returns the accepted ARM reset HTTP request count.
func (r *RedfishMockServer) GetArmResetRequests() int { return int(r.armResetRequests.Load()) }
