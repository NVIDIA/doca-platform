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

package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/provisioning/hostagent/service/types"

	restful "github.com/emicklei/go-restful/v3"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	metav1validation "k8s.io/apimachinery/pkg/apis/meta/v1/validation"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// Host management interface configuration
	// Using IPv6 link-local address for tmfifo interfaces
	// fe80::1 is used on the host side, fe80::2 on the DPU side
	hostMgmtIPv6  = "fe80::1"
	hostMgmtPort  = "11029"
	hostProxyPort = "11030"
	// localhostAddr is the address for localhost listener
	localhostAddr = "localhost:" + hostMgmtPort

	// Prefix for tmfifo network interfaces
	tmfifoNetPrefix    = "tmfifo_net"
	localhostIfaceName = "localhost"

	// interfaceScanInterval is how often to scan for new tmfifo_net interfaces
	interfaceScanInterval = 10 * time.Second

	// debRepoDir contains dpu-agent .deb packages and APT metadata, baked into the image at build time.
	debRepoDir = "/deb"
	// rpmRepoDir contains dpu-agent .rpm packages and YUM metadata, baked into the image at build time.
	rpmRepoDir = "/rpm"

	rebindHostDriverTimeout = 2 * time.Minute
)

// NetworkConfigurator is an interface for triggering host network configuration.
// It is satisfied by networkmanager.NetworkManager.
type NetworkConfigurator interface {
	AddNetworkRequest(dpu *provisioningv1.DPU, vfCount *int) error
	RebindHostDriver(ctx context.Context, dpu *provisioningv1.DPU) error
}

type RebootHandler interface {
	RunSLR(ctx context.Context, toBeRebooted []provisioningv1.DPU) error
	RunPowerCycle(dpuNode *provisioningv1.DPUNode, dpus []provisioningv1.DPU) error
}

type InstallationService struct {
	client.Client
	handler      http.Handler
	proxyHandler http.Handler
	// mu protects listeners
	mu sync.Mutex
	// listeners maps interface names to their listeners
	listeners      map[string]net.Listener
	proxyListeners map[string]net.Listener
	networkManager NetworkConfigurator
	rebootHandler  RebootHandler
	// stopCh is closed by Stop() to terminate background goroutines
	stopCh   chan struct{}
	stopOnce sync.Once
}

func NewInstallationService(client client.Client, nm NetworkConfigurator, rh RebootHandler) *InstallationService {
	s := &InstallationService{
		Client:         client,
		listeners:      make(map[string]net.Listener),
		proxyListeners: make(map[string]net.Listener),
		networkManager: nm,
		rebootHandler:  rh,
		stopCh:         make(chan struct{}),
	}
	ws := new(restful.WebService).Path("/")
	ws.Route(
		ws.POST("/update-status").
			Consumes(restful.MIME_JSON).
			Produces(restful.MIME_JSON).
			To(s.UpdateStatus))
	ws.Route(
		ws.GET("/get-object").
			Param(ws.QueryParameter("group", "the API group of the object (empty for core API group)")).
			Param(ws.QueryParameter("version", "the API version of the object").Required(true)).
			Param(ws.QueryParameter("kind", "the kind of the object").Required(true)).
			Param(ws.QueryParameter("namespace", "the namespace of the object (empty for cluster-scoped objects)")).
			Param(ws.QueryParameter("name", "the name of the object").Required(true)).
			Produces(restful.MIME_JSON).
			To(s.GetObject))
	ws.Route(
		ws.POST("/report-clock").
			Consumes(restful.MIME_JSON).
			Produces(restful.MIME_JSON).
			To(s.ReportClock))
	ws.Route(
		ws.POST("/configure-host-vfs").
			Consumes(restful.MIME_JSON).
			Produces(restful.MIME_JSON).
			To(s.ConfigureHostVFs))
	ws.Route(
		ws.POST("/trigger-reboot").
			Consumes(restful.MIME_JSON).
			Produces(restful.MIME_JSON).
			To(s.TriggerReboot))
	ws.Route(
		ws.POST("/rebind-host-driver").
			Consumes(restful.MIME_JSON).
			Produces(restful.MIME_JSON).
			To(s.RebindHostDriver))
	ws.Route(
		ws.POST("/set-error").
			Consumes(restful.MIME_JSON).
			Produces(restful.MIME_JSON).
			To(s.SetError))
	ws.Route(ws.GET("/healthz").To(s.HealthCheck))
	// Package repositories: serve .deb and .rpm packages for DPU provisioning.
	ws.Route(ws.GET("/deb/{subpath:*}").To(serveRepoFile(debRepoDir)))
	ws.Route(ws.GET("/rpm/{subpath:*}").To(serveRepoFile(rpmRepoDir)))
	container := restful.NewContainer()
	container.Add(ws)
	s.handler = container
	s.proxyHandler = newForwardProxyHandler()
	return s
}

