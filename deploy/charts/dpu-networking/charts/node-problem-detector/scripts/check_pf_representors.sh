#!/usr/bin/env bash

#  2026 NVIDIA CORPORATION & AFFILIATES
#
#  Licensed under the Apache License, Version 2.0 (the License);
#  you may not use this file except in compliance with the License.
#  You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
#  Unless required by applicable law or agreed to in writing, software
#  distributed under the License is distributed on an AS IS BASIS,
#  WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
#  See the License for the specific language governing permissions and
#  limitations under the License.

# Check that the DPU eswitch exposes at least one host PF representor.
#
# The expected count is not known: a hidden PF (NUM_OF_PF=1 with HIDE_PORT2_PF) keeps its
# PCI function but has no representor. So only require that one exists. None means the
# eswitch is not in switchdev mode, or something else went wrong.
#
# A host PF representor has a non-empty phys_switch_id and a phys_port_name like pf0 or
# c1pf0. This excludes uplinks (p0) and VF/SF representors. Only netdevs of BlueField PCI
# functions are looked at, other NICs on the DPU have their own host PF representors.
# /sys is the host sysfs, so no nsenter is needed.

# A DPU has hundreds of netdevs. Use the read builtin instead of $(cat) or grep, a fork
# per file makes this check hit the NPD timeout. REPLY is empty if the attribute is
# unreadable.
read_attr() {
	REPLY=""
	{ read -r REPLY < "$1"; } 2> /dev/null
	return 0
}

for pci in /sys/bus/pci/devices/*; do
	# BlueField PF IDs: 0xa2d6 BF2, 0xa2dc BF3, 0xa2df BF4 (keep in sync with pci.go).
	read_attr "$pci/device"
	case "$REPLY" in
	0xa2d6 | 0xa2dc | 0xa2df) ;;
	*) continue ;;
	esac
	# VFs have a physfn symlink.
	[ -e "$pci/physfn" ] && continue
	for dev in "$pci"/net/*; do
		# Match the name first, it skips most netdevs without a second read.
		read_attr "$dev/phys_port_name"
		[[ "$REPLY" =~ ^(c[0-9]+)?pf[0-9]+$ ]] || continue
		read_attr "$dev/phys_switch_id"
		[ -n "$REPLY" ] && exit 0
	done
done

echo "No host PF representors found on the DPU eswitch"
exit 1
