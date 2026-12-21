//go:build linux

// SFC CNI plugin: uses Linux network namespaces (containernetworking/plugins/pkg/ns)
// and netlink, so it only builds on Linux.

// Modifications copyright (C) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
//
// Copyright 2018-2019 Red Hat, Inc.
// Copyright 2014 CNI authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package plugin

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"net"
	"runtime"
	"sort"
	"time"

	"github.com/nvidia/doca-platform/internal/cni/dpf-ovs-cni/config"
	"github.com/nvidia/doca-platform/internal/cni/dpf-ovs-cni/pkg/ipam"
	"github.com/nvidia/doca-platform/internal/cni/dpf-ovs-cni/pkg/ovsdb"
	"github.com/nvidia/doca-platform/internal/cni/dpf-ovs-cni/sriov"
	"github.com/nvidia/doca-platform/internal/cni/dpf-ovs-cni/types"
	"github.com/nvidia/doca-platform/internal/cni/dpf-ovs-cni/utils"
	"github.com/nvidia/doca-platform/pkg/ovsmodel"
	"github.com/nvidia/doca-platform/pkg/ovsutils"
	"github.com/nvidia/doca-platform/pkg/utils/networkhelper"

	"github.com/containernetworking/cni/pkg/skel"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/cni/pkg/version"
	"github.com/containernetworking/plugins/pkg/ip"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/j-keck/arping"
)

// EnvArgs args containing common, desired mac and ovs port name
type EnvArgs struct {
	cnitypes.CommonArgs
	MAC               cnitypes.UnmarshallableString `json:"mac,omitempty"`
	OvnPort           cnitypes.UnmarshallableString `json:"ovnPort,omitempty"`
	K8S_POD_UID       cnitypes.UnmarshallableString
	K8S_POD_NAMESPACE cnitypes.UnmarshallableString
	K8S_POD_NAME      cnitypes.UnmarshallableString
}

// DpfCNI holds the collaborators used by the CNI entrypoints.
type DpfCNI struct {
	OVS     ovsdb.Connector
	Network networkhelper.NetworkHelper
	IPAM    ipam.API
	Sriov   sriov.API
}

// NewDpfCNI returns a CNI instance wired with injected dependencies.
func NewDpfCNI(sriovAPI sriov.API) *DpfCNI {
	return &DpfCNI{
		OVS:     ovsdb.DefaultConnector{},
		Network: networkhelper.New(),
		IPAM:    ipam.DefaultAPI{},
		Sriov:   sriovAPI,
	}
}

func init() {
	// this ensures that main runs only on main thread (thread group leader).
	// since namespace ops (unshare, setns) are done for a single thread, we
	// must ensure that the goroutine does not jump from OS thread to thread
	runtime.LockOSThread()
}

func logCall(command string, args *skel.CmdArgs) {
	log.Printf("CNI %s was called for container ID: %s, network namespace %s, interface name %s, configuration: %s",
		command, args.ContainerID, args.Netns, args.IfName, string(args.StdinData[:]))
}

func getEnvArgs(envArgsString string) (*EnvArgs, error) {
	if envArgsString != "" {
		e := EnvArgs{}
		err := cnitypes.LoadArgs(envArgsString, &e)
		if err != nil {
			return nil, err
		}
		return &e, nil
	}
	return nil, nil
}

func (d *DpfCNI) getHardwareAddr(ifName string) string {
	hwAddr, err := d.Network.GetLinkHardwareAddr(ifName)
	if err != nil {
		return ""
	}
	return hwAddr.String()

}

// IPAddrToHWAddr takes the four octets of IPv4 address (aa.bb.cc.dd, for example) and uses them in creating
// a MAC address (0A:58:AA:BB:CC:DD).  For IPv6, create a hash from the IPv6 string and use that for MAC Address.
// Assumption: the caller will ensure that an empty net.IP{} will NOT be passed.
// This method is copied from https://github.com/ovn-org/ovn-kubernetes/blob/master/go-controller/pkg/util/net.go
func IPAddrToHWAddr(ip net.IP) net.HardwareAddr {
	// Ensure that for IPv4, we are always working with the IP in 4-byte form.
	ip4 := ip.To4()
	if ip4 != nil {
		// safe to use private MAC prefix: 0A:58
		return net.HardwareAddr{0x0A, 0x58, ip4[0], ip4[1], ip4[2], ip4[3]}
	}

	hash := sha256.Sum256([]byte(ip.String()))
	return net.HardwareAddr{0x0A, 0x58, hash[0], hash[1], hash[2], hash[3]}
}