// Start starts the InstallationService HTTP server.
//
// The server always listens on localhost:11029 for local access (e.g., debugging, health checks).
// When setupInterfaces is true, it also sets up IPv6 link-local addresses for each tmfifo_net
// interface and creates additional listeners bound to each interface.
// It also starts an HTTP forward proxy on port 11030 for each tmfifo_net interface, allowing
// DPU-side clients to reach external HTTPS/HTTP endpoints through the host.
//
// Network topology when setupInterfaces=true:
//
//	┌─────────────────────────────────────────────────────────────────────────────────────────┐
//	│                                      HOST                                               │
//	│                                                                                         │
//	│  ┌────────────────┐  ┌──────────────────────────────┐  ┌──────────────────────────────┐ │
//	│  │ localhost      │  │ tmfifo_net0                  │  │ tmfifo_net1                  │ │
//	│  │ :11029         │  │ fe80::1/64                   │  │ fe80::1/64                   │ │
//	│  │                │  │                              │  │                              │ │
//	│  │ Local access   │  │ [fe80::1%tmfifo_net0]:11029  │  │ [fe80::1%tmfifo_net1]:11029  │ │
//	│  │ (mainly tests) │  │   InstallationService APIs   │  │   InstallationService APIs   │ │
//	│  └────────────────┘  │ [fe80::1%tmfifo_net0]:11030  │  │ [fe80::1%tmfifo_net1]:11030  │ │
//	│                      │   HTTP forward proxy         │  │   HTTP forward proxy         │ │
//	│                      └──────────────┬───────────────┘  └───────────────┬──────────────┘ │
//	└─────────────────────────────────────┼──────────────────────────────────┼────────────────┘
//	                                      │              rshim               │
//	┌─────────────────────────────────────┼──────────────────────────────────┼────────────────┐
//	│                                     │                                  │                │
//	│                       ┌─────────────┴─────────────┐      ┌─────────────┴─────────────┐  │
//	│                       │           DPU 0           │      │           DPU 1           │  │
//	│                       │ tmfifo_net0 fe80::2/64    │      │ tmfifo_net0 fe80::2/64    │  │
//	│                       └───────────────────────────┘      └───────────────────────────┘  │
//	└─────────────────────────────────────────────────────────────────────────────────────────┘
//
// Each tmfifo_net interface on the Host uses the same IPv6 link-local address (fe80::1/64).
// Since fe80 addresses are link-scoped (bound to the interface), they don't conflict.
// The server binds a listener to each interface using the scope syntax [fe80::1%iface]:port.
// Each DPU has its own tmfifo_net0 with fe80::2/64, connecting to the Host's fe80::1.
// This approach eliminates the need for VRF while maintaining proper isolation.
func (s *InstallationService) Start(setupInterfaces bool) error {
	// Start background goroutine to periodically scan and create listeners.
	// wait.Until runs immediately on start, then periodically.
	// This handles both localhost and tmfifo_net interfaces.
	go wait.Until(
		func() { s.scanAndCreateListeners(setupInterfaces) },
		interfaceScanInterval,
		s.stopCh,
	)

	if setupInterfaces {
		// Subscribe to netlink events before starting the goroutine
		updates := make(chan netlink.LinkUpdate)
		if err := netlink.LinkSubscribe(updates, s.stopCh); err != nil {
			return fmt.Errorf("failed to subscribe to netlink events: %w", err)
		}
		// Watch for interface deletions to close stale listeners
		go s.watchInterfaceDeletes(updates)
	}

	return nil
}

