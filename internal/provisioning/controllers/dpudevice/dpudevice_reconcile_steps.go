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

package dpudevice

import (
	"context"
	"errors"
	"fmt"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rfclient "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// reconcileState carries what the earlier steps of reconcile found to the later ones.
type reconcileState struct {
	// operatorConfig is the DPFOperatorConfig that loadOperatorConfig read.
	operatorConfig *operatorv1.DPFOperatorConfig
	// usesRedfish reports whether DPUs are installed through the DPU BMC's Redfish API.
	usesRedfish bool
	// skipHWProvisioning reports whether the device has the skip-hw-provisioning label.
	skipHWProvisioning bool
	// bmcCertAddressStale reports whether the BMC server certificate is still bound to a
	// previous BMC IP.
	bmcCertAddressStale bool
	// result is what reconcile returns when every step continues. The certificate steps set it
	// and merge their requeues into it.
	result ctrl.Result
}

// reconcileStep is one step of DPUDeviceReconciler.reconcile. When stop is true, or err is not
// nil, reconcile returns result and err and runs no later step. When a step continues, its
// result is ignored: a step that needs to influence the final result records it in state.
type reconcileStep func(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, state *reconcileState) (result ctrl.Result, stop bool, err error)

// reconcileSteps returns the steps of reconcile in the order they run.
func (r *DPUDeviceReconciler) reconcileSteps() []reconcileStep {
	return []reconcileStep{
		r.prepareDevice,
		r.attachDPUNode,
		r.loadOperatorConfig,
		r.syncSPIFFEEntry,
		r.applyInstallInterface,
		r.skipHWProvisioningIfLabeled,
		r.requireBMCIP,
		r.reconcileBMCAddress,
		r.checkCredentialModeSwitch,
		r.checkCredentialSecretUniqueness,
		r.ensureInitialized,
		r.ensureDiscovered,
		r.markReady,
		r.reconcileServerCertificate,
		r.reconcileCATrust,
		r.syncDynamicFields,
		r.reconcileUEFIPassword,
	}
}

// runReconcileSteps runs steps in order. It stops at the first step that asks to stop or returns
// an error, and returns that step's result and error with stopped set to true. When every step
// continues, stopped is false.
func runReconcileSteps(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, state *reconcileState, steps []reconcileStep) (ctrl.Result, bool, error) {
	for _, step := range steps {
		if result, stop, err := step(ctx, dpuDevice, state); stop || err != nil {
			return result, true, err
		}
	}
	return ctrl.Result{}, false, nil
}

// prepareDevice makes sure the device has a label map, and corrects a CMX device that was
// discovered before the hostless label existed. It always continues.
func (r *DPUDeviceReconciler) prepareDevice(_ context.Context, dpuDevice *provisioningv1.DPUDevice, _ *reconcileState) (ctrl.Result, bool, error) {
	if dpuDevice.Labels == nil {
		dpuDevice.Labels = make(map[string]string)
	}

	// Discovery does not run again once the device is Discovered, so a CMX
	// device found before the hostless label existed is corrected here, before
	// node attachment creates the synthetic DPUNode.
	backfillCMXDevice(dpuDevice)
	return ctrl.Result{}, false, nil
}

// attachDPUNode stops reconcile until the device is attached to a DPUNode. A hostless device is
// attached to its synthetic DPUNode, which is created when it is missing.
func (r *DPUDeviceReconciler) attachDPUNode(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, _ *reconcileState) (ctrl.Result, bool, error) {
	shouldContinue, result, err := r.checkDPUNodeAttachment(ctx, dpuDevice)
	if !shouldContinue {
		return result, true, err
	}
	return ctrl.Result{}, false, nil
}

// loadOperatorConfig reads the DPFOperatorConfig for the later steps.
func (r *DPUDeviceReconciler) loadOperatorConfig(ctx context.Context, _ *provisioningv1.DPUDevice, state *reconcileState) (ctrl.Result, bool, error) {
	dpfOperatorConfig, err := utils.GetDPFOperatorConfig(ctx, r.Client)
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to get operator config")
		return ctrl.Result{}, true, err
	}
	state.operatorConfig = dpfOperatorConfig
	return ctrl.Result{}, false, nil
}

