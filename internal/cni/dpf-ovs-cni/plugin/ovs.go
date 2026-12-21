// Modifications copyright (C) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// Modifications copyright (C) 2017 Che Wei, Lin
// Copyright 2014 Cisco Systems Inc. All rights reserved.
// Copyright 2019 Red Hat Inc. All rights reserved.

// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
// http://www.apache.org/licenses/LICENSE-2.0

// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// DPF-OVS-CNI helpers around ovsutils.API: ofport allocation, external_ids
// schema, patch-port wiring, and raw-libovsdb queries ovsutils doesn't expose.

package plugin

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/nvidia/doca-platform/pkg/ovsmodel"
	"github.com/nvidia/doca-platform/pkg/ovsutils"

	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/ovn-org/libovsdb/ovsdb"
	"k8s.io/apimachinery/pkg/util/sets"
)

const (
	ovsPortOwner = "ovs-cni.network.kubevirt.io"
	sfcBridge    = "br-sfc"
	hbnBridge    = "br-hbn"
)

// OpenvSwitch limits the port numbers that it automatically assigns to
// the range 1 through 32,767, inclusive.  Controllers therefore have
// free use of ports 32,768 and up. Maximum valid ofport_request is 65279.
// Hence valid `ofport_request` range is from 32768 to 65279 (inclusive)
// See: https://github.com/openvswitch/ovs/blob/a8b0e4cab94f57bc414b20b4af43c7c5a800cf6c/vswitchd/vswitch.xml#L2738-L2760
const (
	minOFPort   = uint(32768)
	maxOFPort   = uint(65279)
	oFPortCount = maxOFPort - minOFPort + 1
)

// VLAN IDs for the interfaces on a shared SF, 0 and 4095 being reserved by 802.1Q.
const (
	minSharedSFVlan   = uint(1)
	maxSharedSFVlan   = uint(4094)
	sharedSFVlanCount = maxSharedSFVlan - minSharedSFVlan + 1
)

// The shared SF carries the VLANs of the other interfaces, whatever their MTU, so it gets the
// largest MTU the DPF CRDs allow. HBN's init container sets the same MTU on it in the pod.
const sharedSFMTU = 9216

var errObjectNotFound = errors.New("object not found")

// hashToOFPort maps an interface name to an ofport in [minOFPort, maxOFPort].
func hashToOFPort(s string) uint {
	h := fnv.New32a()
	h.Write([]byte(s))
	return minOFPort + uint(h.Sum32()%uint32(oFPortCount))
}

// resolveOFPort picks a collision-free ofport_request for intfName on a bridge.
// It starts from the hash-derived candidate and linear-probes within
// [minOFPort, maxOFPort] until an unused slot is found.
//
// Basic steps are:
// a) check if the candidate is used, if not used, return as a valid candidate
// b) if it is in use, probe = minOFPort + (candidate - minOFPort + i) % oFPortCount
// c) if the probe is used, increment i and repeat
// i is a step offset (1, 2, 3, …),
//
// Example (minOFPort=10, oFPortCount=5 → range [10,14]):
//
//	candidate = 12, ports 12 and 13 already used
//	  i=1 → 10 + (2+1)%5 = 13  (used, skip)
//	  i=2 → 10 + (2+2)%5 = 14  (free, return 14)
func resolveOFPort(intfName string, usedPorts map[uint]bool) uint {
	candidate := hashToOFPort(intfName)
	if !usedPorts[candidate] {
		return candidate
	}
	for i := uint(1); i < oFPortCount; i++ { // i is uint to match oFPortCount and the arithmetic below
		probe := minOFPort + (candidate-minOFPort+i)%oFPortCount
		if !usedPorts[probe] {
			return probe
		}
	}
	// All slots occupied: return 0 so the caller omits ofport_request and
	// lets OVS auto-assign. Should not happen in practice.
	return 0
}