// watchInterfaceDeletes monitors netlink events for interface deletions.
// When an interface is deleted, it closes the corresponding listener so that
// scanAndCreateListeners can recreate it when the interface reappears.
func (s *InstallationService) watchInterfaceDeletes(updates <-chan netlink.LinkUpdate) {
	klog.Info("Started watching for interface deletion events")
	for update := range updates {
		// RTM_DELLINK indicates interface deletion
		if update.Header.Type != unix.RTM_DELLINK {
			continue
		}

		ifaceName := update.Attrs().Name
		if !strings.HasPrefix(ifaceName, tmfifoNetPrefix) {
			continue
		}

		s.mu.Lock()
		s.closeListener(s.listeners, ifaceName, "installation service")
		s.closeListener(s.proxyListeners, ifaceName, "forward proxy")
		s.mu.Unlock()
	}
}

// closeListener closes and removes listeners[ifaceName] when it exists.
// The caller must hold s.mu because this helper reads and writes the listener map.
func (s *InstallationService) closeListener(listeners map[string]net.Listener, ifaceName, kind string) {
	if listener, exists := listeners[ifaceName]; exists {
		klog.Infof("Interface %s deleted, closing %s listener", ifaceName, kind)
		_ = listener.Close()
		delete(listeners, ifaceName)
	}
}

// scanAndCreateListeners scans for interfaces and creates listeners for them.
// It handles both localhost (IPv4) and tmfifo_net (IPv6) interfaces.
func (s *InstallationService) scanAndCreateListeners(setupInterfaces bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Always check localhost listener (IPv4)
	s.ensureListener(localhostIfaceName, localhostAddr, s.listeners, "installation service", listenTCP, s.serveInterface)

	if !setupInterfaces {
		return
	}

	// Scan for tmfifo_net interfaces (IPv6)
	ifaceNames, err := setupMgmtInterfaces()
	if err != nil {
		klog.Warningf("Failed to scan management interfaces: %v", err)
		return
	}

	for _, ifaceName := range ifaceNames {
		listenAddr := fmt.Sprintf("[%s%%%s]:%s", hostMgmtIPv6, ifaceName, hostMgmtPort)
		proxyListenAddr := fmt.Sprintf("[%s%%%s]:%s", hostMgmtIPv6, ifaceName, hostProxyPort)
		s.ensureListener(ifaceName, listenAddr, s.listeners, "installation service", listenTCP6WithRetry, s.serveInterface)
		s.ensureListener(ifaceName, proxyListenAddr, s.proxyListeners, "forward proxy", listenTCP6WithRetry, s.serveProxyInterface)
	}
}

// ensureListener creates and serves a listener when listeners[ifaceName] does not exist.
// The caller must hold s.mu because this helper reads and writes the listener map.
func (s *InstallationService) ensureListener(
	ifaceName string,
	listenAddr string,
	listeners map[string]net.Listener,
	kind string,
	listen func(string) (net.Listener, error),
	serve func(net.Listener, string),
) {
	if _, exists := listeners[ifaceName]; exists {
		return
	}

	klog.Infof("Creating %s listener on %s", kind, listenAddr)
	listener, err := listen(listenAddr)
	if err != nil {
		klog.Warningf("Failed to create %s listener for interface %s: %v", kind, ifaceName, err)
		return
	}

	klog.Infof("Created %s listener on %s", kind, listenAddr)
	listeners[ifaceName] = listener
	go serve(listener, ifaceName)
}

// Stop terminates background goroutines and closes all listeners.
func (s *InstallationService) Stop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, listener := range s.listeners {
		_ = listener.Close()
	}
	for _, listener := range s.proxyListeners {
		_ = listener.Close()
	}
}

