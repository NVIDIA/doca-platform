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

package dpuset

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"

	"k8s.io/utils/ptr"
)

// dpuDriftReason enumerates the spec fields that can diverge between a DPU and
// its owning DPUSet's DPUTemplate. The constants are listed in fixed precedence
// order; computeDPUDrift always returns reasons in this order so callers get
// stable, deterministic output.
type dpuDriftReason string

const (
	driftReasonBFB               dpuDriftReason = "BFB"
	driftReasonDPUFlavor         dpuDriftReason = "DPUFlavor"
	driftReasonSecureBoot        dpuDriftReason = "SecureBoot"
	driftReasonBlueFieldSoftware dpuDriftReason = "BlueFieldSoftware"
	driftReasonClusterSelector   dpuDriftReason = "ClusterSelector"
)

// dpuDrift records every field that has diverged between a DPU and its owning
// DPUSet's DPUTemplate. Reasons and Diffs are index-aligned: Reasons[i] corresponds
// to Diffs[i].
type dpuDrift struct {
	Reasons []dpuDriftReason
	Diffs   []string // human-readable, e.g. "BFB: bfb-v1 -> bfb-v2"
}

// empty reports whether no drift was detected.
func (d dpuDrift) empty() bool { return len(d.Reasons) == 0 }

// without returns a copy with the given reasons removed. Used to skip
// driftReasonClusterSelector in dpu.status.outdated: RollingUpdate recreates the
// DPU itself, and OnDelete reports the mismatch as a ClusterSelectorChangePending
// event instead.
func (d dpuDrift) without(exclude ...dpuDriftReason) dpuDrift {
	if len(exclude) == 0 {
		return d
	}
	skip := make(map[dpuDriftReason]struct{}, len(exclude))
	for _, r := range exclude {
		skip[r] = struct{}{}
	}
	var out dpuDrift
	for i, r := range d.Reasons {
		if _, drop := skip[r]; drop {
			continue
		}
		out.Reasons = append(out.Reasons, r)
		out.Diffs = append(out.Diffs, d.Diffs[i])
	}
	return out
}

// outdatedReasonForDrift maps each (non-cluster-selector) drift reason to the
// reason string used in dpu.status.outdated.reason.
var outdatedReasonForDrift = map[dpuDriftReason]string{
	driftReasonBFB:               provisioningv1.DPUOutdatedReasonBFB,
	driftReasonDPUFlavor:         provisioningv1.DPUOutdatedReasonDPUFlavor,
	driftReasonSecureBoot:        provisioningv1.DPUOutdatedReasonSecureBoot,
	driftReasonBlueFieldSoftware: provisioningv1.DPUOutdatedReasonBlueFieldSoftware,
}

// computeDPUDrift returns every drift reason between the DPU and its owning
// DPUSet's DPUTemplate. dpuClusters is used only to evaluate the ClusterSelector
// reason; passing nil/empty effectively skips that check. For template-mode DPUSets
// the caller supplies the per-DPU templateEval (computed once per reconcile by
// evalTemplateDPUs); it is ignored for static-flavor DPUSets. computeDPUDrift is pure
// over its inputs and performs no client reads.
func (r *DPUSetReconciler) computeDPUDrift(dpuSet provisioningv1.DPUSet, dpu provisioningv1.DPU, dpuClusters []provisioningv1.DPUCluster, eval templateEval) dpuDrift {
	var d dpuDrift
	t := dpuSet.Spec.DPUTemplate.Spec
	s := dpu.Spec

	if t.BFB != nil && t.BFB.Name != ptr.Deref(s.BFB, "") {
		d.Reasons = append(d.Reasons, driftReasonBFB)
		d.Diffs = append(d.Diffs, fmt.Sprintf("BFB: %s -> %s", ptr.Deref(s.BFB, ""), t.BFB.Name))
	}
	if isTemplateMode(&dpuSet) {
		// Template mode: dpu.spec.dpuFlavor holds a per-DPU generated name, so the direct
		// name comparison below is meaningless. The caller's templateEval (re-render compared
		// against the existing generated DPUFlavor, plus name/existence checks) decides whether
		// the DPU must be reprovisioned.
		if eval.disrupt {
			d.Reasons = append(d.Reasons, driftReasonDPUFlavor)
			d.Diffs = append(d.Diffs, "DPUFlavor: generated flavor diverged from DPUFlavorTemplate")
		}
	} else if ptr.Deref(t.DPUFlavor, "") != s.DPUFlavor {
		d.Reasons = append(d.Reasons, driftReasonDPUFlavor)
		d.Diffs = append(d.Diffs, fmt.Sprintf("DPUFlavor: %s -> %s", s.DPUFlavor, ptr.Deref(t.DPUFlavor, "")))
	}
	if !reflect.DeepEqual(t.SecureBoot, s.SecureBoot) {
		d.Reasons = append(d.Reasons, driftReasonSecureBoot)
		d.Diffs = append(d.Diffs, fmt.Sprintf("SecureBoot: %s -> %s", formatBoolPtr(s.SecureBoot), formatBoolPtr(t.SecureBoot)))
	}
	if t.BlueFieldSoftware != nil && t.BlueFieldSoftware.Name != ptr.Deref(s.BlueFieldSoftware, "") {
		d.Reasons = append(d.Reasons, driftReasonBlueFieldSoftware)
		d.Diffs = append(d.Diffs, fmt.Sprintf("BlueFieldSoftware: %s -> %s", ptr.Deref(s.BlueFieldSoftware, ""), t.BlueFieldSoftware.Name))
	}

	if t.Cluster != nil && !matchDPUClusterSelector(t.Cluster.Selector, s.Cluster, dpuClusters) {
		d.Reasons = append(d.Reasons, driftReasonClusterSelector)
		d.Diffs = append(d.Diffs, "ClusterSelector: matched -> not matched")
	}
	return d
}