// getUsedOFPorts returns ofports in use across ALL bridges in one OVSDB read.
// Superset across bridges is fine, resolveOFPort just skips a few extra slots.
func getUsedOFPorts(ctx context.Context, api ovsutils.API) (map[uint]bool, error) {
	selectAll := ovsdb.Operation{
		Op:      "select",
		Table:   "Interface",
		Where:   []ovsdb.Condition{},
		Columns: []string{"ofport", "ofport_request"},
	}
	results, err := ovsdbTransact(ctx, api, []ovsdb.Operation{selectAll})
	if err != nil {
		return nil, fmt.Errorf("select all interfaces: %w", err)
	}

	used := make(map[uint]bool)
	for _, row := range results[0].Rows {
		// Prefer the actual ofport assigned by OVS. If it is -1 the
		// interface is still being configured, so fall back to
		// ofport_request to reserve the slot it has already claimed.
		if v, ok := row["ofport"]; ok {
			if p, ok := v.(float64); ok && p > 0 {
				used[uint(p)] = true
				continue
			}
		}
		if v, ok := row["ofport_request"]; ok {
			if p, ok := v.(float64); ok && p > 0 {
				used[uint(p)] = true
			}
		}
	}
	log.Printf("getUsedOFPorts: %d ports in use", len(used))
	return used, nil
}

// createPort creates an OVS port on bridgeName.
// Composes ovsutils.AddPort with DPF-specific external_ids schema and
// collision-free ofport_request selection.
func createPort(ctx context.Context, api ovsutils.API, bridgeName, intfName, contNetnsPath, ovnPortName, dpfId string, contIface *current.Interface, ofportRequest uint, vlanTag uint, trunks []uint, portType string, mtu int, intfType string, contPodUid string) error {
	if ofportRequest == 0 {
		usedPorts, err := getUsedOFPorts(ctx, api)
		if err != nil {
			return fmt.Errorf("query used ofports: %w", err)
		}
		ofportRequest = resolveOFPort(intfName, usedPorts)
	}
	log.Printf("createPort: ofportRequest=%d", ofportRequest)

	var ifaceExtIDs map[string]string
	if ovnPortName != "" || dpfId != "" {
		ifaceExtIDs = map[string]string{
			"iface-id":        ovnPortName,
			ovsutils.DPFIDKey: dpfId,
			"iface-mac":       contIface.Mac,
		}
	}

	portExtIDs := map[string]string{
		"contPodUid": contPodUid,
		"contNetns":  contNetnsPath,
		"contIface":  contIface.Name,
		"owner":      ovsPortOwner,
	}

	// DPF CRDs enforce MTU in [1280, 9216] (IPv6 floor), anything below is treated as unset.
	var mtuPtr *int
	if mtu >= 1280 {
		m := mtu
		mtuPtr = &m
	}

	var ofportReqPtr *int
	if ofportRequest != 0 {
		o := int(ofportRequest)
		ofportReqPtr = &o
	}

	vlanMode := ovsmodel.PortVLANMode(portType)
	var tagPtr *int
	var trunksInts []int
	if portType == "access" {
		t := int(vlanTag)
		tagPtr = &t
	} else if len(trunks) > 0 {
		trunksInts = make([]int, 0, len(trunks))
		for _, t := range trunks {
			trunksInts = append(trunksInts, int(t))
		}
	}

	return api.AddPort(ctx, ovsutils.PortConfig{
		Name:                 intfName,
		BridgeName:           bridgeName,
		InterfaceType:        intfType,
		MTU:                  mtuPtr,
		InterfaceExternalIDs: ifaceExtIDs,
		PortExternalIDs:      portExtIDs,
		OFPortRequest:        ofportReqPtr,
		VLANMode:             &vlanMode,
		Tag:                  tagPtr,
		Trunks:               trunksInts,
		WaitForOFPortFree:    ofportReqPtr != nil,
	})
}

// cleanupStaleHbn removes plugin-owned ports tagged hbn_netdev=contIfaceName from br-hbn.
// br-sfc cleanup belongs to cleanupStaleSfc (upstream RM #4690834).
func cleanupStaleHbn(ctx context.Context, api ovsutils.API, contIfaceName string) error {
	results, err := arrayByCondition(
		ctx, api,
		"Interface",
		ovsdb.NewCondition("external_ids", ovsdb.ConditionIncludes, mustOvsMap(map[string]string{"hbn_netdev": contIfaceName})),
		[]string{"name", "external_ids"},
	)
	if err != nil {
		return err
	}

	for _, row := range results {
		if err := api.DelPortByName(ctx, hbnBridge, row["name"].(string), &ovsutils.DelPortOpt{Owner: ovsPortOwner}); err != nil {
			return err
		}
	}
	return nil
}

