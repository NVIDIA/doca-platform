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

package e2e

import (
	"testing"

	. "github.com/onsi/gomega"
)

// dpuSetSnapshot returns a DPUSet artifact whose template carries the given applyOnLabelChange value.
// A nil value omits the field, as the server does after the CRD default is dropped.
func dpuSetSnapshot(generation int, applyOnLabelChange interface{}, maxUnavailable string) map[string]interface{} {
	nodeEffect := map[string]interface{}{"action": map[string]interface{}{"noEffect": true}}
	if applyOnLabelChange != nil {
		nodeEffect["applyOnLabelChange"] = applyOnLabelChange
	}
	return map[string]interface{}{
		"apiVersion": "provisioning.dpu.nvidia.com/v1alpha1",
		"kind":       "DPUSet",
		"name":       "set",
		"namespace":  "dpf-operator-system",
		"uid":        "uid-set",
		"generation": generation,
		"spec": map[string]interface{}{
			"strategy": map[string]interface{}{
				"rollingUpdate": map[string]interface{}{"maxUnavailable": maxUnavailable},
			},
			"dpuTemplate": map[string]interface{}{
				"spec": map[string]interface{}{
					"nodeEffect": nodeEffect,
				},
			},
		},
	}
}

// TestNormalizeDPUSetApplyOnLabelChange checks that only the removal of a stored false is excused.
func TestNormalizeDPUSetApplyOnLabelChange(t *testing.T) {
	cases := []struct {
		name   string
		before []map[string]interface{}
		after  []map[string]interface{}
		// wantEqual is true when the normalized snapshots must compare identical.
		wantEqual bool
	}{
		{
			name:      "stored false dropped with a generation bump is excused",
			before:    []map[string]interface{}{dpuSetSnapshot(2, false, "100%")},
			after:     []map[string]interface{}{dpuSetSnapshot(3, nil, "100%")},
			wantEqual: true,
		},
		{
			name:      "stored false kept is identical without normalization",
			before:    []map[string]interface{}{dpuSetSnapshot(2, false, "100%")},
			after:     []map[string]interface{}{dpuSetSnapshot(2, false, "100%")},
			wantEqual: true,
		},
		{
			name:      "stored false kept with a generation bump is not excused",
			before:    []map[string]interface{}{dpuSetSnapshot(2, false, "100%")},
			after:     []map[string]interface{}{dpuSetSnapshot(3, false, "100%")},
			wantEqual: false,
		},
		{
			name:      "other spec change still fails even with the field dropped",
			before:    []map[string]interface{}{dpuSetSnapshot(2, false, "100%")},
			after:     []map[string]interface{}{dpuSetSnapshot(3, nil, "50%")},
			wantEqual: false,
		},
		{
			name:      "stored true dropped is not excused",
			before:    []map[string]interface{}{dpuSetSnapshot(2, true, "100%")},
			after:     []map[string]interface{}{dpuSetSnapshot(3, nil, "100%")},
			wantEqual: false,
		},
		{
			name:      "stored true changed to false is not excused",
			before:    []map[string]interface{}{dpuSetSnapshot(2, true, "100%")},
			after:     []map[string]interface{}{dpuSetSnapshot(3, false, "100%")},
			wantEqual: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			before := tc.before
			after := tc.after

			normalizeDPUSetApplyOnLabelChange(&before, &after)

			if tc.wantEqual {
				g.Expect(after).To(BeComparableTo(before))
			} else {
				g.Expect(after).NotTo(BeComparableTo(before))
			}
		})
	}
}
