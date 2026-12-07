---
title: "DOCA Weave DHCP Client Guidance"
---

This page is for operators who configure **data-path interfaces** attached to a Weave virtual network so those
interfaces obtain an overlay IPv4 address and overlay routes from the Weave DHCP agent.

This guidance is **IPv4 DHCP only**. IPv6 overlay prefixes are advertised with Router Advertisement Route Information
Options, not DHCP option 121.

A related but different `/31` constraint applies to **DPU underlay** addressing. See
[Populate DPUDevices with E/W Network values](README.md#4-populate-dpudevices-with-ew-network-values).

[[_TOC_]]

## What Weave DHCP advertises

Weave overlay IPv4 addressing is a point-to-point **/31** (RFC 3021). Both addresses in the `/31` are usable hosts.
There is no dedicated network or broadcast address.

Spectrum-X copies the underlay host bits into the overlay address. When the Spectrum-X **host-id is 0**, the Weave DHCP
agent leases the `/31` zero address (last octet `.0`), for example `44.16.0.0/31`, which matches the subnet network id.
The DHCP next-hop is the peer (`44.16.0.1`).

The `weave-dhcp-agent` sends the following DHCPv4 options:

| Option | Name | Value |
|---|---|---|
| `3` | Router/default gateway | Empty, preventing dnsmasq from advertising itself as the default gateway. |
| `26` | Interface MTU | Configured by `DHCP_OPT_MTU`; default `9000`. |
| `121` | Classless static routes | Software plane and rail prefixes of the overlay subnet, via the peer as gateway. |
| `28` | Broadcast address | Sent with leased address so that the peer address may be used as the route gateway. (workaround for P2P networks) |

## Known limitation with systemd-networkd

Ubuntu Netplan defaults to **systemd-networkd**.

When the overlay lease is `*.*.*.0` (Spectrum-X host-id 0), systemd-networkd treats that address as a network id and
installs the connected prefix and/or option 121 destinations with **`scope host`**. Those routes stay local to the
interface and are not forwarded via the `/31` peer, so overlay east/west traffic fails.

Typical symptom:

* The netdev has an IPv4 address (`ip -4 addr` shows `44.16.0.0/31` or similar).
* `ip route show dev <netdev>` shows overlay prefixes with `scope host` instead of `via <dhcp-peer>`.
* Example of a bad route: `44.16.0.0/13 dev ens6np0 proto dhcp scope host`
* Example of a good route: `44.16.0.0/13 via 44.16.0.1 dev ens6np0 proto dhcp`

NetworkManager does not apply that host-id 0 restriction and installs option 121 via the peer.

> [!NOTE]
> This is a systemd-networkd bug with `/31` point-to-point links, tracked in
> [systemd/systemd#43841](https://github.com/systemd/systemd/issues/43841). The fix is merged upstream in
> [systemd/systemd#43843](https://github.com/systemd/systemd/pull/43843) but is not backported yet, so keep the
> NetworkManager workaround below until your distribution ships it.

## Impact

DPU isolation (OpenFlow) and `vpcctl` attachments can be READY while host overlay destinations are installed with
`scope host`. Those prefixes stay local to the netdev and are not sent via the `/31` peer. Workloads that use those
netdevs cannot reach other overlay endpoints until a compatible DHCP client installs option 121 as unicast routes via
the `/31` peer.

## Recommended workaround

Use **NetworkManager** as the DHCP client on **only** the Weave data-path interfaces (for example: the host netdev
interfaces). Leave management and OOB interfaces on systemd-networkd if that is already the cluster standard.

Prerequisite: NetworkManager is installed and running on the worker.

```shell
systemctl is-active NetworkManager
```

Netplan example aligned with [Obtain IPs using DHCP](README.md#obtain-ips-using-dhcp). Set `renderer: NetworkManager`
per device, on each ethernet, so every other host NIC stays on systemd-networkd.

> [!WARNING]
> Do not set a top-level `renderer: NetworkManager` under `network:`. Netplan merges every file in `/etc/netplan/`
> into one configuration, so a top-level renderer in any file becomes the default for the whole machine and moves
> the management and OOB interfaces off systemd-networkd, which can drop your connection to the worker.

The lease carries addresses, routes, and the link MTU. See
[MTU on the data-path interfaces](#mtu-on-the-data-path-interfaces) for additional MTU guidelines.

**Sample netplan configuration file:**

```yaml
network:
  version: 2
  ethernets:
    ens6np0:
      renderer: NetworkManager
      dhcp4: true
    ens5np0:
      renderer: NetworkManager
      dhcp4: true
```

Replace `ens6np0` / `ens5np0` with the netdev names on your workers, then apply the configuration:

```shell
sudo netplan apply
```

## MTU on the data-path interfaces

The `weave-dhcp-agent` lease carries the interface MTU DHCP option (defaults to 9000) which netplan uses to set the interface MTU.
The DPUFlavorTemplate requests `mtu_request=9216` on the DPU uplinks and rail ports, the default MTU DHCP option of 9000 on the host PFs leaves room for the overlay headers
the DPU adds. It is possible to set a different MTU to advertise by `weave-dhcp-agent` by setting the `DHCP_OPT_MTU` env variable in the agent's DPUServiceConfiguration however it should not be required in most cases.

> [!NOTE]
> It is possible to configure any value that stays under the DPU uplink MTU minus the VXLAN overhead the DPU adds,
> 50 bytes over an IPv4 underlay and 70 over IPv6, counting the outer IP, UDP, VXLAN and inner Ethernet headers
> it carries. With `mtu_request=9216` that caps the host PFs to 9146 (the minimum between 9166 on IPv4 and 9146 on IPv6),
> so 9000 is safe for either family.

Jumbo frames have to be enabled end to end. An underlay switch port or DPU uplink with a smaller MTU drops large
frames with no sign of it on the host while ARP and a default sized ping keep working, so confirm the path with a
do-not-fragment ping sized to the MTU (9000 minus 28 bytes of IPv4 and ICMP header):

```shell
ip link show ens6np0
ping -I ens6np0 -M do -s 8972 44.16.0.4
```

## Verify overlay routes

Confirm the lease and that option 121 landed as a unicast route via the DHCP peer, **not** `scope host`.

```shell
ip -4 addr show ens6np0
ip route show dev ens6np0
```

You should see the rail and software plane prefixes via the peer, for example:

```text
44.16.0.0/16 via 44.16.0.1 dev ens6np0 proto dhcp
44.16.0.0/13 via 44.16.0.1 dev ens6np0 proto dhcp
```

If the same prefixes appear with `scope host` and no `via`, the worker is still using systemd-networkd on that
interface.

## IPv4 link-local addresses on the rails and software planes

A `169.254.x.y/16` address on a rail and software plane interface is IPv4 link-local (RFC 3927, also known as APIPA).
The host network client self-assigns it, the Weave DHCP agent never leases it.

Typical symptom, shown for the `ens6np0` interface of one rail and software plane:

* The interface has no overlay lease: `ip -4 addr show ens6np0` shows a `169.254.x.y/16` address and no `/31`.
* `ip route show dev ens6np0` shows `169.254.0.0/16 dev ens6np0 scope link` instead of the overlay prefixes.

The host network client fell back to link-local because the overlay lease never completed. The address is the symptom,
not the cause: check that the `vpcctl` attachment for that rail and software plane exists, that `weave-dhcp-agent`
runs on the DPU and that the DISCOVER leaves on the expected plane. The client log shows a DHCPv4 timeout right before
the link-local address is configured, for example in the NetworkManager journal.

```shell
nmcli device show ens6np0 | grep -E 'DHCP4|IP4'
journalctl -u NetworkManager -b | grep -iE 'dhcp|169\.254'
```

On NetworkManager 1.40 and later you can keep the fallback off these interfaces, so a failed lease shows up as no IPv4
address instead of a plausible looking one.

```yaml
network:
  version: 2
  ethernets:
    ens6np0:
      renderer: NetworkManager
      dhcp4: true
      networkmanager:
        passthrough:
          ipv4.link-local: "disabled"
```

> [!WARNING]
> Do not disable link-local on these interfaces with netplan's `link-local: []`. That key covers IPv6 as well, and
> the IPv6 overlay prefixes arrive in Router Advertisements that need an IPv6 link-local address on the interface.

`netplan apply` does not remove an address that is already on a device, so flush the leftover one after fixing the
configuration, then apply netplan again so NetworkManager retries the lease.

```shell
sudo ip -4 addr flush dev ens6np0 scope link
sudo netplan apply
```

## Stale routes after switching renderer

Handing an interface from systemd-networkd to NetworkManager can leave the old `scope host` entries behind, so a
correct Netplan file still shows bad routes. Flush the interface's routes and bounce the link so NetworkManager takes a
fresh lease.

```shell
sudo ip -4 route flush dev ens6np0
sudo ip link set ens6np0 down
sudo ip link set ens6np0 up
```