// cleanupStaleSfc removes plugin-owned ports tagged dpf-id=contIfaceName from br-sfc.
func cleanupStaleSfc(ctx context.Context, api ovsutils.API, contIfaceName string) error {
	results, err := arrayByCondition(
		ctx, api,
		"Interface",
		ovsdb.NewCondition("external_ids", ovsdb.ConditionIncludes, mustOvsMap(map[string]string{ovsutils.DPFIDKey: contIfaceName})),
		[]string{"name", "external_ids"},
	)
	if err != nil {
		return err
	}

	for _, row := range results {
		if err := api.DelPortByName(ctx, sfcBridge, row["name"].(string), &ovsutils.DelPortOpt{Owner: ovsPortOwner}); err != nil {
			return err
		}
	}
	return nil
}

// cleanupStaleBridgePorts removes plugin-owned ports on bridgeName whose container netns is
// gone. Keyed on the netns rather than the port name, which changes when the device does.
func cleanupStaleBridgePorts(ctx context.Context, api ovsutils.API, bridgeName string) error {
	bridge, err := api.GetBridgeWithName(ctx, bridgeName)
	if err != nil {
		return err
	}
	onBridge := sets.New(bridge.Ports...)

	rows, err := arrayByCondition(
		ctx, api,
		"Port",
		ovsdb.NewCondition("external_ids", ovsdb.ConditionIncludes, mustOvsMap(map[string]string{
			"owner": ovsPortOwner,
		})),
		[]string{"_uuid", "name", "external_ids"},
	)
	if err != nil {
		return err
	}

	for _, row := range rows {
		name, _ := row["name"].(string)
		if name == "" || !onBridge.Has(rowUUID(row)) {
			continue
		}
		extIDs := rowExternalIDs(row)
		// A live netns means the owning container is still running, including this pod on a
		// CmdAdd retry. Ports with no recorded netns are never ours to remove.
		if !netnsGone(extIDs["contNetns"]) {
			continue
		}
		log.Printf("CmdAdd removing stale port %s on %s left by pod %s", name, bridgeName, extIDs["contPodUid"])
		// Best-effort, a leftover we do not own must not block this pod from being attached.
		if err := api.DelPortByUUID(ctx, bridgeName, rowUUID(row), &ovsutils.DelPortOpt{Owner: ovsPortOwner}); err != nil {
			log.Printf("Failed best-effort cleanup of stale port %s on %s: %v", name, bridgeName, err)
		}
	}
	return nil
}

// netnsGone reports whether path is absent, meaning the container that owned it is gone.
// An empty path counts as present, there is nothing to prove staleness with.
func netnsGone(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return os.IsNotExist(err)
}

// rowUUID returns the _uuid column of an OVSDB row, which decodes either as ovsdb.UUID or
// as a bare string depending on the caller.
func rowUUID(row ovsdb.Row) string {
	switch v := row["_uuid"].(type) {
	case ovsdb.UUID:
		return v.GoUUID
	case string:
		return v
	}
	return ""
}

// rowExternalIDs flattens the external_ids column of an OVSDB row into a string map.
func rowExternalIDs(row ovsdb.Row) map[string]string {
	ids := map[string]string{}
	ovsMap, ok := row["external_ids"].(ovsdb.OvsMap)
	if !ok {
		return ids
	}
	for k, v := range ovsMap.GoMap {
		key, keyOK := k.(string)
		value, valueOK := v.(string)
		if keyOK && valueOK {
			ids[key] = value
		}
	}
	return ids
}

// createPatch creates a pair of patch ports linking brA and brB.
// The br-hbn-side patch carries nl2doca DAL metadata in interface external_ids.
// Each port is recreated rather than left as-is, so external_ids stay in sync
// when the same host iface is reused by a new container.
func createPatch(ctx context.Context, api ovsutils.API, intfName, contIfaceName, brA, brB string) error {
	portOnBrA := patchPortName(intfName, brA)
	portOnBrB := patchPortName(intfName, brB)

	if err := addPatchPort(ctx, api, brA, portOnBrA, portOnBrB, intfName, contIfaceName); err != nil {
		return err
	}
	return addPatchPort(ctx, api, brB, portOnBrB, portOnBrA, intfName, contIfaceName)
}