// serveInterface runs http.Serve for an interface (localhost or tmfifo).
// On exit, it removes the interface from listeners so scanAndCreateListeners can recreate it.
func (s *InstallationService) serveInterface(listener net.Listener, ifaceName string) {
	s.serveListener(listener, ifaceName, "installation service", s.handler, s.listeners)
}

// serveProxyInterface runs http.Serve for a forward-proxy listener.
// On exit, it removes the interface from proxyListeners so scanAndCreateListeners can recreate it.
func (s *InstallationService) serveProxyInterface(listener net.Listener, ifaceName string) {
	s.serveListener(listener, ifaceName, "forward proxy", s.proxyHandler, s.proxyListeners)
}

func (s *InstallationService) serveListener(
	listener net.Listener,
	ifaceName string,
	kind string,
	handler http.Handler,
	listeners map[string]net.Listener,
) {
	klog.Infof("Serving %s listener for interface %s, address %s", kind, ifaceName, listener.Addr())
	err := http.Serve(listener, handler)
	klog.Warningf("%s listener for interface %s exited: %v", kind, ifaceName, err)

	_ = listener.Close()

	// Remove from listeners so scanAndCreateListeners can recreate it.
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(listeners, ifaceName)
}

func (s *InstallationService) HealthCheck(req *restful.Request, resp *restful.Response) {
	resp.WriteHeader(http.StatusOK)
}

// fetchDPUForRequest loads the DPU and rejects requests carrying a stale UID.
// It writes the appropriate error response and returns nil when the request must not proceed.
func (s *InstallationService) fetchDPUForRequest(req *restful.Request, resp *restful.Response, namespace, name, uid, action string) *provisioningv1.DPU {
	dpu := &provisioningv1.DPU{}
	if err := s.Get(req.Request.Context(), client.ObjectKey{Namespace: namespace, Name: name}, dpu); err != nil {
		klog.Errorf("failed to get DPU %s/%s: %v", namespace, name, err)
		status := http.StatusInternalServerError
		if apierrors.IsNotFound(err) {
			status = http.StatusNotFound
		}
		_ = resp.WriteError(status, err)
		return nil
	}

	if string(dpu.UID) != uid {
		klog.Warningf("Rejecting %s request for DPU %s/%s: request UID %q does not match current DPU UID %q",
			action, namespace, name, uid, dpu.UID)
		_ = resp.WriteError(http.StatusConflict, fmt.Errorf("stale DPU object: expected UID %q but got %q", uid, dpu.UID))
		return nil
	}

	return dpu
}

func (s *InstallationService) ConfigureHostVFs(req *restful.Request, resp *restful.Response) {
	var request types.ConfigureHostVFsRequest
	if err := req.ReadEntity(&request); err != nil {
		klog.Errorf("failed to read configure host VF request: %v", err)
		_ = resp.WriteError(http.StatusBadRequest, err)
		return
	}
	klog.Infof("Received configure host VF request: %#v", request)

	if s.networkManager == nil {
		klog.Errorf("network manager is not configured")
		_ = resp.WriteError(http.StatusServiceUnavailable, fmt.Errorf("network manager is not configured"))
		return
	}

	dpu := &provisioningv1.DPU{}
	if err := s.Get(req.Request.Context(), client.ObjectKey{Namespace: request.DPUNamespace, Name: request.DPUName}, dpu); err != nil {
		klog.Errorf("failed to get DPU %s/%s: %v", request.DPUNamespace, request.DPUName, err)
		if apierrors.IsNotFound(err) {
			_ = resp.WriteError(http.StatusNotFound, err)
		} else {
			_ = resp.WriteError(http.StatusInternalServerError, err)
		}
		return
	}

	if err := s.networkManager.AddNetworkRequest(dpu, request.VFCount); err != nil {
		klog.Errorf("failed to add network request for DPU %s/%s: %v", request.DPUNamespace, request.DPUName, err)
		_ = resp.WriteError(http.StatusInternalServerError, err)
		return
	}

	klog.Infof("Successfully added network request for DPU %s/%s", request.DPUNamespace, request.DPUName)
	resp.WriteHeader(http.StatusOK)
}

