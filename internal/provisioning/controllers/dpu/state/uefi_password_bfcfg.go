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

package state

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rfclient "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/utils/ptr"
)

// ReasonUEFIPasswordBFCfgKeysRemoved is the reason of the Warning Event recorded on a DPU when DPF
// leaves the UEFI password keys of its DPUFlavor out of the bf.cfg.
const ReasonUEFIPasswordBFCfgKeysRemoved = "UEFIPasswordBFCfgKeysRemoved"

// uefiPasswordBFCfgKeys are the bf.cfg keys with which a BFB install sets or clears the DPU UEFI
// password.
var uefiPasswordBFCfgKeys = []string{"UEFI_PASSWORD", "NEW_UEFI_PASSWORD", "CTL_DELETE_UEFI_PASSWORD"}

// uefiPasswordBFCfgKeyPattern finds the UEFI password keys as whole words. bf.cfg is a shell script, so a
// parameter can set a key in many forms ("KEY=value", "export KEY=value", "readonly KEY=value", several
// statements or lines). Matching the whole word finds every one of them, and leaves other keys, such as
// UPDATE_ATF_UEFI or UEFI_PASSWORD_HINT, alone.
var uefiPasswordBFCfgKeyPattern = regexp.MustCompile(`\b(` + strings.Join(uefiPasswordBFCfgKeys, "|") + `)\b`)

// flavorForUEFIPassword returns the DPUFlavor to build the BF3 bf.cfg from. When DPF manages the
// DPU UEFI password, it returns a copy of flavor without the UEFI password keys, so that the BFB
// install cannot change the UEFI password behind DPF's back, and records a Warning Event on the
// DPU that names the keys, never their values. Otherwise it returns flavor as it is.
func flavorForUEFIPassword(ctx context.Context, ctrlCtx *dutil.ControllerContext, dpu *provisioningv1.DPU, dpuDevice *provisioningv1.DPUDevice, flavor *provisioningv1.DPUFlavor) (*provisioningv1.DPUFlavor, error) {
	removed := uefiPasswordBFCfgKeysOf(flavor.Spec.BFCfgParameters)
	if len(removed) == 0 {
		return flavor, nil
	}
	managed, err := dpfManagesUEFIPassword(ctx, ctrlCtx, dpuDevice)
	if err != nil || !managed {
		return flavor, err
	}
	filtered := flavor.DeepCopy()
	filtered.Spec.BFCfgParameters = slices.DeleteFunc(filtered.Spec.BFCfgParameters, isUEFIPasswordBFCfgParameter)
	if ctrlCtx.Recorder != nil {
		ctrlCtx.Recorder.Eventf(dpu, corev1.EventTypeWarning, ReasonUEFIPasswordBFCfgKeysRemoved,
			"Left %s of DPUFlavor %s out of the bf.cfg: DPF sets the DPU UEFI password from the uefiPassword key of the BMC credential Secret",
			strings.Join(removed, ", "), flavor.Name)
	}
	return filtered, nil
}

// dpfManagesUEFIPassword reports whether DPF sets the UEFI password of the device, so that the BFB
// install must leave it alone. The deployment must be zero-trust (see
// DPUOptions.ZeroTrustProvisioningFlow), as the DPUDevice controller also checks, and the device must
// not be a BlueField-4 CMX, whose UEFI password DPF does not set. Then DPF manages the UEFI password
// when it holds it or a change to it waits for a reboot, or when the BMC credential Secret in use
// (status) or the one a rotation moves to (spec) has a uefiPassword, so that a rotation in flight
// counts too.
//
// The Secrets are read from the API server, not the cache, so that a Secret created or changed a
// moment ago counts. A Secret the device names that does not exist is an error, so that the BFB is
// prepared only once DPF can tell; a device that names none uses bmc-shared-password, and without it
// DPF cannot manage the UEFI password.
func dpfManagesUEFIPassword(ctx context.Context, ctrlCtx *dutil.ControllerContext, dpuDevice *provisioningv1.DPUDevice) (bool, error) {
	if !ctrlCtx.Options.ZeroTrustProvisioningFlow() ||
		dpuDevice.Status.DPUType == provisioningv1.DPUTypeBlueField4CMX {
		return false, nil
	}
	if ptr.Deref(dpuDevice.Status.UEFIPasswordSecretName, "") != "" ||
		ptr.Deref(dpuDevice.Status.UEFIPasswordStagedSecretName, "") != "" {
		return true, nil
	}
	var secretNames []string
	for _, name := range []string{
		ptr.Deref(dpuDevice.Status.BMCCredentialSecretName, ""),
		ptr.Deref(dpuDevice.Spec.BMCCredentialSecretName, ""),
	} {
		if name != "" && !slices.Contains(secretNames, name) {
			secretNames = append(secretNames, name)
		}
	}
	named := len(secretNames) > 0
	if !named {
		secretNames = []string{rfclient.BMCPasswordSecret}
	}
	for _, secretName := range secretNames {
		uefiPassword, err := rfclient.UEFIPasswordOf(ctx, dpuDevice.Namespace, secretName, ctrlCtx.UncachedReader())
		switch {
		case apierrors.IsNotFound(err) && !named:
			return false, nil
		case err != nil:
			return false, fmt.Errorf("failed to read BMC credential Secret %s: %w", secretName, err)
		case uefiPassword != "":
			return true, nil
		}
	}
	return false, nil
}

// uefiPasswordBFCfgKeysOf returns the UEFI password keys that params name, each once, in order.
func uefiPasswordBFCfgKeysOf(params []string) []string {
	var keys []string
	for _, param := range params {
		for _, key := range uefiPasswordBFCfgKeyPattern.FindAllString(param, -1) {
			if !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	return keys
}

// isUEFIPasswordBFCfgParameter reports whether a bf.cfg parameter names a UEFI password key, in any
// form. Such a parameter is left out as a whole.
func isUEFIPasswordBFCfgParameter(param string) bool {
	return uefiPasswordBFCfgKeyPattern.MatchString(param)
}