func patchPortName(intfName, bridge string) string {
	return fmt.Sprintf("p%s%s", intfName, strings.ReplaceAll(bridge, "-", ""))
}

func addPatchPort(ctx context.Context, api ovsutils.API, bridgeName, portName, peerName, hostIfaceName, contIfaceName string) error {
	ifaceExtIDs := map[string]string{"iface-id": hostIfaceName, ovsutils.DPFIDKey: contIfaceName, "iface-mac": ""}
	if strings.HasSuffix(portName, "brhbn") {
		// Required by the nl2doca DAL, only on the br-hbn-side patch port.
		ifaceExtIDs = map[string]string{"hbn_rep_ofport": hostIfaceName, "hbn_netdev": contIfaceName}
	}

	return addPatchPortWithExternalIDs(ctx, api, bridgeName, portName, peerName, ifaceExtIDs, map[string]string{"owner": ovsPortOwner})
}

func addPatchPortWithExternalIDs(ctx context.Context, api ovsutils.API, bridgeName, portName, peerName string, ifaceExtIDs, portExtIDs map[string]string) error {
	if err := api.DelPortByName(ctx, bridgeName, portName, &ovsutils.DelPortOpt{Owner: ovsPortOwner}); err != nil {
		return fmt.Errorf("delete stale patch port %s: %w", portName, err)
	}

	usedPorts, err := getUsedOFPorts(ctx, api)
	if err != nil {
		return fmt.Errorf("query used ofports: %w", err)
	}
	var ofportPtr *int
	if ofport := resolveOFPort(portName, usedPorts); ofport != 0 {
		v := int(ofport)
		ofportPtr = &v
	}

	vlanMode := ovsmodel.PortVLANMode("trunk")
	return api.AddPort(ctx, ovsutils.PortConfig{
		Name:                 portName,
		BridgeName:           bridgeName,
		InterfaceType:        "patch",
		InterfaceOptions:     map[string]string{"peer": peerName},
		InterfaceExternalIDs: ifaceExtIDs,
		PortExternalIDs:      portExtIDs,
		OFPortRequest:        ofportPtr,
		VLANMode:             &vlanMode,
		WaitForOFPortFree:    ofportPtr != nil,
	})
}

func attachSharedSFVlan(ctx context.Context, api ovsutils.API, podDpfID, podUID, contNetns, contIfaceName, sharedSF string, mtu int) error {
	representor, err := api.GetIfaceWithExternalIDs(ctx, map[string]string{ovsutils.DPFIDKey: podDpfID + "/" + sharedSF})
	if err != nil {
		return fmt.Errorf("find the representor of shared SF %s, which must be attached before %s: %w", sharedSF, contIfaceName, err)
	}

	if err := cleanupStaleHbn(ctx, api, contIfaceName); err != nil {
		return err
	}

	if err := cleanupStaleSfc(ctx, api, contIfaceName); err != nil {
		return err
	}

	vlans, err := sharedSFVlans(ctx, api, representor.Name)
	if err != nil {
		return err
	}

	used := map[uint]bool{}
	for _, vlan := range vlans {
		used[vlan] = true
	}

	vlan := resolveSharedSFVlan(contIfaceName, used)
	if vlan == 0 {
		return fmt.Errorf("no free VLAN on shared SF %s for %s", sharedSF, contIfaceName)
	}

	hbnExtIDs := map[string]string{
		"hbn_rep_ofport": representor.Name,
		"hbn_netdev":     contIfaceName,
		"hbn_rep_vlan":   strconv.FormatUint(uint64(vlan), 10),
	}
	// HBN's init container gives the VLAN the MTU the interface would get as an SF of its own;
	// as in createPort, a smaller MTU counts as unset.
	if mtu >= 1280 {
		hbnExtIDs["hbn_mtu"] = strconv.Itoa(mtu)
	}

	owner := sharedSFVlanOwner(contIfaceName, contNetns)
	owner["contPodUid"] = podUID
	portOnHbn := patchPortName(contIfaceName, hbnBridge)
	portOnSfc := patchPortName(contIfaceName, sfcBridge)
	if err := addPatchPortWithExternalIDs(ctx, api, hbnBridge, portOnHbn, portOnSfc, hbnExtIDs, owner); err != nil {
		return err
	}

	if err := addPatchPortWithExternalIDs(ctx, api, sfcBridge, portOnSfc, portOnHbn, map[string]string{
		"iface-id":        contIfaceName,
		ovsutils.DPFIDKey: podDpfID + "/" + contIfaceName,
		"iface-mac":       "",
	}, owner); err != nil {
		if delErr := deleteSharedSFVlanPorts(ctx, api, contIfaceName, contNetns); delErr != nil {
			log.Printf("Failed to remove %s after %s failed: %v", portOnHbn, portOnSfc, delErr)
		}

		return err
	}

	return nil
}