// formatBoolPtr renders a *bool as "<nil>" or strconv.FormatBool(*b) for human-readable diffs.
func formatBoolPtr(b *bool) string {
	if b == nil {
		return "<nil>"
	}
	return strconv.FormatBool(*b)
}

// detectOutdated reports whether the DPU has drifted from its owning DPUSet's
// template or its referenced DPUFlavor's spec.
//
// Returns true when at least one disruptive field (BFB / DPUFlavor / SecureBoot /
// BlueFieldSoftware) has diverged, or when no disruptive drift exists and the
// referenced DPUFlavor's spec generation differs from what the DPU agent last
// applied (OutdatedDPUFlavorConfig). The result is strategy-agnostic — the same
// signal is produced under OnDelete and RollingUpdate. Cluster-selector
// mismatches are intentionally excluded: a non-nil outdated field disables
// in-place reconfiguration (see inplace_reconfig.go), RollingUpdate recreates
// the DPU anyway, and OnDelete reports the mismatch as an event. When
// multiple fields have diverged, reason reports the first in fixed precedence
// order (BFB -> DPUFlavor -> SecureBoot -> BlueFieldSoftware ->
// DPUFlavorConfig) and message lists every detected mismatch. The returned
// values populate dpu.status.outdated.
func (r *DPUSetReconciler) detectOutdated(dpuSet provisioningv1.DPUSet, dpu provisioningv1.DPU, dpuClusters []provisioningv1.DPUCluster, eval templateEval, flavorGeneration int64) (outdated bool, reason string, message string) {
	drift := r.computeDPUDrift(dpuSet, dpu, dpuClusters, eval).without(driftReasonClusterSelector)
	if !drift.empty() {
		primary, ok := outdatedReasonForDrift[drift.Reasons[0]]
		if !ok {
			// Defensive guard — ClusterSelector already filtered, map covers all remaining reasons.
			return false, "", ""
		}
		msg := fmt.Sprintf("DPU template has changed (%s).", strings.Join(drift.Diffs, ", "))
		return true, primary, msg
	}
	return detectFlavorConfigOutdated(dpu, flavorGeneration)
}

// detectFlavorConfigOutdated reports config-only DPUFlavor spec drift when the
// DPU agent has already recorded an applied flavor generation and the live
// DPUFlavor's metadata.generation differs from it.
func detectFlavorConfigOutdated(dpu provisioningv1.DPU, flavorGeneration int64) (bool, string, string) {
	if flavorGeneration <= 0 || dpu.Status.AgentStatus == nil || dpu.Status.AgentStatus.AppliedFlavorGeneration <= 0 {
		return false, "", ""
	}
	applied := dpu.Status.AgentStatus.AppliedFlavorGeneration
	if flavorGeneration == applied {
		return false, "", ""
	}
	return true, provisioningv1.DPUOutdatedReasonDPUFlavorConfig,
		fmt.Sprintf("DPUFlavor spec has changed (generation %d -> %d).", applied, flavorGeneration)
}

// isConfigOutdated reports whether the DPU is marked outdated specifically for
// config-only DPUFlavor spec drift that can be resolved by in-place reconfig.
func isConfigOutdated(dpu *provisioningv1.DPU) bool {
	return dpu.Status.Outdated != nil && dpu.Status.Outdated.Reason == provisioningv1.DPUOutdatedReasonDPUFlavorConfig
}

// isDisruptivelyOutdated reports whether the DPU is marked outdated for a
// disruptive drift reason that requires reprovisioning rather than in-place
// reconfiguration.
func isDisruptivelyOutdated(dpu *provisioningv1.DPU) bool {
	return dpu.Status.Outdated != nil && !isConfigOutdated(dpu)
}