func (s *InstallationService) RebindHostDriver(req *restful.Request, resp *restful.Response) {
	var request types.RebindHostDriverRequest
	if err := req.ReadEntity(&request); err != nil {
		klog.Errorf("failed to read rebind host driver request: %v", err)
		_ = resp.WriteError(http.StatusBadRequest, err)
		return
	}
	klog.Infof("Received rebind host driver request: %#v", request)

	if s.networkManager == nil {
		klog.Errorf("network manager is not configured")
		_ = resp.WriteError(http.StatusServiceUnavailable, fmt.Errorf("network manager is not configured"))
		return
	}

	ctx := req.Request.Context()
	dpu := s.fetchDPUForRequest(req, resp, request.DPUNamespace, request.DPUName, request.DPUUID, "rebind host driver")
	if dpu == nil {
		return
	}

	rebindCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rebindHostDriverTimeout)
	defer cancel()
	if err := s.networkManager.RebindHostDriver(rebindCtx, dpu); err != nil {
		klog.Errorf("failed to rebind host driver for DPU %s/%s: %v", request.DPUNamespace, request.DPUName, err)
		if errors.Is(err, types.ErrRebindInProgress) {
			_ = resp.WriteError(http.StatusConflict, err)
			return
		}
		_ = resp.WriteError(http.StatusInternalServerError, err)
		return
	}

	klog.Infof("Successfully rebound host driver for DPU %s/%s", request.DPUNamespace, request.DPUName)
	resp.WriteHeader(http.StatusOK)
}

func (s *InstallationService) TriggerReboot(req *restful.Request, resp *restful.Response) {
	var request types.TriggerRebootRequest
	if err := req.ReadEntity(&request); err != nil {
		klog.Errorf("failed to read trigger reboot request: %v", err)
		_ = resp.WriteError(http.StatusBadRequest, err)
		return
	}
	klog.Infof("Received trigger reboot request: %#v", request)

	if s.rebootHandler == nil {
		klog.Errorf("reboot handler is not configured")
		_ = resp.WriteError(http.StatusServiceUnavailable, fmt.Errorf("reboot handler is not configured"))
		return
	}

	ctx := req.Request.Context()

	dpu := s.fetchDPUForRequest(req, resp, request.DPUNamespace, request.DPUName, request.DPUUID, "trigger reboot")
	if dpu == nil {
		return
	}

	// Detach from the HTTP request context: the request arrives over tmfifo,
	// and shutting down the ARM severs that connection.
	rebootCtx := context.WithoutCancel(ctx)

	switch request.RebootMethod {
	case provisioningv1.RebootMethodSystemLevelReset,
		provisioningv1.RebootMethodFirmwareReset,
		provisioningv1.RebootMethodSystemReboot:
		if err := s.rebootHandler.RunSLR(rebootCtx, []provisioningv1.DPU{*dpu}); err != nil {
			klog.Errorf("SLR failed for DPU %s/%s: %v", request.DPUNamespace, request.DPUName, err)
			_ = resp.WriteError(http.StatusInternalServerError, err)
			return
		}
	case provisioningv1.RebootMethodPowerCycle:
		dpuNode := &provisioningv1.DPUNode{}
		if err := s.Get(rebootCtx, client.ObjectKey{Namespace: dpu.Namespace, Name: dpu.Spec.DPUNodeName}, dpuNode); err != nil {
			klog.Errorf("failed to get DPUNode %s: %v", dpu.Spec.DPUNodeName, err)
			_ = resp.WriteError(http.StatusInternalServerError, err)
			return
		}
		if err := s.rebootHandler.RunPowerCycle(dpuNode, []provisioningv1.DPU{*dpu}); err != nil {
			klog.Errorf("PowerCycle failed for DPU %s/%s: %v", request.DPUNamespace, request.DPUName, err)
			_ = resp.WriteError(http.StatusInternalServerError, err)
			return
		}
	default:
		_ = resp.WriteError(http.StatusBadRequest, fmt.Errorf("unsupported reboot method: %q", request.RebootMethod))
		return
	}

	klog.Infof("Successfully triggered reboot (%s) for DPU %s/%s", request.RebootMethod, request.DPUNamespace, request.DPUName)
	resp.WriteHeader(http.StatusOK)
}