// resolveSharedSFVlan picks the VLAN of intfName on a shared SF the way resolveOFPort picks an
// ofport, so an interface keeps its VLAN when its pod is re-created. It returns 0 if none is free.
func resolveSharedSFVlan(intfName string, usedVlans map[uint]bool) uint {
	h := fnv.New32a()
	h.Write([]byte(intfName))
	candidate := uint(h.Sum32() % uint32(sharedSFVlanCount))
	for i := uint(0); i < sharedSFVlanCount; i++ {
		if vlan := minSharedSFVlan + (candidate+i)%sharedSFVlanCount; !usedVlans[vlan] {
			return vlan
		}
	}

	return 0
}

// sharedSFVlans maps the br-hbn patch ports on the shared SF behind representor to their VLANs.
func sharedSFVlans(ctx context.Context, api ovsutils.API, representor string) (map[string]uint, error) {
	rows, err := arrayByCondition(ctx, api, "Interface",
		ovsdb.NewCondition("external_ids", ovsdb.ConditionIncludes, mustOvsMap(map[string]string{"hbn_rep_ofport": representor})),
		[]string{"name", "external_ids"})
	if err != nil {
		return nil, fmt.Errorf("find the VLANs on %s: %w", representor, err)
	}

	vlans := map[string]uint{}
	for _, row := range rows {
		name, _ := row["name"].(string)
		if vlan := parseSharedSFVlan(rowExternalIDs(row)["hbn_rep_vlan"]); vlan != 0 {
			vlans[name] = vlan
		}
	}

	return vlans, nil
}

// parseSharedSFVlan returns 0 if s is not a VLAN ID.
func parseSharedSFVlan(s string) uint {
	vlan, err := strconv.ParseUint(s, 10, 16)
	if err != nil || uint(vlan) < minSharedSFVlan || uint(vlan) > maxSharedSFVlan {
		return 0
	}

	return uint(vlan)
}

func detachSharedSFVlan(ctx context.Context, api ovsutils.API, contIfaceName, contNetns string) error {
	// Without its netns a DEL cannot tell its ports from those of the next pod, which reuses the names.
	if contNetns == "" {
		return nil
	}

	return deleteSharedSFVlanPorts(ctx, api, contIfaceName, contNetns)
}

func sharedSFVlanOwner(contIfaceName, contNetns string) map[string]string {
	return map[string]string{"owner": ovsPortOwner, "contIface": contIfaceName, "contNetns": contNetns}
}

func sharedSFVlanPorts(ctx context.Context, api ovsutils.API, contIfaceName, contNetns string) ([]ovsdb.Row, error) {
	rows, err := arrayByCondition(ctx, api, "Port",
		ovsdb.NewCondition("external_ids", ovsdb.ConditionIncludes, mustOvsMap(sharedSFVlanOwner(contIfaceName, contNetns))),
		[]string{"_uuid", "name", "interfaces"})
	if err != nil {
		return nil, err
	}

	names := sets.New(patchPortName(contIfaceName, hbnBridge), patchPortName(contIfaceName, sfcBridge))
	var owned []ovsdb.Row
	for _, row := range rows {
		if name, _ := row["name"].(string); names.Has(name) {
			owned = append(owned, row)
		}
	}

	return owned, nil
}