// syncSPIFFEEntry reconciles the per-DPU SPIRE ClusterStaticEntry for SPIFFE-mode DPUs. It is a
// no-op for other DPUs.
func (r *DPUDeviceReconciler) syncSPIFFEEntry(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, state *reconcileState) (ctrl.Result, bool, error) {
	if err := r.reconcileSPIFFEEntry(ctx, dpuDevice, state.operatorConfig); err != nil {
		log.FromContext(ctx).Error(err, "Failed to reconcile SPIFFE ClusterStaticEntry")
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{}, false, nil
}

// applyInstallInterface records whether the device is installed through Redfish, copies the BMC
// address from spec to status, and finishes reconcile for a device whose install interface is
// not Redfish.
func (r *DPUDeviceReconciler) applyInstallInterface(_ context.Context, dpuDevice *provisioningv1.DPUDevice, state *reconcileState) (ctrl.Result, bool, error) {
	// For the GNOI case, skip reconciliation for now.
	dpuInstallInterface := state.operatorConfig.Spec.ProvisioningController.InstallInterface

	//nolint:staticcheck // SA1019: InstallViaGNOI is deprecated but still supported for backward compatibility
	state.usesRedfish = dpuInstallInterface != nil && dpuInstallInterface.InstallViaHostAgent == nil && dpuInstallInterface.InstallViaGNOI == nil
	state.skipHWProvisioning = dpuDevice.Labels[provisioningv1.DPUDeviceLabelSkipHWProvisioning] == labelValueTrue

	// copy spec IP/Port to status but keep certificate lifecycle off devices that skipHWProvisioning
	syncObservedBMCAddress(dpuDevice, state.usesRedfish && !state.skipHWProvisioning)

	// Nothing tells DPF the serial number of a device it does not discover over Redfish, so the
	// device is not Discovered until spec.serialNumber is set.
	if (!state.usesRedfish || state.skipHWProvisioning) && dpuDevice.ResolvedSerialNumber() == "" {
		conditions.AddFalse(dpuDevice, provisioningv1.ConditionDpuDeviceDiscovered,
			conditions.ReasonPending,
			conditions.ConditionMessage("spec.serialNumber is required: this device is not discovered over Redfish"))
		return ctrl.Result{}, true, nil
	}

	if !state.usesRedfish {
		reconcileNonRedfish(dpuDevice)
		return ctrl.Result{}, true, nil
	}
	return ctrl.Result{}, false, nil
}

// skipHWProvisioningIfLabeled finishes reconcile for a device with the skip-hw-provisioning
// label: it is marked initialized, discovered and ready without contacting its BMC.
func (r *DPUDeviceReconciler) skipHWProvisioningIfLabeled(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, state *reconcileState) (ctrl.Result, bool, error) {
	if !state.skipHWProvisioning {
		return ctrl.Result{}, false, nil
	}
	// until redfish support is implemented, skip hardware provisioning
	log.FromContext(ctx).Info("skip-hw-provisioning label set - skipping DPUDevice initialization and discovery")
	conditions.AddTrue(dpuDevice, provisioningv1.ConditionDpuDeviceInitialized)
	conditions.AddTrue(dpuDevice, provisioningv1.ConditionDpuDeviceDiscovered)
	conditions.AddTrue(dpuDevice, provisioningv1.ConditionDpuDeviceReady)
	setUEFIPasswordSkipped(dpuDevice, "the device has the skip-hw-provisioning label")
	setDPUDeviceLabels(dpuDevice)
	return ctrl.Result{}, true, nil
}

// requireBMCIP stops reconcile with an error when the device has no BMC IP in status.
func (r *DPUDeviceReconciler) requireBMCIP(_ context.Context, dpuDevice *provisioningv1.DPUDevice, _ *reconcileState) (ctrl.Result, bool, error) {
	if dpuDevice.Status.BMCIP != nil {
		return ctrl.Result{}, false, nil
	}

	err := fmt.Errorf("BMCIP for DPUDevice %s is required but not set", dpuDevice.Name)
	conditions.AddFalse(dpuDevice, provisioningv1.ConditionDpuDeviceReady,
		conditions.ReasonError,
		conditions.ConditionMessage(err.Error()))
	return ctrl.Result{}, true, err
}

// reconcileBMCAddress handles a BMC IP change: it verifies the BMC at the new address, and
// records whether the BMC server certificate is still bound to the previous one.
func (r *DPUDeviceReconciler) reconcileBMCAddress(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, state *reconcileState) (ctrl.Result, bool, error) {
	bmcCertAddressStale, err := r.reconcileBMCIPChange(ctx, dpuDevice)
	if err != nil {
		return ctrl.Result{}, true, err
	}
	state.bmcCertAddressStale = bmcCertAddressStale
	return ctrl.Result{}, false, nil
}

// checkCredentialModeSwitch stops reconcile when the spec switches the device from per-device to
// shared BMC credentials, which is not allowed.
func (r *DPUDeviceReconciler) checkCredentialModeSwitch(_ context.Context, dpuDevice *provisioningv1.DPUDevice, _ *reconcileState) (ctrl.Result, bool, error) {
	if r.isModeSwitchAllowed(dpuDevice) {
		return ctrl.Result{}, false, nil
	}

	conditions.AddFalse(dpuDevice, provisioningv1.ConditionBMCCredentialsReady,
		conditions.ConditionReason(provisioningv1.ReasonModeSwitchNotAllowed),
		conditions.ConditionMessage("Switching from per-device to shared credentials is not allowed. Delete and recreate the DPUDevice to use shared mode."))
	return ctrl.Result{}, true, nil
}

// checkCredentialSecretUniqueness stops reconcile when another DPUDevice already uses this
// device's per-device BMC credential Secret (see checkBMCCredentialSecretUniqueness).
func (r *DPUDeviceReconciler) checkCredentialSecretUniqueness(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, _ *reconcileState) (ctrl.Result, bool, error) {
	return r.checkBMCCredentialSecretUniqueness(ctx, dpuDevice)
}

// ensureInitialized initializes the device through its BMC once, and afterwards keeps its BMC
// credentials current (see ensureDPUDeviceInitialized).
func (r *DPUDeviceReconciler) ensureInitialized(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, state *reconcileState) (ctrl.Result, bool, error) {
	return r.ensureDPUDeviceInitialized(ctx, dpuDevice, state.bmcCertAddressStale, state.operatorConfig)
}

// ensureDiscovered discovers the device through its BMC until it is Discovered. While the BMC
// has not published the DPU chassis yet, or another DPUDevice holds its serial number, it polls
// at a fixed interval.
func (r *DPUDeviceReconciler) ensureDiscovered(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, _ *reconcileState) (ctrl.Result, bool, error) {
	if meta.IsStatusConditionTrue(dpuDevice.Status.Conditions, string(provisioningv1.ConditionDpuDeviceDiscovered)) {
		return ctrl.Result{}, false, nil
	}

	err := r.discoverDPUDevice(ctx, dpuDevice)
	if err == nil {
		return ctrl.Result{}, false, nil
	}
	var serialNumberInUse *serialNumberInUseError
	if errors.Is(err, errChassisNotPublished) || errors.As(err, &serialNumberInUse) {
		// Poll at a fixed interval rather than returning the error, whose workqueue
		// backoff would keep growing while the BMC finishes publishing the DPU.
		conditions.AddFalse(dpuDevice, provisioningv1.ConditionDpuDeviceDiscovered,
			conditions.ReasonPending,
			conditions.ConditionMessage(err.Error()))
		return ctrl.Result{RequeueAfter: discoveryRetryInterval}, true, nil
	}
	log.FromContext(ctx).Error(err, "Failed to discover DPUDevice")
	conditions.AddFalse(dpuDevice, provisioningv1.ConditionDpuDeviceDiscovered,
		conditions.ReasonError,
		conditions.ConditionMessage(err.Error()))
	return ctrl.Result{}, true, err
}

// markReady sets Ready to True once the device is initialized and discovered. A later step can
// set it back to False.
func (r *DPUDeviceReconciler) markReady(_ context.Context, dpuDevice *provisioningv1.DPUDevice, _ *reconcileState) (ctrl.Result, bool, error) {
	conditions.AddTrue(dpuDevice, provisioningv1.ConditionDpuDeviceReady)
	return ctrl.Result{}, false, nil
}

// reconcileServerCertificate rotates the BMC mTLS server certificate before it expires, or on a
// manual request, and records the rotation's result as the result of reconcile. While the
// rotation is in progress or has failed, it stops reconcile with that result; a device whose
// certificate is still bound to a previous BMC IP is then not Ready.
func (r *DPUDeviceReconciler) reconcileServerCertificate(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, state *reconcileState) (ctrl.Result, bool, error) {
	// Rotate the BMC mTLS server certificate before it expires (time-based) or on manual request.
	result, err := r.reconcileServerCertRotation(ctx, dpuDevice, bmcServerCertRenewBefore(state.operatorConfig))
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to reconcile BMC server certificate rotation")
		return result, true, err
	}
	state.result = result

	// Skip the success log when the server-certificate rotation is still in progress or has failed
	// (without a returned error, e.g. a backoff requeue).
	if cond := conditions.Get(dpuDevice, provisioningv1.ConditionDpuDeviceBMCServerCertificateReady); cond != nil && cond.Status != metav1.ConditionTrue {
		// BMC IP change makes the configured endpoint unusable so DPUDevice is not ready anymore.
		if state.bmcCertAddressStale {
			conditions.AddFalse(dpuDevice, provisioningv1.ConditionDpuDeviceReady,
				conditions.ConditionReason(cond.Reason),
				conditions.ConditionMessage(cond.Message))
		}
		return result, true, nil
	}
	return ctrl.Result{}, false, nil
}

