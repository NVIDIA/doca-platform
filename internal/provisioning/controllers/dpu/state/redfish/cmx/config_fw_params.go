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

package cmx

import (
	"context"
	"fmt"
	"net/http"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rc "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const labelValueTrue = "true"

// ConfigFWParameters runs the ConfigFWParameters phase for BlueField4CMX DPUs.
func ConfigFWParameters(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)
	state := dpu.Status.DeepCopy()

	if !dpu.DeletionTimestamp.IsZero() {
		state.Phase = provisioningv1.DPUDeleting
		return *state, nil
	}

	device := &provisioningv1.DPUDevice{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUDeviceName}, device); err != nil {
		cutil.SetDPUCondition(state,
			cutil.NewCondition(
				provisioningv1.DPUCondFWConfigured.String(),
				err,
				"FailedToGetDPUDevice",
				err.Error()))

		return *state, err
	}

	if device.Labels[provisioningv1.DPUDeviceLabelSkipHWProvisioning] == labelValueTrue {
		logger.Info("skip-hw-provisioning label set - skipping firmware configuration")
		state.Phase = provisioningv1.DPUPrepareBFB
		cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondFWConfigured, "", ""))
		return *state, nil
	}

	if cutil.PreInstallAgentReported(dpu) && !cutil.PreInstallNVConfigReported(dpu) {
		if err := cutil.EnsureDPUAgentRole(ctx, ctrlCtx.Client, dpu, device, ctrlCtx.Options.CATrustBundleConfigMapName); err != nil {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToEnsureAgentRBAC", err.Error()))
			return *state, err
		}
		logger.V(2).Info("reprovision: waiting for agent preInstall NVConfigApplied before Config FW Parameters (Redfish)")
		return *state, nil
	}

	readCtx, cancelRead := rc.ReadContext(ctx)
	defer cancelRead()
	client, err := ctrlCtx.RedfishProvider().AcquireForDevice(readCtx, dpu.Namespace, device)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToCreateClient", err.Error()))
		return *state, err
	}

	return configureHostPrivilege(ctx, client, state)
}

// configureHostPrivilege sets the BlueField4CMX host privilege mode to Restricted with one
// PATCH and advances to Update Firmware once the BMC answers HTTP 200. It does not verify the mode
// with a read-back or retry the PATCH.
func configureHostPrivilege(ctx context.Context, client *rc.Client, state *provisioningv1.DPUStatus) (provisioningv1.DPUStatus, error) {
	logger := log.FromContext(ctx)

	resp, _, err := client.SetHostPrivilegeRestricted(ctx)
	if err != nil {
		err = fmt.Errorf("failed to set host privilege to restricted: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToSetHostPrivilege", err.Error()))
		return *state, err
	}
	if resp.StatusCode() != http.StatusOK {
		err = fmt.Errorf("status code: %d is not OK", resp.StatusCode())
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondFWConfigured.String(), err, "FailedToSetHostPrivilege", err.Error()))
		return *state, err
	}
	logger.Info("successfully set host privilege to restricted via BMC")

	state.Phase = provisioningv1.DPUUpdateFirmware
	cutil.SetDPUCondition(state, cutil.DPUCondition(provisioningv1.DPUCondFWConfigured, "", ""))
	return *state, nil
}