func deleteSharedSFVlanPorts(ctx context.Context, api ovsutils.API, contIfaceName, contNetns string) error {
	rows, err := sharedSFVlanPorts(ctx, api, contIfaceName, contNetns)
	if err != nil {
		return err
	}

	var ops []ovsdb.Operation
	for _, row := range rows {
		port := ovsdb.UUID{GoUUID: rowUUID(row)}
		ports := ovsdb.OvsSet{GoSet: []interface{}{port}}
		ops = append(ops,
			ovsdb.Operation{
				Op:        ovsdb.OperationMutate,
				Table:     "Bridge",
				Where:     []ovsdb.Condition{ovsdb.NewCondition("ports", ovsdb.ConditionIncludes, ports)},
				Mutations: []ovsdb.Mutation{*ovsdb.NewMutation("ports", ovsdb.MutateOperationDelete, ports)},
			},
			ovsdb.Operation{
				Op:    ovsdb.OperationDelete,
				Table: "Port",
				Where: []ovsdb.Condition{ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, port)},
			})
		for _, iface := range rowUUIDSet(row["interfaces"]) {
			ops = append(ops, ovsdb.Operation{
				Op:    ovsdb.OperationDelete,
				Table: "Interface",
				Where: []ovsdb.Condition{ovsdb.NewCondition("_uuid", ovsdb.ConditionEqual, iface)},
			})
		}
	}

	if len(ops) == 0 {
		return nil
	}

	_, err = ovsdbTransact(ctx, api, ops)
	return err
}

func rowUUIDSet(value interface{}) []ovsdb.UUID {
	switch v := value.(type) {
	case ovsdb.UUID:
		return []ovsdb.UUID{v}
	case ovsdb.OvsSet:
		var uuids []ovsdb.UUID
		for _, elem := range v.GoSet {
			if uuid, ok := elem.(ovsdb.UUID); ok {
				uuids = append(uuids, uuid)
			}
		}

		return uuids
	}

	return nil
}

func checkSharedSFVlan(ctx context.Context, api ovsutils.API, podDpfID, contIfaceName, contNetns, sharedSF string) error {
	rows, err := sharedSFVlanPorts(ctx, api, contIfaceName, contNetns)
	if err != nil {
		return err
	}

	owned := sets.New[string]()
	for _, row := range rows {
		name, _ := row["name"].(string)
		owned.Insert(name)
	}

	portOnHbn := patchPortName(contIfaceName, hbnBridge)
	portOnSfc := patchPortName(contIfaceName, sfcBridge)
	want := map[string]map[string]string{
		portOnHbn: {"hbn_netdev": contIfaceName},
		portOnSfc: {"iface-id": contIfaceName},
	}
	if podDpfID != "" {
		representor, err := api.GetIfaceWithExternalIDs(ctx, map[string]string{ovsutils.DPFIDKey: podDpfID + "/" + sharedSF})
		if err != nil {
			return fmt.Errorf("find the representor of shared SF %s: %w", sharedSF, err)
		}

		want[portOnHbn]["hbn_rep_ofport"] = representor.Name
		want[portOnSfc][ovsutils.DPFIDKey] = podDpfID + "/" + contIfaceName
	}

	var hbnIface *ovsmodel.Interface
	for _, p := range []struct{ bridge, name, peer string }{
		{hbnBridge, portOnHbn, portOnSfc},
		{sfcBridge, portOnSfc, portOnHbn},
	} {
		if !owned.Has(p.name) {
			return fmt.Errorf("patch port %s of %s is missing", p.name, contIfaceName)
		}

		onBridge, err := api.IsPortInBr(ctx, p.bridge, p.name)
		if err != nil {
			return err
		}

		if !onBridge {
			return fmt.Errorf("patch port %s of %s is not on %s", p.name, contIfaceName, p.bridge)
		}

		iface, err := api.GetIfaceWithName(ctx, p.name)
		if err != nil {
			return err
		}

		if iface.Type != "patch" || iface.Options["peer"] != p.peer {
			return fmt.Errorf("patch port %s of %s does not peer with %s", p.name, contIfaceName, p.peer)
		}

		for key, value := range want[p.name] {
			if iface.ExternalIDs[key] != value {
				return fmt.Errorf("patch port %s of %s has %s=%q, expected %q", p.name, contIfaceName, key, iface.ExternalIDs[key], value)
			}
		}

		if p.bridge == hbnBridge {
			hbnIface = iface
		}
	}

	vlan := parseSharedSFVlan(hbnIface.ExternalIDs["hbn_rep_vlan"])
	if vlan == 0 {
		return fmt.Errorf("patch port %s of %s has hbn_rep_vlan=%q, expected a VLAN ID in %d-%d",
			portOnHbn, contIfaceName, hbnIface.ExternalIDs["hbn_rep_vlan"], minSharedSFVlan, maxSharedSFVlan)
	}

	vlans, err := sharedSFVlans(ctx, api, hbnIface.ExternalIDs["hbn_rep_ofport"])
	if err != nil {
		return err
	}

	for name, other := range vlans {
		if name != portOnHbn && other == vlan {
			return fmt.Errorf("patch port %s of %s has VLAN %d, which %s also uses", portOnHbn, contIfaceName, vlan, name)
		}
	}

	return nil
}

