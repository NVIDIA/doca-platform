/*
Copyright 2026 NVIDIA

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

// Package netaddr writes hosts, host:port pairs and URLs that are correct for IPv4, IPv6 and DNS
// names. It only formats and parses text: it never resolves a name or opens a connection.
package netaddr

import (
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// HostPort returns host:port for a dial or a URL. An IPv6 literal is written in brackets and in its
// canonical form, an IPv4-mapped IPv6 address as IPv4, and an IPv4 literal or a name as given. It
// returns an error for an empty host, a host that has a port or brackets, an address with a zone,
// a name that can't be a URL host, and a port outside 1 to 65535.
func HostPort(host string, port int) (string, error) {
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("port %d is outside 1 to 65535", port)
	}
	text, err := hostText(host)
	if err != nil {
		return "", err
	}
	// JoinHostPort brackets the host when it contains a colon, which only an IPv6 literal can.
	return net.JoinHostPort(text, strconv.Itoa(port)), nil
}

// URLHost returns host as it is written in a URL that has no port: an IPv6 literal in brackets and
// in its canonical form, an IPv4-mapped IPv6 address as IPv4, and an IPv4 literal or a name as
// given. It returns an error for the same hosts as HostPort.
func URLHost(host string) (string, error) {
	text, err := hostText(host)
	if err != nil {
		return "", err
	}
	if strings.Contains(text, ":") {
		return "[" + text + "]", nil
	}
	return text, nil
}

// HTTPSURL returns the URL https://host:port, with host:port written as HostPort writes it.
func HTTPSURL(host string, port int) (*url.URL, error) {
	hostPort, err := HostPort(host, port)
	if err != nil {
		return nil, err
	}
	return &url.URL{
		Scheme: "https",
		Host:   hostPort,
	}, nil
}

// CanonicalIP returns the canonical text of an IP address, so that two addresses compare as
// addresses, not as text: "fd00:0::1" and "FD00::1" are both "fd00::1". A zone is dropped, and an
// IPv4-mapped IPv6 address is written as the IPv4 address. Text that isn't an IP address is
// returned as is.
func CanonicalIP(text string) string {
	addr, err := netip.ParseAddr(text)
	if err != nil {
		return text
	}
	return addr.WithZone("").Unmap().String()
}

// FamilyOf returns the IP family of an address: IPv4 or IPv6. An IPv4-mapped IPv6 address is IPv4.
func FamilyOf(addr string) (corev1.IPFamily, error) {
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return "", fmt.Errorf("%q is not an IP address", addr)
	}
	if ip.Unmap().Is4() {
		return corev1.IPv4Protocol, nil
	}
	return corev1.IPv6Protocol, nil
}

// RangeSize returns how many addresses lie from start to end, both included. ok is false when the
// two are in different families, start comes after end, or the count doesn't fit in a uint64.
func RangeSize(start, end netip.Addr) (size uint64, ok bool) {
	start, end = start.Unmap(), end.Unmap()
	if !start.IsValid() || !end.IsValid() || start.Is4() != end.Is4() || start.Compare(end) > 0 {
		return 0, false
	}
	count := new(big.Int).Sub(new(big.Int).SetBytes(end.AsSlice()), new(big.Int).SetBytes(start.AsSlice()))
	count.Add(count, big.NewInt(1))
	if !count.IsUint64() {
		return 0, false
	}
	return count.Uint64(), true
}

// hostText checks host and returns the text to write for it: an IP literal in canonical form, with
// an IPv4-mapped IPv6 address as IPv4, or a name unchanged.
func hostText(host string) (string, error) {
	if host == "" {
		return "", errors.New("host is empty")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" {
			return "", fmt.Errorf("host %q has a zone, which isn't supported", host)
		}
		return addr.Unmap().String(), nil
	}
	if strings.ContainsAny(host, "[]") {
		return "", fmt.Errorf("host %q must not be in brackets", host)
	}
	if strings.Contains(host, ":") {
		return "", fmt.Errorf("host %q must be an IP address or a name without a port", host)
	}
	// A name must stay the whole host of a URL. The URL parser rejects, decodes or splits off what a
	// host can't hold, such as a path, a user, a query, an escape or a space.
	if u, err := url.Parse("https://" + host); err != nil || u.Host != host {
		return "", fmt.Errorf("host %q is not a valid host name", host)
	}
	return host, nil
}