// reconcileCATrust syncs the BMC truststore with the CA trust bundle, and merges its requeue
// into the result of reconcile.
func (r *DPUDeviceReconciler) reconcileCATrust(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, state *reconcileState) (ctrl.Result, bool, error) {
	caResult, err := r.reconcileCATrustBundle(ctx, dpuDevice)
	if err != nil {
		return caResult, true, err
	}
	state.result = soonestRequeue(state.result, caResult)
	return ctrl.Result{}, false, nil
}

// reconcileUEFIPassword stages the uefiPassword of the device's BMC credential Secret through the
// BMC, and records when a reboot applied it (see syncUEFIPassword). DPF sets the UEFI password only in
// a zero-trust deployment, by the same rule as the bf.cfg filter of the DPU controller. It runs last,
// after syncDynamicFields verified the BMC connection in this reconcile. It never stops
// reconcile: its outcome goes to the UEFIPasswordReady condition, and its requeue is merged into the
// result of reconcile.
func (r *DPUDeviceReconciler) reconcileUEFIPassword(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, state *reconcileState) (ctrl.Result, bool, error) {
	if !zeroTrustDeployment(state.operatorConfig) {
		setUEFIPasswordSkipped(dpuDevice, "DPF sets the UEFI password only in a zero-trust deployment")
		return ctrl.Result{}, false, nil
	}
	state.result = soonestRequeue(state.result, r.syncUEFIPassword(ctx, dpuDevice))
	return ctrl.Result{}, false, nil
}