func (s *InstallationService) SetError(req *restful.Request, resp *restful.Response) {
	var request types.SetErrorRequest
	if err := req.ReadEntity(&request); err != nil {
		klog.Errorf("failed to read set error request: %v", err)
		_ = resp.WriteError(http.StatusBadRequest, err)
		return
	}
	klog.Infof("Received set error request for DPU %s/%s: reason=%s, message=%s",
		request.DPUNamespace, request.DPUName, request.Reason, request.Message)

	errCond := metav1.Condition{
		Type:               string(provisioningv1.DPUCondError),
		Status:             metav1.ConditionTrue,
		Reason:             request.Reason,
		Message:            request.Message,
		LastTransitionTime: metav1.Now(),
	}
	if errs := metav1validation.ValidateCondition(errCond, field.NewPath("condition")); len(errs) > 0 {
		klog.Errorf("rejecting set error request for DPU %s/%s: %v", request.DPUNamespace, request.DPUName, errs.ToAggregate())
		_ = resp.WriteError(http.StatusBadRequest, errs.ToAggregate())
		return
	}

	dpu := s.fetchDPUForRequest(req, resp, request.DPUNamespace, request.DPUName, request.DPUUID, "set error")
	if dpu == nil {
		return
	}

	// Only the condition is reported here. The DPU controller owns the phase transitions and moves
	// the DPU to the Error phase once it observes this condition.
	patch := client.MergeFrom(dpu.DeepCopy())
	meta.SetStatusCondition(&dpu.Status.Conditions, errCond)

	if err := s.Status().Patch(req.Request.Context(), dpu, patch); err != nil {
		klog.Errorf("failed to patch DPU %s/%s error status: %v", request.DPUNamespace, request.DPUName, err)
		_ = resp.WriteError(http.StatusInternalServerError, err)
		return
	}
	klog.Infof("Successfully set error on DPU %s/%s", request.DPUNamespace, request.DPUName)
	resp.WriteHeader(http.StatusOK)
}

func (s *InstallationService) UpdateStatus(req *restful.Request, resp *restful.Response) {
	var request types.UpdateStatusRequest
	if err := req.ReadEntity(&request); err != nil {
		klog.Errorf("failed to read update status request: %v", err)
		_ = resp.WriteError(http.StatusBadRequest, err)
		return
	}
	klog.Infof("Received update status request: %#v", request)

	dpu := s.fetchDPUForRequest(req, resp, request.DPUNamespace, request.DPUName, request.DPUUID, "agent status update")
	if dpu == nil {
		return
	}

	patch := client.MergeFrom(dpu.DeepCopy())
	if dpu.Status.AgentStatus == nil {
		dpu.Status.AgentStatus = &provisioningv1.AgentStatus{
			Conditions: []metav1.Condition{},
		}
	}
	// LastStartupTime is intentionally NOT forwarded: this endpoint is
	// unauthenticated (plain HTTP, reachable from the DPU over the rshim link),
	// while LastStartupTime is the witness for "an authenticated agent exists",
	// which the node-join token renewal gate relies on. The authenticated agent
	// writes it directly via the management API.
	if request.AgentStatus.InitialBootID != nil {
		dpu.Status.AgentStatus.InitialBootID = request.AgentStatus.InitialBootID
	}
	if request.AgentStatus.RebootMethod != nil {
		dpu.Status.AgentStatus.RebootMethod = request.AgentStatus.RebootMethod
	}
	if request.AgentStatus.RebootSequenceCount != nil {
		dpu.Status.AgentStatus.RebootSequenceCount = request.AgentStatus.RebootSequenceCount
	}
	if request.AgentStatus.KubeletVersion != nil {
		dpu.Status.AgentStatus.KubeletVersion = request.AgentStatus.KubeletVersion
	}
	if request.AgentStatus.LastObservedPendingNVConfig != nil {
		dpu.Status.AgentStatus.LastObservedPendingNVConfig = request.AgentStatus.LastObservedPendingNVConfig.DeepCopy()
	}
	for _, condition := range request.AgentStatus.Conditions {
		meta.SetStatusCondition(&dpu.Status.AgentStatus.Conditions, condition)
	}

	if err := s.Status().Patch(req.Request.Context(), dpu, patch); err != nil {
		klog.Errorf("failed to patch DPU %s: %v", request.DPUName, err)
		_ = resp.WriteError(http.StatusInternalServerError, err)
		return
	}
	resp.WriteHeader(http.StatusOK)
}