func (d *DpfCNI) setupVeth(contNetns ns.NetNS, contIfaceName string, requestedMac string, mtu int) (*current.Interface, *current.Interface, error) {
	hostIface := &current.Interface{}
	contIface := &current.Interface{}

	// Enter container network namespace and create veth pair inside. Doing
	// this we will make sure that both ends of the veth pair will be removed
	// when the container is gone.
	err := contNetns.Do(func(hostNetns ns.NetNS) error {
		hostVeth, containerVeth, err := d.Network.SetupVeth(contIfaceName, mtu, requestedMac, hostNetns)
		if err != nil {
			return err
		}

		if err := d.setInterfaceUp(contIfaceName); err != nil {
			return err
		}

		contIface.Name = containerVeth.Name
		contIface.Mac = containerVeth.HardwareAddr.String()
		contIface.Sandbox = contNetns.Path()
		hostIface.Name = hostVeth.Name
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	// Refetch the hostIface since its MAC address may change during network namespace move.
	if err = d.refetchIface(hostIface); err != nil {
		return nil, nil, err
	}

	return hostIface, contIface, nil
}

func (d *DpfCNI) setInterfaceUp(name string) error {
	return d.Network.SetLinkUp(name)
}

func (d *DpfCNI) assignMacToLink(name string, mac net.HardwareAddr) error {
	err := d.Network.SetLinkHardwareAddr(name, mac)
	if err != nil {
		return fmt.Errorf("failed to set container iface %q MAC %q: %v", name, mac.String(), err)
	}
	return nil
}

func (d *DpfCNI) getBridgeName(ctx context.Context, api ovsutils.API, bridgeName, ovnPort, deviceID string) (string, error) {
	if bridgeName != "" {
		return bridgeName, nil
	} else if bridgeName == "" && ovnPort != "" {
		return "br-int", nil
	} else if deviceID != "" {
		possibleUplinkNames, err := d.Sriov.GetBridgeUplinkNameByDeviceID(deviceID)
		if err != nil {
			return "", fmt.Errorf("failed to get bridge name - failed to resolve uplink name: %v", err)
		}
		var errList []error
		for _, uplinkName := range possibleUplinkNames {
			bridgeName, err = api.GetBridgeNameByInterface(ctx, uplinkName)
			if err != nil {
				errList = append(errList,
					fmt.Errorf("failed to get bridge name - failed to find bridge name by uplink name %s: %v", uplinkName, err))
				continue
			}
			return bridgeName, nil
		}
		return "", fmt.Errorf("failed to find bridge by uplink names %v: %v", possibleUplinkNames, errList)
	}

	return "", fmt.Errorf("failed to get bridge name")
}

func (d *DpfCNI) attachIfaceToBridge(
	ctx context.Context,
	api ovsutils.API,
	bridgeName string,
	hostIfaceName string,
	contIface *current.Interface,
	ofportRequest uint,
	vlanTag uint,
	trunks []uint,
	portType string,
	intfType string,
	mtu int,
	contNetnsPath string,
	ovnPortName string,
	contPodUid string,
	dpfId string,
	sharedSF string,
) error {
	err := createPort(ctx, api, bridgeName, hostIfaceName, contNetnsPath, ovnPortName, dpfId, contIface, ofportRequest, vlanTag, trunks, portType, mtu, intfType, contPodUid)
	if err != nil {
		return err
	}

	if err := d.setInterfaceUp(hostIfaceName); err != nil {
		return err
	}

	// TODO: HACK Check if there is a port added on br-hbn in order to add a patch on br-sfc by default
	// None for the shared SF: the nl2doca DAL rejects an untagged mapping
	// on the representor its VLANs use.
	if bridgeName == hbnBridge && contIface.Name != sharedSF {
		if err := createPatch(ctx, api, hostIfaceName, contIface.Name, hbnBridge, sfcBridge); err != nil {
			return err
		}
	}

	return nil
}

func (d *DpfCNI) refetchIface(iface *current.Interface) error {
	iface.Mac = d.getHardwareAddr(iface.Name)
	return nil
}

func splitVlanIds(trunks []*types.Trunk) ([]uint, error) {
	vlans := make(map[uint]bool)
	for _, item := range trunks {
		var minID uint = 0
		var maxID uint = 0
		if item.MinID != nil {
			minID = *item.MinID
			if minID > 4096 {
				return nil, errors.New("incorrect trunk minID parameter")
			}
		}
		if item.MaxID != nil {
			maxID = *item.MaxID
			if maxID > 4096 {
				return nil, errors.New("incorrect trunk maxID parameter")
			}
			if maxID < minID {
				return nil, errors.New("minID is greater than maxID in trunk parameter")
			}
		}
		if minID > 0 && maxID > 0 {
			for v := minID; v <= maxID; v++ {
				vlans[v] = true
			}
		}
		var id uint
		if item.ID != nil {
			id = *item.ID
			if id > 4096 {
				return nil, errors.New("incorrect trunk id parameter")
			}
			vlans[id] = true
		}
	}
	if len(vlans) == 0 {
		return nil, errors.New("trunk parameter is misconfigured")
	}
	vlanIds := make([]uint, 0, len(vlans))
	for k := range vlans {
		vlanIds = append(vlanIds, k)
	}
	sort.Slice(vlanIds, func(i, j int) bool { return vlanIds[i] < vlanIds[j] })
	return vlanIds, nil
}

// CmdAdd handles attaching a container to the configured network.
func (d *DpfCNI) CmdAdd(args *skel.CmdArgs) error {
	logCall("ADD", args)
	ctx := context.Background()

	envArgs, err := getEnvArgs(args.Args)
	if err != nil {
		return err
	}

	var mac string
	var ovnPort string
	var contPodUid string
	var dpfId string
	if envArgs != nil {
		mac = string(envArgs.MAC)
		ovnPort = string(envArgs.OvnPort)
		contPodUid = string(envArgs.K8S_POD_UID)
		dpfId = string(envArgs.K8S_POD_NAMESPACE) + "/" + string(envArgs.K8S_POD_NAME)
	}

	netconf, err := config.LoadConf(args.StdinData)
	if err != nil {
		return err
	}

	mtu := netconf.MTU
	if netconf.Args != nil && netconf.Args.CNI != nil && netconf.Args.CNI.MTU != 0 {
		envMTU := netconf.Args.CNI.MTU
		if envMTU > 528 && envMTU < 9216 {
			mtu = envMTU
		}
	}
	if netconf.SharedSF != "" && args.IfName == netconf.SharedSF {
		mtu = sharedSFMTU
	}
	var vlanTagNum uint = 0
	trunks := make([]uint, 0)
	portType := "access"
	if netconf.VlanTag == nil || len(netconf.Trunk) > 0 {
		portType = "trunk"
		if len(netconf.Trunk) > 0 {
			trunkVlanIds, err := splitVlanIds(netconf.Trunk)
			if err != nil {
				return err
			}
			trunks = append(trunks, trunkVlanIds...)
		}
	} else if netconf.VlanTag != nil {
		vlanTagNum = *netconf.VlanTag
	}
	api, err := d.OVS.Connect(ctx, netconf.SocketFile)
	if err != nil {
		return err
	}
	bridgeName, err := d.getBridgeName(ctx, api, netconf.BrName, ovnPort, netconf.DeviceID)
	if err != nil {
		return err
	}
	// save discovered bridge name to the netconf struct to make
	// sure it is save in the cache.
	// we need to cache discovered bridge name to make sure that we will
	// use the right bridge name in CmdDel
	netconf.BrName = bridgeName

	if err := api.ValidateBridgeExists(ctx, bridgeName); err != nil {
		return err
	}

	if isSharedSFVlan(netconf, args.IfName) {
		return addSharedSFVlan(ctx, api, args, netconf, dpfId, contPodUid, mtu)
	}

	// check if the device driver is the type of userspace driver
	userspaceMode := false
	if d.Sriov.IsOvsHardwareOffloadEnabled(netconf.DeviceID) {
		if d.Sriov.IsPCIDeviceName(netconf.DeviceID) {
			userspaceMode, err = d.Sriov.HasUserspaceDriver(netconf.DeviceID)
			if err != nil {
				return err
			}
		}
	}

	contNetns, err := d.Network.GetNS(args.Netns)
	if err != nil {
		return fmt.Errorf("failed to open netns %q: %v", args.Netns, err)
	}
	defer contNetns.Close()

	// ensure deviceID is set, since in DPF we use either SFs or VFs but not veth.
	// in addition, there is a bug in multus where the device id is not always set in the cni args. This can happen when
	// the pod requests a resource but the kubelet doesn't return the pod resource itself. Multus should have failed,
	// but it doesn't. To avoid creating a multus fork, we do this hack here.
	// See relevant buggy code: https://github.com/k8snetworkplumbingwg/multus-cni/blob/41013e7580396629a02213019baad1d0c84a6a2c/pkg/k8sclient/k8sclient.go#L291-L315
	if netconf.DeviceID == "" {
		return fmt.Errorf("deviceID is not set")
	}

	// userspace driver does not create a network interface for the VF on the host
	var origIfName string
	if d.Sriov.IsOvsHardwareOffloadEnabled(netconf.DeviceID) && !userspaceMode {
		if d.Sriov.IsPCIDeviceName(netconf.DeviceID) {
			origIfName, err = d.Sriov.GetVFLinkName(netconf.DeviceID)
		} else { // Auxiliary network device
			origIfName, err = d.Sriov.GetAuxLinkName(netconf.DeviceID)
		}
		if err != nil {
			return err
		}
	}

	// Cache NetConf for CmdDel
	if err = utils.SaveCache(config.GetCRef(args.ContainerID, args.IfName),
		&types.CachedNetConf{Netconf: netconf, OrigIfName: origIfName, UserspaceMode: userspaceMode}); err != nil {
		return fmt.Errorf("error saving NetConf %q", err)
	}

	var hostIface, contIface *current.Interface
	if d.Sriov.IsOvsHardwareOffloadEnabled(netconf.DeviceID) {
		hostIface, contIface, err = d.Sriov.SetupSriovInterface(contNetns, args.ContainerID, args.IfName, mac, mtu, netconf.DeviceID, userspaceMode)
		if err != nil {
			return err
		}
	} else {
		hostIface, contIface, err = d.setupVeth(contNetns, args.IfName, mac, mtu)
		if err != nil {
			return err
		}
	}

	if err := cleanupStaleHbn(ctx, api, contIface.Name); err != nil {
		return err
	}

	if err := cleanupStaleSfc(ctx, api, contIface.Name); err != nil {
		return err
	}

	dpfId += "/" + contIface.Name

	if err := cleanupStaleBridgePorts(ctx, api, bridgeName); err != nil {
		return err
	}

	if err := api.Get(ctx, &ovsmodel.Port{Name: hostIface.Name}); err == nil {
		log.Printf("CmdAdd port already managed by OVS trying to remove it: %v", hostIface.Name)
		// the stale port is not necessarily on the bridge we are about to attach to,
		// so look up the bridge that currently owns it.
		staleBridgeName, err := api.GetBridgeNameByPort(ctx, hostIface.Name)
		if err != nil {
			return err
		}
		if err := removeOvsPort(ctx, api, staleBridgeName, hostIface.Name); err != nil {
			return err
		}
	}

	if err = d.attachIfaceToBridge(ctx, api, bridgeName, hostIface.Name, contIface,
		netconf.OfportRequest, vlanTagNum, trunks,
		portType, netconf.InterfaceType, mtu, args.Netns,
		ovnPort, contPodUid, dpfId, netconf.SharedSF); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			// Unlike veth pair, OVS port will not be automatically removed
			// if the following IPAM configuration fails and netns gets removed.
			portName, portFound, err := getOvsPortForContIface(ctx, api, args.IfName, args.Netns)
			if err != nil {
				log.Printf("Failed best-effort cleanup: %v", err)
			}
			if portFound {
				if err := removeOvsPort(ctx, api, bridgeName, portName); err != nil {
					log.Printf("Failed best-effort cleanup: %v", err)
				}
				// TODO: HACK Check if there is a port added on br-hbn in order to delete a patches between br-sfc <-> br-hbn
				if bridgeName == hbnBridge {
					portOnBrA := fmt.Sprintf("p%s%s", portName, "brhbn")
					portOnBrB := fmt.Sprintf("p%s%s", portName, "brsfc")
					if err := removeOvsPort(ctx, api, hbnBridge, portOnBrA); err != nil {
						log.Printf("Failed best-effort cleanup: %v\n", err)
					}
					if err := removeOvsPort(ctx, api, sfcBridge, portOnBrB); err != nil {
						log.Printf("Failed best-effort cleanup: %v\n", err)
					}
				}
			}
		}
	}()

	result := &current.Result{
		Interfaces: []*current.Interface{hostIface, contIface},
	}

	// run the IPAM plugin
	// userspace driver does not support IPAM plugin,
	// because there is no network interface for the VF on the host
	if netconf.IPAM.Type != "" && !userspaceMode {
		var r cnitypes.Result
		r, err = d.IPAM.ExecAdd(netconf.IPAM.Type, args.StdinData)
		defer func() {
			if err != nil {
				if err := d.IPAM.ExecDel(netconf.IPAM.Type, args.StdinData); err != nil {
					log.Printf("Failed best-effort cleanup IPAM configuration: %v", err)
				}
			}
		}()
		if err != nil {
			return fmt.Errorf("failed to set up IPAM plugin type %q: %v", netconf.IPAM.Type, err)
		}

		// Convert the IPAM result into the current Result type
		var newResult *current.Result
		newResult, err = current.NewResultFromResult(r)
		if err != nil {
			return err
		}

		if len(newResult.IPs) == 0 {
			return errors.New("IPAM plugin returned missing IP config")
		}

		newResult.Interfaces = []*current.Interface{contIface}
		newResult.Interfaces[0].Mac = contIface.Mac

		for _, ipc := range newResult.IPs {
			// All addresses apply to the container interface
			ipc.Interface = current.Int(0)
		}

		// wait until OF port link state becomes up. This is needed to make
		// gratuitous arp for args.IfName to be sent over ovs bridge
		err = waitLinkUp(ctx, api, hostIface.Name, netconf.LinkStateCheckRetries, netconf.LinkStateCheckInterval)
		if err != nil {
			return err
		}

		err = contNetns.Do(func(_ ns.NetNS) error {
			if mac == "" && !d.Sriov.IsOvsHardwareOffloadEnabled(netconf.DeviceID) && len(newResult.IPs) >= 1 {
				containerMac := IPAddrToHWAddr(newResult.IPs[0].Address.IP)
				exists, err := d.Network.LinkExists(args.IfName)
				if err != nil {
					return fmt.Errorf("failed to lookup container interface %q: %v", args.IfName, err)
				}
				if !exists {
					return fmt.Errorf("failed to lookup container interface %q: not found", args.IfName)
				}
				err = d.assignMacToLink(args.IfName, containerMac)
				if err != nil {
					return err
				}
				newResult.Interfaces[0].Mac = containerMac.String()
			}
			err := d.IPAM.ConfigureIface(args.IfName, newResult)
			if err != nil {
				return err
			}
			contVeth, err := net.InterfaceByName(args.IfName)
			if err != nil {
				return fmt.Errorf("failed to look up %q: %v", args.IfName, err)
			}
			for _, ipc := range newResult.IPs {
				// if ip address version is 4
				if ipc.Address.IP.To4() != nil {
					// send gratuitous arp for other ends to refresh its arp cache
					err = arping.GratuitousArpOverIface(ipc.Address.IP, *contVeth)
					if err != nil {
						// ok to ignore returning this error
						log.Printf("error sending garp for ip %s: %v", ipc.Address.IP.String(), err)
					}
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		result = newResult
		result.Interfaces = []*current.Interface{hostIface, result.Interfaces[0]}

		for ifIndex, ifCfg := range result.Interfaces {
			// Adjust interface index with new container interface index in result.Interfaces
			if ifCfg.Name == args.IfName {
				for ipIndex := range result.IPs {
					result.IPs[ipIndex].Interface = current.Int(ifIndex)
				}
			}
		}
	}

	return cnitypes.PrintResult(result, netconf.CNIVersion)
}

func isSharedSFVlan(netconf *types.NetConf, ifName string) bool {
	return netconf.SharedSF != "" && ifName != netconf.SharedSF
}

// sharedSFVlanNetns returns the netns that owns the VLAN ports of an attachment: the one ADD cached,
// as DEL may come without CNI_NETNS, or CNI_NETNS for a cache saved without it.
func sharedSFVlanNetns(cache *types.CachedNetConf, args *skel.CmdArgs) string {
	if cache.Netns != "" {
		return cache.Netns
	}

	return args.Netns
}

func addSharedSFVlan(ctx context.Context, api ovsutils.API, args *skel.CmdArgs, netconf *types.NetConf, podDpfID, podUID string, mtu int) error {
	if netconf.BrName != hbnBridge {
		return fmt.Errorf("%s is a VLAN on shared SF %s, which needs bridge %s, not %s",
			args.IfName, netconf.SharedSF, hbnBridge, netconf.BrName)
	}

	if netconf.IPAM.Type != "" {
		return fmt.Errorf("%s is a VLAN on shared SF %s, which does not support IPAM", args.IfName, netconf.SharedSF)
	}

	if netconf.DeviceID != "" {
		return fmt.Errorf("%s is a VLAN on shared SF %s, which needs a network without a device resource", args.IfName, netconf.SharedSF)
	}

	if err := utils.SaveCache(config.GetCRef(args.ContainerID, args.IfName),
		&types.CachedNetConf{Netconf: netconf, Netns: args.Netns}); err != nil {
		return fmt.Errorf("error saving NetConf %q", err)
	}

	if err := attachSharedSFVlan(ctx, api, podDpfID, podUID, args.Netns, args.IfName, netconf.SharedSF, mtu); err != nil {
		return err
	}

	result := &current.Result{
		Interfaces: []*current.Interface{{Name: args.IfName, Sandbox: args.Netns}},
	}

	return cnitypes.PrintResult(result, netconf.CNIVersion)
}

func waitLinkUp(ctx context.Context, api ovsutils.API, ofPortName string, retryCount, interval int) error {
	if retryCount < 1 {
		return fmt.Errorf("retryCount must be at least 1, got %d", retryCount)
	}
	checkInterval := time.Duration(interval) * time.Millisecond
	for i := 1; i <= retryCount; i++ {
		portState, err := api.GetInterfaceLinkState(ctx, ofPortName)
		if err != nil {
			log.Printf("error in retrieving port %s state: %v", ofPortName, err)
		} else {
			if portState == ovsmodel.InterfaceLinkStateUp {
				break
			}
		}
		if i == retryCount {
			return fmt.Errorf("The OF port %s state is not up, try increasing number of retries/interval config parameter", ofPortName)
		}
		time.Sleep(checkInterval)
	}
	return nil
}

func removeOvsPort(ctx context.Context, api ovsutils.API, bridgeName, portName string) error {
	return api.DelPortByName(ctx, bridgeName, portName, &ovsutils.DelPortOpt{Owner: ovsPortOwner})
}

// CmdDel handles removing a container from the configured network.
func (d *DpfCNI) CmdDel(args *skel.CmdArgs) error {
	logCall("DEL", args)
	ctx := context.Background()

	cRef := config.GetCRef(args.ContainerID, args.IfName)
	cache, err := config.LoadConfFromCache(cRef)
	if err != nil {
		// If cmdDel() fails, cached netconf is cleaned up by
		// the followed defer call. However, subsequence calls
		// of cmdDel() from kubelet fail in a dead loop due to
		// cached netconf doesn't exist.
		// Return nil when loadConfFromCache fails since the rest
		// of cmdDel() code relies on netconf as input argument
		// and there is no meaning to continue.
		return nil
	}

	defer func() {
		if err == nil {
			if err := utils.CleanCache(cRef); err != nil {
				log.Printf("Failed cleaning up cache: %v", err)
			}
		}
	}()

	envArgs, err := getEnvArgs(args.Args)
	if err != nil {
		return err
	}

	var ovnPort, dpfId string

	if envArgs != nil {
		ovnPort = string(envArgs.OvnPort)
		dpfId = string(envArgs.K8S_POD_NAMESPACE) + "/" + string(envArgs.K8S_POD_NAME) + "/" + args.IfName
	}
	api, err := d.OVS.Connect(ctx, cache.Netconf.SocketFile)
	if err != nil {
		return err
	}
	bridgeName, err := d.getBridgeName(ctx, api, cache.Netconf.BrName, ovnPort, cache.Netconf.DeviceID)
	if err != nil {
		return err
	}

	if err := api.ValidateBridgeExists(ctx, bridgeName); err != nil {
		return err
	}

	if isSharedSFVlan(cache.Netconf, args.IfName) {
		err = detachSharedSFVlan(ctx, api, args.IfName, sharedSFVlanNetns(cache, args))
		return err
	}

	if cache.Netconf.IPAM.Type != "" {
		err = d.IPAM.ExecDel(cache.Netconf.IPAM.Type, args.StdinData)
		if err != nil {
			return err
		}
	}

	if args.Netns == "" {
		// For empty netns: verify port exists by dpfID before deletion, don't rely on deviceID alone.
		if dpfId != "" {
			_, err := api.GetIfaceWithExternalIDs(ctx, map[string]string{ovsutils.DPFIDKey: dpfId})
			if err != nil {
				if errors.Is(err, ovsutils.ErrIfaceNotFound) {
					return nil
				}
				return err
			}
		}

		// The CNI_NETNS parameter may be empty according to version 0.4.0
		// of the CNI spec (https://github.com/containernetworking/cni/blob/spec-v0.4.0/SPEC.md).
		if d.Sriov.IsOvsHardwareOffloadEnabled(cache.Netconf.DeviceID) {
			// SR-IOV Case - The sriov device is moved into host network namespace when args.Netns is empty.
			// This happens container is killed due to an error (example: CrashLoopBackOff, OOMKilled)
			var rep string
			if rep, err = d.Sriov.GetNetRepresentor(cache.Netconf.DeviceID); err != nil {
				return err
			}
			if err = removeOvsPort(ctx, api, bridgeName, rep); err != nil {
				// Don't throw err as delete can be called multiple times because of error in ResetOffloadDev and ovs
				// port is already deleted in a previous invocation.
				log.Printf("Error: %v\n", err)
			}
			// there is no network interface in case of userspace driver, so OrigIfName is empty
			if !cache.UserspaceMode {
				if err = d.Sriov.ResetOffloadDev(args, cache.Netconf.DeviceID, cache.OrigIfName); err != nil {
					return err
				}
			}
		}
		return nil
	}

	// Unlike veth pair, OVS port will not be automatically removed when
	// container namespace is gone. Find port matching DEL arguments and remove
	// it explicitly.
	portName, portFound, err := getOvsPortForContIface(ctx, api, args.IfName, args.Netns)
	if err != nil {
		// aserdean: Just log the error. The port might be removed by another enitity.
		log.Printf("Failed to obtain OVS port for given connection: %v. For args.IfName: %v and args.Netns: %v. Ignoring error!", err, args.IfName, args.Netns)
	}

	// TODO: HACK Check if there is a port added on br-hbn in order to delete a patches between br-sfc <-> br-hbn
	if bridgeName == hbnBridge {
		portOnBrA := fmt.Sprintf("p%s%s", portName, "brhbn")
		portOnBrB := fmt.Sprintf("p%s%s", portName, "brsfc")
		if err := removeOvsPort(ctx, api, hbnBridge, portOnBrA); err != nil {
			log.Printf("Error: %v\n", err)
		}
		if err := removeOvsPort(ctx, api, sfcBridge, portOnBrB); err != nil {
			log.Printf("Error: %v\n", err)
		}
	}

	// Do not return an error if the port was not found, it may have been
	// already removed by someone.
	if portFound {
		if err := removeOvsPort(ctx, api, bridgeName, portName); err != nil {
			return err
		}
	}

	if d.Sriov.IsOvsHardwareOffloadEnabled(cache.Netconf.DeviceID) {
		// there is no network interface in case of userspace driver, so OrigIfName is empty
		if !cache.UserspaceMode {
			err = d.Sriov.ReleaseVF(args, cache.OrigIfName)
			if err != nil {
				// try to reset vf into original state as much as possible in case of error
				if err := d.Sriov.ResetOffloadDev(args, cache.Netconf.DeviceID, cache.OrigIfName); err != nil {
					log.Printf("Failed best-effort cleanup of VF %s: %v", cache.OrigIfName, err)
				}
			}
		}
	} else {
		err = d.Network.WithNetNSPath(args.Netns, func(ns.NetNS) error {
			err = d.Network.DelLinkByName(args.IfName)
			return err
		})
		// do the following as per cni spec (i.e. Plugins should generally complete a DEL action
		// without error even if some resources are missing)
		if _, ok := err.(ns.NSPathNotExistErr); ok || err == ip.ErrLinkNotFound {
			if portFound {
				if err := d.Network.DelLinkByName(portName); err != nil {
					log.Printf("Failed best-effort cleanup of %s: %v", portName, err)
				}
			}
			return nil
		}
	}

	return err
}

// CmdCheck verifies that container networking matches the configured state.
func (d *DpfCNI) CmdCheck(args *skel.CmdArgs) error {
	logCall("CHECK", args)
	ctx := context.Background()

	netconf, err := config.LoadConf(args.StdinData)
	if err != nil {
		return err
	}

	ovsHWOffloadEnable := d.Sriov.IsOvsHardwareOffloadEnabled(netconf.DeviceID)

	envArgs, err := getEnvArgs(args.Args)
	if err != nil {
		return err
	}
	var ovnPort, podDpfID string
	if envArgs != nil {
		ovnPort = string(envArgs.OvnPort)
		podDpfID = string(envArgs.K8S_POD_NAMESPACE) + "/" + string(envArgs.K8S_POD_NAME)
	}
	api, err := d.OVS.Connect(ctx, netconf.SocketFile)
	if err != nil {
		return err
	}
	// cached config may contain bridge name which were automatically
	// discovered in CmdAdd, we need to re-discover the bridge name before we validating the cache
	bridgeName, err := d.getBridgeName(ctx, api, netconf.BrName, ovnPort, netconf.DeviceID)
	if err != nil {
		return err
	}
	netconf.BrName = bridgeName

	// check cache
	cRef := config.GetCRef(args.ContainerID, args.IfName)
	cache, err := config.LoadConfFromCache(cRef)
	if err != nil {
		return err
	}

	if err := validateCache(cache, netconf); err != nil {
		return err
	}

	// HBN's init container creates the VLAN netdev after the CNI runs, so only OVS is checked.
	if isSharedSFVlan(netconf, args.IfName) {
		return checkSharedSFVlan(ctx, api, podDpfID, args.IfName, args.Netns, netconf.SharedSF)
	}

	// TODO: CmdCheck for userspace driver
	if cache.UserspaceMode {
		return nil
	}

	// run the IPAM plugin
	// userspace driver does not support IPAM plugin,
	// because there is no network interface for the VF on the host
	if netconf.NetConf.IPAM.Type != "" && !cache.UserspaceMode {
		err = d.IPAM.ExecCheck(netconf.NetConf.IPAM.Type, args.StdinData)
		if err != nil {
			return fmt.Errorf("failed to check with IPAM plugin type %q: %v", netconf.NetConf.IPAM.Type, err)
		}
	}

	// Parse previous result.
	if netconf.NetConf.RawPrevResult == nil {
		return fmt.Errorf("Required prevResult missing")
	}
	if err := version.ParsePrevResult(&netconf.NetConf); err != nil {
		return err
	}
	result, err := current.NewResultFromResult(netconf.NetConf.PrevResult)
	if err != nil {
		return err
	}

	var contIntf, hostIntf current.Interface
	// Find interfaces
	for _, intf := range result.Interfaces {
		if args.IfName == intf.Name {
			if args.Netns == intf.Sandbox {
				contIntf = *intf
			}
		} else {
			// Check prevResults for ips against values found in the host
			if err := d.validateInterface(*intf, true, ovsHWOffloadEnable); err != nil {
				return err
			}
			hostIntf = *intf
		}
	}

	// The namespace must be the same as what was configured
	if args.Netns != contIntf.Sandbox {
		return fmt.Errorf("Sandbox in prevResult %s doesn't match configured netns: %s",
			contIntf.Sandbox, args.Netns)
	}

	netns, err := d.Network.GetNS(args.Netns)
	if err != nil {
		return fmt.Errorf("failed to open netns %q: %v", args.Netns, err)
	}
	defer netns.Close()

	// Check prevResults for ips and routes against values found in the container
	if err := netns.Do(func(_ ns.NetNS) error {

		// Check interface against values found in the container
		err := d.validateInterface(contIntf, false, ovsHWOffloadEnable)
		if err != nil {
			return err
		}

		err = d.Network.ValidateExpectedInterfaceIPs(args.IfName, result.IPs)
		if err != nil {
			return err
		}

		err = d.Network.ValidateExpectedRoute(result.Routes)
		if err != nil {
			return err
		}
		return nil
	}); err != nil {
		return err
	}

	// ovs specific check
	if err := d.validateOvs(ctx, args, netconf, hostIntf.Name); err != nil {
		return err
	}

	return nil
}

func validateCache(cache *types.CachedNetConf, netconf *types.NetConf) error {
	if cache.Netconf.BrName != netconf.BrName {
		return fmt.Errorf("BrName mismatch. cache=%s,netconf=%s",
			cache.Netconf.BrName, netconf.BrName)
	}

	if cache.Netconf.SocketFile != netconf.SocketFile {
		return fmt.Errorf("SocketFile mismatch. cache=%s,netconf=%s",
			cache.Netconf.SocketFile, netconf.SocketFile)
	}

	if cache.Netconf.IPAM.Type != netconf.IPAM.Type {
		return fmt.Errorf("IPAM mismatch. cache=%s,netconf=%s",
			cache.Netconf.IPAM.Type, netconf.IPAM.Type)
	}

	if cache.Netconf.DeviceID != netconf.DeviceID {
		return fmt.Errorf("DeviceID mismatch. cache=%s,netconf=%s",
			cache.Netconf.DeviceID, netconf.DeviceID)
	}

	return nil
}

func (d *DpfCNI) validateInterface(intf current.Interface, isHost bool, hwOffload bool) error {
	var err error
	var iftype string
	if isHost {
		iftype = "Host"
	} else {
		iftype = "Container"
	}

	if intf.Name == "" {
		return fmt.Errorf("%s interface name missing in prevResult: %v", iftype, intf.Name)
	}
	exists, err := d.Network.LinkExists(intf.Name)
	if err != nil {
		return fmt.Errorf("Error: %s failed to check Interface in prevResult: %s: %v", iftype, intf.Name, err)
	}
	if !exists {
		return fmt.Errorf("Error: %s Interface name in prevResult: %s not found", iftype, intf.Name)
	}
	if !isHost && intf.Sandbox == "" {
		return fmt.Errorf("Error: %s interface %s should not be in host namespace", iftype, intf.Name)
	}
	if !hwOffload {
		isVeth, err := d.Network.IsLinkVeth(intf.Name)
		if err != nil {
			return fmt.Errorf("Error: %s failed to check Interface type in prevResult: %s: %v", iftype, intf.Name, err)
		}
		if !isVeth {
			return fmt.Errorf("Error: %s interface %s not of type veth/p2p", iftype, intf.Name)
		}
	}

	hwAddr, err := d.Network.GetLinkHardwareAddr(intf.Name)
	if err != nil {
		return fmt.Errorf("Error: %s failed to get Interface MAC in prevResult: %s: %v", iftype, intf.Name, err)
	}
	if intf.Mac != "" && intf.Mac != hwAddr.String() {
		return fmt.Errorf("Error: Interface %s Mac %s doesn't match %s Mac: %s", intf.Name, intf.Mac, iftype, hwAddr)
	}

	return nil
}

func (d *DpfCNI) validateOvs(ctx context.Context, args *skel.CmdArgs, netconf *types.NetConf, hostIfname string) error {
	envArgs, err := getEnvArgs(args.Args)
	if err != nil {
		return err
	}
	var ovnPort string
	if envArgs != nil {
		ovnPort = string(envArgs.OvnPort)
	}
	api, err := d.OVS.Connect(ctx, netconf.SocketFile)
	if err != nil {
		return err
	}
	bridgeName, err := d.getBridgeName(ctx, api, netconf.BrName, ovnPort, netconf.DeviceID)
	if err != nil {
		return err
	}

	if err := api.ValidateBridgeExists(ctx, bridgeName); err != nil {
		return err
	}

	ifaces, err := api.ListInterfacesWithError(ctx)
	if err != nil {
		return err
	}
	if len(ifaces) > 0 {
		log.Printf("found %d interfaces with error", len(ifaces))
		return fmt.Errorf("Error: There are some interfaces in error state: %v", ifaces)
	}

	vlanState, err := api.GetPortVLANState(ctx, hostIfname)
	if err != nil {
		return fmt.Errorf("Error: Failed to retrieve port %s state: %v", hostIfname, err)
	}
	vlanMode := ""
	if vlanState.Mode != nil {
		vlanMode = string(*vlanState.Mode)
	}

	// check vlan tag
	if netconf.VlanTag == nil {
		if vlanState.Tag != nil {
			return fmt.Errorf("vlan tag mismatch. ovs=%d,netconf=nil", *vlanState.Tag)
		}
	} else {
		if vlanState.Tag == nil {
			return fmt.Errorf("vlan tag mismatch. ovs=nil,netconf=%d", *netconf.VlanTag)
		}
		if uint(*vlanState.Tag) != *netconf.VlanTag {
			return fmt.Errorf("vlan tag mismatch. ovs=%d,netconf=%d", *vlanState.Tag, *netconf.VlanTag)
		}
		if vlanMode != "access" {
			return fmt.Errorf("vlan mode mismatch. expected=access,real=%s", vlanMode)
		}
	}

	// check trunk
	netconfTrunks := make([]uint, 0)
	if len(netconf.Trunk) > 0 {
		trunkVlanIds, err := splitVlanIds(netconf.Trunk)
		if err != nil {
			return err
		}
		netconfTrunks = append(netconfTrunks, trunkVlanIds...)
	}
	ovsTrunks := append([]int(nil), vlanState.Trunks...)
	sort.Ints(ovsTrunks)
	if len(ovsTrunks) != len(netconfTrunks) {
		return fmt.Errorf("trunk mismatch. ovs=%v,netconf=%v", ovsTrunks, netconfTrunks)
	}
	if len(netconfTrunks) > 0 {
		for i := 0; i < len(ovsTrunks); i++ {
			if uint(ovsTrunks[i]) != netconfTrunks[i] {
				return fmt.Errorf("trunk mismatch. ovs=%v,netconf=%v", ovsTrunks, netconfTrunks)
			}
		}

		if vlanMode != "trunk" {
			return fmt.Errorf("vlan mode mismatch. expected=trunk,real=%s", vlanMode)
		}
	}

	return nil
}
