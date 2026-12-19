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

package util

import (
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
)

// maxConditionMessageLen bounds agent condition Message fields (e.g. mlxfwreset JSON).
const maxConditionMessageLen = 8192

// TruncateConditionMessage trims msg to maxConditionMessageLen, appending "…" when truncated.
func TruncateConditionMessage(msg string) string {
	msg = strings.TrimSpace(msg)
	if len(msg) <= maxConditionMessageLen {
		return msg
	}
	return msg[:maxConditionMessageLen-1] + "…"
}

// IsBlueField4 reports whether dpu is a BlueField-4 DPU.
func IsBlueField4(dpu *provisioningv1.DPU) bool {
	return dpu != nil && dpu.Status.DPUType == provisioningv1.DPUTypeBlueField4
}

// IsCMX reports whether dpuType is BlueField4CMX.
func IsCMX(dpuType string) bool {
	return provisioningv1.DPUType(dpuType) == provisioningv1.DPUTypeBlueField4CMX
}