// ReportClock records the DPU clock next to the host clock on the DPU object. This is the one status
// a DPU cannot report itself: a skewed clock fails API server certificate verification, so the agent
// never obtains the identity it would need to write it. The host has both a trusted clock and the
// credentials, so it records on the agent's behalf, and the DPU controller explains the resulting
// stall to whoever is watching the DPU.
func (s *InstallationService) ReportClock(req *restful.Request, resp *restful.Response) {
	var request types.ReportClockRequest
	if err := req.ReadEntity(&request); err != nil {
		klog.Errorf("failed to read report clock request: %v", err)
		_ = resp.WriteError(http.StatusBadRequest, err)
		return
	}

	dpu := &provisioningv1.DPU{}
	if err := s.Get(req.Request.Context(), client.ObjectKey{Namespace: request.DPUNamespace, Name: request.DPUName}, dpu); err != nil {
		klog.Errorf("failed to get DPU %s: %v", request.DPUName, err)
		_ = resp.WriteError(http.StatusNotFound, err)
		return
	}
	if string(dpu.UID) != request.DPUUID {
		klog.Warningf("Rejecting clock report for DPU %s/%s: request UID %q does not match current DPU UID %q",
			request.DPUNamespace, request.DPUName, request.DPUUID, dpu.UID)
		_ = resp.WriteError(http.StatusConflict, fmt.Errorf("stale DPU object: expected UID %q but got %q", request.DPUUID, dpu.UID))
		return
	}

	patch := client.MergeFrom(dpu.DeepCopy())
	if dpu.Status.AgentStatus == nil {
		dpu.Status.AgentStatus = &provisioningv1.AgentStatus{}
	}
	hostTime := metav1.Now()
	dpu.Status.AgentStatus.Clock = &provisioningv1.ClockStatus{
		DPUTime:  request.DPUTime,
		HostTime: hostTime,
	}
	if message := cutil.DPUClockSkewMessage(dpu.Status.AgentStatus); message != "" {
		klog.Errorf("DPU %s/%s: %s", request.DPUNamespace, request.DPUName, message)
	}

	if err := s.Status().Patch(req.Request.Context(), dpu, patch); err != nil {
		klog.Errorf("failed to patch DPU %s: %v", request.DPUName, err)
		_ = resp.WriteError(http.StatusInternalServerError, err)
		return
	}
	_ = resp.WriteEntity(types.ReportClockResponse{HostTime: hostTime})
}

type GetObjectResponse struct {
}

func (s *InstallationService) GetObject(req *restful.Request, resp *restful.Response) {
	group := req.QueryParameter("group") // empty for core API group
	version := req.QueryParameter("version")
	kind := req.QueryParameter("kind")
	namespace := req.QueryParameter("namespace") // empty for cluster-scoped objects
	name := req.QueryParameter("name")

	gvk := schema.GroupVersionKind{
		Group:   group,
		Version: version,
		Kind:    kind,
	}
	klog.Infof("Received request to get object %s %s/%s", gvk, namespace, name)

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	if err := s.Get(req.Request.Context(), client.ObjectKey{Namespace: namespace, Name: name}, obj); err != nil {
		klog.Errorf("failed to get object %s %s/%s: %v", gvk, namespace, name, err)
		_ = resp.WriteError(http.StatusNotFound, err)
		return
	}
	_ = resp.WriteEntity(obj)
}

