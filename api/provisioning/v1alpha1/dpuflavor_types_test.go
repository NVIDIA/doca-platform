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

package v1alpha1

import (
	"testing"

	. "github.com/onsi/gomega"
)

// TestFirstEWNicConfiguration checks that FirstEWNicConfiguration prefers the
// role="ew" entry in NicConfigurations and falls back to EWNicConfigurations.
func TestFirstEWNicConfiguration(t *testing.T) {
	t.Run("nil spec returns nil", func(t *testing.T) {
		g := NewWithT(t)
		var spec *DPUFlavorSpec
		g.Expect(spec.FirstEWNicConfiguration()).To(BeNil())
	})

	t.Run("prefers role=ew in NicConfigurations", func(t *testing.T) {
		g := NewWithT(t)
		spec := &DPUFlavorSpec{
			NicConfigurations: []NicConfiguration{
				{
					Selector: NicSelector{
						Role: NicRoleEW,
					},
					NumVfs:   4,
					LinkType: LinkTypeEthernet,
				},
			},
		}
		got := spec.FirstEWNicConfiguration()
		g.Expect(got).NotTo(BeNil())
		g.Expect(got.NumVfs).To(Equal(4))
	})

	t.Run("falls back to deprecated EWNicConfigurations", func(t *testing.T) {
		g := NewWithT(t)
		spec := &DPUFlavorSpec{
			EWNicConfigurations: []NicConfiguration{
				{
					NumVfs:   1,
					LinkType: LinkTypeEthernet,
				},
			},
		}
		got := spec.FirstEWNicConfiguration()
		g.Expect(got).NotTo(BeNil())
		g.Expect(got.NumVfs).To(Equal(1))
	})
}

// TestDMSBlueprintSpecIsZero checks zero-value detection on DMSBlueprintSpec,
// including an empty non-nil Parameters map.
func TestDMSBlueprintSpecIsZero(t *testing.T) {
	g := NewWithT(t)
	g.Expect((DMSBlueprintSpec{}).IsZero()).To(BeTrue())
	g.Expect((DMSBlueprintSpec{
		Parameters: map[string]string{},
	}).IsZero()).To(BeTrue())
	g.Expect((DMSBlueprintSpec{
		Profile: "ra22-SPX_Multiplane",
	}).IsZero()).To(BeFalse())
	g.Expect((DMSBlueprintSpec{
		Parameters: map[string]string{
			"planes": "2",
		},
	}).IsZero()).To(BeFalse())
}