// zeroTrustDeployment reports whether the DPFOperatorConfig sets up a zero-trust deployment, with the
// rule the DPU controller uses (DPUOptions.ZeroTrustProvisioningFlow). Reconcile reaches the UEFI
// password step only for a device installed through Redfish, which is what a configuration without
// deploymentMode falls back to.
func zeroTrustDeployment(operatorConfig *operatorv1.DPFOperatorConfig) bool {
	return dutil.DPUOptions{
		DeploymentMode:      string(operatorConfig.Spec.DeploymentMode),
		DPUInstallInterface: string(provisioningv1.InstallViaRedFish),
	}.ZeroTrustProvisioningFlow()
}

// syncDynamicFields refreshes the device fields that are read from the BMC on every reconcile.
// It runs after the certificate steps, so that a BMC that is only reachable after certificate
// recovery is not blocked by it, and before the UEFI password step, so that a certificate DPF does
// not trust is found and recovered before a UEFI password change is sent. A failure always stops
// reconcile (see handleDynamicFieldsError).
func (r *DPUDeviceReconciler) syncDynamicFields(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, state *reconcileState) (ctrl.Result, bool, error) {
	err := r.reconcileDynamicFields(ctx, dpuDevice)
	if err == nil {
		return ctrl.Result{}, false, nil
	}
	result, err := r.handleDynamicFieldsError(ctx, dpuDevice, state.result, err)
	return result, true, err
}

// handleDynamicFieldsError routes a reconcileDynamicFields failure. A certificate trust failure
// goes to the handler that owns its recovery, and its result and error are returned. Any other
// error is returned with result, the result the earlier steps recorded.
func (r *DPUDeviceReconciler) handleDynamicFieldsError(ctx context.Context, dpuDevice *provisioningv1.DPUDevice, result ctrl.Result, err error) (ctrl.Result, error) {
	// This is the only steady-state path that opens a verified mTLS connection, so a certificate
	// trust failure surfaces here rather than in reconcileServerCertRotation, which short-circuits
	// without contacting the BMC while the recorded expiry is outside the renew window. Route it
	// to the handlers that own recovery; returning a bare error would leave
	// BMCServerCertificateReady reporting True while verified mTLS is broken.
	if rfclient.IsBMCServerCertUntrusted(err) {
		if dpuDevice.Status.BMCServerCertificate == nil {
			dpuDevice.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{}
		}
		return r.recoverServerCert(ctx, dpuDevice, dpuDevice.Status.BMCServerCertificate, err)
	}
	if rfclient.IsRedfishClientCertStale(err) {
		return r.recoverRedfishClientCert(ctx, dpuDevice, err)
	}
	log.FromContext(ctx).Error(err, "Failed to reconcile dynamic fields")
	return result, err
}