// serveRepoFile returns a handler that serves static files from the given repository directory.
// It sanitizes the requested subpath to prevent directory traversal attacks.
func serveRepoFile(repoDir string) restful.RouteFunction {
	return func(req *restful.Request, resp *restful.Response) {
		subpath := req.PathParameter("subpath")

		cleanPath := filepath.Clean("/" + subpath)
		if strings.Contains(cleanPath, "..") {
			resp.WriteHeader(http.StatusForbidden)
			return
		}
		fullPath := filepath.Join(repoDir, cleanPath)
		if !strings.HasPrefix(fullPath, repoDir) {
			resp.WriteHeader(http.StatusForbidden)
			return
		}

		klog.V(4).Infof("Serving repo file: %s", fullPath)
		http.ServeFile(resp.ResponseWriter, req.Request, fullPath)
	}
}

// setupMgmtInterfaces sets up IPv6 link-local addresses for all tmfifo_net interfaces.
// Each interface gets the same fe80::1/64 address, which is valid because fe80 addresses
// are link-scoped and don't conflict across different interfaces.
// Returns the list of interface names that were set up.
func setupMgmtInterfaces() ([]string, error) {
	// Parse the IPv6 link-local address
	ipv6Addr, err := netlink.ParseAddr(hostMgmtIPv6 + "/64")
	if err != nil {
		return nil, fmt.Errorf("failed to parse IPv6 address: %w", err)
	}

	links, err := netlink.LinkList()
	if err != nil {
		return nil, fmt.Errorf("failed to list network interfaces: %w", err)
	}

	ifaceNames := []string{}
	for _, link := range links {
		if !strings.HasPrefix(link.Attrs().Name, tmfifoNetPrefix) {
			continue
		}

		ifaceName := link.Attrs().Name

		// Add IPv6 link-local address to interface if not already present
		existingAddrs, err := netlink.AddrList(link, netlink.FAMILY_V6)
		if err != nil {
			klog.Warningf("Failed to get addresses for %s: %v", ifaceName, err)
			continue
		}
		alreadySet := false
		for _, existing := range existingAddrs {
			if existing.IP.Equal(ipv6Addr.IP) {
				alreadySet = true
				break
			}
		}
		if !alreadySet {
			if err := netlink.AddrAdd(link, ipv6Addr); err != nil {
				klog.Warningf("Failed to add IPv6 address to %s: %v", ifaceName, err)
				continue
			}
			klog.Infof("Added address %s/64 to interface %s", hostMgmtIPv6, ifaceName)
		}

		// Ensure interface is up
		if link.Attrs().Flags&net.FlagUp == 0 {
			if err := netlink.LinkSetUp(link); err != nil {
				klog.Warningf("Failed to set %s up: %v", ifaceName, err)
				continue
			}
			klog.Infof("Set interface %s up", ifaceName)
		}

		ifaceNames = append(ifaceNames, ifaceName)
	}

	return ifaceNames, nil
}

func listenTCP(address string) (net.Listener, error) {
	return net.Listen("tcp", address)
}

// listenTCP6WithRetry attempts to create a TCP6 listener with retries.
// This is needed because IPv6 addresses may be in DAD (Duplicate Address Detection)
// tentative state immediately after being added, during which binding will fail.
func listenTCP6WithRetry(address string) (net.Listener, error) {
	var listener net.Listener
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	err := wait.PollUntilContextCancel(ctx, time.Second, true, func(ctx context.Context) (bool, error) {
		var listenErr error
		listener, listenErr = net.Listen("tcp6", address)
		if listenErr != nil {
			klog.V(2).Infof("Listen on %s failed: %v, retrying...", address, listenErr)
			return false, nil
		}
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to listen on %s after retries: %w", address, err)
	}
	return listener, nil
}