// getOvsPortForContIface returns the ovs port name for a container interface.
// Returns ("", false, nil) if no matching port exists.
func getOvsPortForContIface(ctx context.Context, api ovsutils.API, contIface, contNetnsPath string) (string, bool, error) {
	searchMap := map[string]string{
		"contNetns": contNetnsPath,
		"contIface": contIface,
		"owner":     ovsPortOwner,
	}
	ovsmap, err := ovsdb.NewOvsMap(searchMap)
	if err != nil {
		return "", false, err
	}

	condition := ovsdb.NewCondition("external_ids", ovsdb.ConditionIncludes, ovsmap)
	port, err := findByCondition(ctx, api, "Port", condition, []string{"name", "external_ids"})
	if err != nil {
		if errors.Is(err, errObjectNotFound) {
			return "", false, nil
		}
		return "", false, err
	}

	return fmt.Sprintf("%v", port["name"]), true, nil
}

// ************************ Internal helpers ********************

// ovsdbTransact runs ops and returns the per-operation results, surfacing
// per-op errors as a single combined error.
func ovsdbTransact(ctx context.Context, api ovsutils.API, ops []ovsdb.Operation) ([]ovsdb.OperationResult, error) {
	reply, err := api.Transact(ctx, ops...)
	if err != nil {
		return nil, fmt.Errorf("OVS transact: %w", err)
	}

	if len(reply) < len(ops) {
		return nil, errors.New("OVS transaction failed. Less replies than operations")
	}

	for _, o := range reply {
		if o.Error != "" {
			return nil, errors.New("OVS Transaction failed err " + o.Error + " Details: " + o.Details)
		}
	}

	return reply, nil
}

func findByCondition(ctx context.Context, api ovsutils.API, table string, condition ovsdb.Condition, columns []string) (map[string]interface{}, error) {
	selectOp := ovsdb.Operation{
		Op:    "select",
		Table: table,
		Where: []ovsdb.Condition{condition},
	}

	if columns != nil {
		selectOp.Columns = columns
	}

	transactionResult, err := ovsdbTransact(ctx, api, []ovsdb.Operation{selectOp})
	if err != nil {
		return nil, err
	}

	if len(transactionResult) != 1 {
		return nil, fmt.Errorf("unknown error")
	}

	operationResult := transactionResult[0]
	if operationResult.Error != "" {
		return nil, fmt.Errorf("%s - %s", operationResult.Error, operationResult.Details)
	}

	if len(operationResult.Rows) != 1 {
		return nil, fmt.Errorf("%w in the table %s", errObjectNotFound, table)
	}

	return operationResult.Rows[0], nil
}

func arrayByCondition(ctx context.Context, api ovsutils.API, table string, condition ovsdb.Condition, columns []string) ([]ovsdb.Row, error) {
	selectOp := ovsdb.Operation{
		Op:    "select",
		Table: table,
		Where: []ovsdb.Condition{condition},
	}

	if columns != nil {
		selectOp.Columns = columns
	}

	transactionResult, err := ovsdbTransact(ctx, api, []ovsdb.Operation{selectOp})
	if err != nil {
		return nil, err
	}

	if len(transactionResult) != 1 {
		return nil, fmt.Errorf("unknown error")
	}

	operationResult := transactionResult[0]
	if operationResult.Error != "" {
		return nil, fmt.Errorf("%s - %s", operationResult.Error, operationResult.Details)
	}

	return operationResult.Rows, nil
}

// mustOvsMap panics on error, unreachable for the typed map[string]string callers.
func mustOvsMap(m map[string]string) ovsdb.OvsMap {
	res, err := ovsdb.NewOvsMap(m)
	if err != nil {
		panic(fmt.Errorf("ovsdb.NewOvsMap: %w", err))
	}
	return res
}
