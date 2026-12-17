/*
Copyright 2024 NVIDIA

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

package controllers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	pb "github.com/nvidia/doca-platform/api/grpc/nvidia/storage/plugins/v1"
	snapstoragev1 "github.com/nvidia/doca-platform/api/storage/v1alpha1"
	rpcClient "github.com/nvidia/doca-platform/internal/storage/snap/node-driver/snap-rpc"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

//go:generate mockgen -copyright_file ../../../../hack/boilerplate.go.txt -package mock -destination mock/Plugin.go github.com/nvidia/doca-platform/api/grpc/nvidia/storage/plugins/v1 IdentityServiceClient,StoragePluginServiceClient
//go:generate mockgen -copyright_file ../../../../hack/boilerplate.go.txt -package mock -destination mock/SNAPClient.go github.com/nvidia/doca-platform/internal/storage/snap/node-driver/snap-rpc Client

const basePath = "/var/lib/nvidia/storage/snap/providers"
const timeout = 60 * time.Second

// VolumeAttachmentReconciler reconciles a VolumeAttachment object
type VolumeAttachmentReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	NodeName string

	createSNAPClientFunc func(snapProvider string) (rpcClient.Client, error)
	dialPluginClientFunc func(ctx context.Context, pluginName string) (pb.StoragePluginServiceClient, pb.IdentityServiceClient, func(), error)
}

const dpuFinalizer = "storage.nvidia.com/dpu-attachment-protection"

//+kubebuilder:rbac:groups=storage.nvidia.com,resources=volumeattachments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=storage.nvidia.com,resources=volumeattachments/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=storage.nvidia.com,resources=volumeattachments/finalizers,verbs=update

func (r *VolumeAttachmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	klog.InfoS("Starting Reconciliation for VolumeAttachment CR", "volumeAttachment", req.NamespacedName)

	// Fetch the VolumeAttachment instance
	volumeAttachment := &snapstoragev1.VolumeAttachment{}
	if err := r.Get(ctx, req.NamespacedName, volumeAttachment); err != nil {
		if apierrors.IsNotFound(err) {
			// CR not found, could have been deleted after reconcile request
			klog.InfoS("VolumeAttachment resource not found. It may have been deleted.")
			return ctrl.Result{}, nil
		}
		klog.ErrorS(err, "Failed to retrieve VolumeAttachment")
		return ctrl.Result{}, err
	}

	if volumeAttachment.Spec.NodeName != r.NodeName {
		return ctrl.Result{}, nil
	}

	// Log details about the fetched CR
	klog.InfoS("Fetched VolumeAttachment CR",
		"Namespace", volumeAttachment.Namespace,
		"Name", volumeAttachment.Name,
		"NodeName", volumeAttachment.Spec.NodeName,
		"VolumeRef", volumeAttachment.Spec.Source.VolumeRef,
		"StorageAttached", volumeAttachment.Status.StorageAttached,
	)

	// Check if marked for deletion
	if volumeAttachment.ObjectMeta.DeletionTimestamp != nil {
		if err := r.handleDetachment(ctx, volumeAttachment); err != nil {
			klog.ErrorS(err, "Failed to handle detachment")
			return ctrl.Result{}, err
		}
		if err := r.removeFinalizer(ctx, volumeAttachment); err != nil {
			klog.ErrorS(err, "Failed to remove finalizer")
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if err := r.migrateLegacyStatus(ctx, volumeAttachment); err != nil {
		klog.ErrorS(err, "Failed to sync the deprecated status fields with pciDevices")
		return ctrl.Result{}, err
	}

	// Wait until storageAttached is set to true before proceeding
	if !volumeAttachment.Status.StorageAttached {
		klog.InfoS("storageAttached is not true yet")
		return ctrl.Result{}, nil
	}

	// Add finalizer if not already added
	if !controllerutil.ContainsFinalizer(volumeAttachment, dpuFinalizer) {
		klog.InfoS("Adding finalizer",
			"Finalizer", dpuFinalizer,
			"VolumeAttachment", volumeAttachment.Name)
		controllerutil.AddFinalizer(volumeAttachment, dpuFinalizer)
		if err := r.Update(ctx, volumeAttachment); err != nil {
			klog.ErrorS(err, "Failed to add finalizer")
			return ctrl.Result{}, err
		}
	}

	// Handle attachment
	return r.handleAttachment(ctx, volumeAttachment)
}

// handleAttachment handles the attachment workflow
func (r *VolumeAttachmentReconciler) handleAttachment(ctx context.Context, volumeAttachment *snapstoragev1.VolumeAttachment) (ctrl.Result, error) {
	klog.InfoS("Handling attachment for VolumeAttachment", "Name", volumeAttachment.Name)

	// Fetch the referenced Volume
	if volumeAttachment.Spec.Source.VolumeRef.Name == "" {
		klog.InfoS("No VolumeRef specified in VolumeAttachment, skipping Volume lookup")
		return ctrl.Result{}, nil
	}

	volumeKey := client.ObjectKey{
		Namespace: volumeAttachment.Spec.Source.VolumeRef.Namespace,
		Name:      volumeAttachment.Spec.Source.VolumeRef.Name,
	}

	volume := &snapstoragev1.Volume{}
	if err := r.Get(ctx, volumeKey, volume); err != nil {
		if apierrors.IsNotFound(err) {
			klog.ErrorS(err, "Referenced Volume not found", "Volume", volumeKey)
			return ctrl.Result{}, nil
		}
		klog.ErrorS(err, "Failed to retrieve Volume", "Volume", volumeKey)
		return ctrl.Result{}, err
	}

	klog.InfoS("Fetched referenced Volume CR",
		"Namespace", volume.Namespace,
		"Name", volume.Name,
		"StorageVendorName", volume.Spec.VolumeSpecDPU.StorageVendorName,
		"StorageVendorPluginName", volume.Spec.VolumeSpecDPU.StorageVendorPluginName,
		"Status", volume.Status,
	)

	client, identityClient, cleanup, err := r.dialPluginClient(ctx, volume.Spec.VolumeSpecDPU.StorageVendorPluginName)
	if err != nil {
		return ctrl.Result{}, err
	}
	defer cleanup()

	if recordedDeviceName := volumeAttachment.Status.DPU.PrimaryPCIDevice().DeviceName; volumeAttachment.Status.DPU.Attached && recordedDeviceName != "" {
		return r.verifyRecordedDevice(ctx, client, volumeAttachment, volume, recordedDeviceName)
	}

	if err := validateVolumePlugin(ctx, volume.Spec.Request.VolumeMode, client, identityClient); err != nil {
		klog.ErrorS(err, "validateVolumePlugin failed")
		return ctrl.Result{}, err
	}

	snapProvResp, err := client.GetSNAPProvider(ctx, &pb.GetSNAPProviderRequest{})
	if err != nil {
		r.logGRPCError("GetSNAPProvider", err)
	} else {
		klog.InfoS("GetSNAPProvider success", "ProviderName", snapProvResp.GetProviderName())
	}

	// in the current implementation, snap-host-controller is responsible for merging storageParameters and storagePolicyParameters.
	// values in Volume CR Spec.StorageParameters already contain the merged values from DPUVolume and DPUStoragePolicy.
	storageParameters := maps.Clone(volume.Spec.StorageParameters)

	// pciControllers is immutable, so an attachment it rejects cannot recover by
	// retrying; the message is reported once and nothing is created.
	if err := validatePCIControllers(volumeAttachment.Spec.PCIControllers, volume.Spec.Request.VolumeMode, storageParameters); err != nil {
		klog.ErrorS(err, "Invalid pciControllers", "VolumeAttachment", volumeAttachment.Name)
		volumeAttachment.Status.Message = err.Error()
		if updateErr := r.updateVolumeAttachment(ctx, volumeAttachment); updateErr != nil {
			klog.ErrorS(updateErr, "Failed to update VolumeAttachment status with error message")
			return ctrl.Result{}, updateErr
		}
		return ctrl.Result{}, nil
	}

	deviceName, err := r.callCreateDeviceAPI(ctx, client, volumeAttachment, volume, storageParameters)
	if err != nil {
		klog.ErrorS(err, "Failed to create device via gRPC API")
		volumeAttachment.Status.Message = err.Error()
		if updateErr := r.updateVolumeAttachment(ctx, volumeAttachment); updateErr != nil {
			klog.ErrorS(updateErr, "Failed to update VolumeAttachment status with error message")
			return ctrl.Result{}, updateErr
		}
		return ctrl.Result{}, err
	}

	shared, err := r.rejectSharedDevice(ctx, volumeAttachment, deviceName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if shared {
		return ctrl.Result{RequeueAfter: time.Second * 10}, nil
	}

	// The expose calls read the device name from the status entry.
	device := volumeAttachment.Status.DPU.PrimaryPCIDevice()
	device.DeviceName = deviceName
	volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{device}
	volumeMode := volume.Spec.Request.VolumeMode
	if volumeMode == nil {
		return ctrl.Result{}, fmt.Errorf("volume mode is nil")
	}

	var pciAddr string
	var nsID int
	var uuid string
	var funcVUID string
	var pciController int32
	var fsTag string

	bdevAttrs, fsdevAttrs := device.BdevAttrs, device.FSdevAttrs

	// Update status with error message even on failure to provide visibility
	// into what went wrong during the expose process so we can know what needs
	// to be created again and what doesn't.
	switch *volumeMode {
	case corev1.PersistentVolumeBlock:
		if isKVBlockType(storageParameters) {
			nsID, pciAddr, uuid, funcVUID, pciController, err = r.exposeMemosDeviceOnSNAP(snapProvResp.GetProviderName(), volumeAttachment, storageParameters)
		} else {
			nsID, pciAddr, uuid, funcVUID, pciController, err = r.exposeBlockDeviceOnSNAP(snapProvResp.GetProviderName(), volumeAttachment, storageParameters)
		}
		if nsID > 0 {
			bdevAttrs.NVMeNsID = int64(nsID)
		}
		if uuid != "" {
			bdevAttrs.NVMeUUID = uuid
		}
	case corev1.PersistentVolumeFilesystem:
		fsTag, pciAddr, funcVUID, err = r.exposeFSDeviceOnSNAP(snapProvResp.GetProviderName(), volumeAttachment, storageParameters)
		if fsTag != "" {
			fsdevAttrs = snapstoragev1.FSdevAttrs{FilesystemTag: fsTag}
		}
	default:
		return ctrl.Result{}, fmt.Errorf("unsupported volume mode: %v", *volumeMode)
	}

	// The volume is exposed on a single function. A failed attempt may report
	// only part of it, so what it leaves empty keeps the recorded value.
	if pciAddr != "" {
		device.PCIDeviceAddress = pciAddr
	}
	if funcVUID != "" {
		device.FuncVUID = funcVUID
	}
	if pciController > 0 {
		device.PCIController = ptr.To(pciController)
	}
	volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{
		withVolumeFields(device, volumeAttachment.Spec, bdevAttrs, fsdevAttrs),
	}

	if pciAddr == "" && err == nil {
		err = fmt.Errorf("failed to get PCI device address")
	}

	if err != nil {
		return r.reportExposeError(ctx, volumeAttachment, err)
	}

	volumeAttachment.Status.DPU.Attached = true
	volumeAttachment.Status.Message = "" // Clear any error message when attachment is successful

	if *volumeMode == corev1.PersistentVolumeBlock {
		klog.InfoS("VolumeAttachment DPU attributes updated",
			"DeviceName", deviceName,
			"PCIDeviceAddress", pciAddr,
			"FuncVUID", funcVUID,
			"BdevAttrs.NsID", nsID,
			"BdevAttrs.UUID", uuid,
			"BlockType", blockType(storageParameters),
		)
	} else {
		klog.InfoS("VolumeAttachment DPU attributes updated",
			"DeviceName", deviceName,
			"PCIDeviceAddress", pciAddr,
			"FuncVUID", funcVUID,
			"FSdevAttrs", fsTag,
		)
	}

	if err := r.updateVolumeAttachment(ctx, volumeAttachment); err != nil {
		klog.ErrorS(err, "Failed to update VolumeAttachment DPU status")
		return ctrl.Result{}, err
	}

	klog.InfoS("Attachment completed successfully for VolumeAttachment",
		"Namespace", volumeAttachment.Namespace,
		"Name", volumeAttachment.Name,
		"PCIDeviceAddress", pciAddr,
		"DeviceName", deviceName)

	return ctrl.Result{RequeueAfter: time.Second * 10}, nil
}

// reportExposeError records a failed expose in the status message.
func (r *VolumeAttachmentReconciler) reportExposeError(ctx context.Context,
	volumeAttachment *snapstoragev1.VolumeAttachment, err error) (ctrl.Result, error) {
	klog.ErrorS(err, "Failed to expose device on SNAP")
	volumeAttachment.Status.Message = err.Error()
	if updateErr := r.updateVolumeAttachment(ctx, volumeAttachment); updateErr != nil {
		klog.ErrorS(updateErr, "Failed to update VolumeAttachment status with error message")
		return ctrl.Result{}, updateErr
	}
	// A link mismatch is not retried: pciControllers is immutable, so a function
	// recorded on another link, or a link the DPU does not have, cannot be fixed
	// by retrying. The error stays in status.message until the attachment is
	// recreated with a pciControllers value the DPU can serve.
	if errors.Is(err, rpcClient.ErrPCILinkMismatch) {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{}, err
}

// verifyRecordedDevice checks that the device recorded in the status still
// exists in SNAP and marks the attachment detached when it does not. Only
// NotFound means the device is gone; other errors leave the status unchanged.
func (r *VolumeAttachmentReconciler) verifyRecordedDevice(ctx context.Context, client pb.StoragePluginServiceClient,
	volumeAttachment *snapstoragev1.VolumeAttachment, volume *snapstoragev1.Volume, recordedDeviceName string) (ctrl.Result, error) {
	req := &pb.GetDeviceRequest{
		VolumeId:   volume.Spec.VolumeSpecDPU.CSIReference.PVCRef.Name,
		DeviceName: recordedDeviceName,
	}

	if _, err := client.GetDevice(ctx, req); err != nil {
		if status.Code(err) != codes.NotFound {
			return ctrl.Result{}, fmt.Errorf("failed to get device %s: %w", recordedDeviceName, err)
		}
		klog.InfoS("Device does not exist in SNAP",
			"DeviceName", recordedDeviceName,
			"Error", err)

		// Update the status to reflect that the device is no longer attached
		klog.InfoS("Updating VolumeAttachment status to detached",
			"DeviceName", recordedDeviceName)
		volumeAttachment.Status.DPU.Attached = false
		if updateErr := r.updateVolumeAttachment(ctx, volumeAttachment); updateErr != nil {
			klog.ErrorS(updateErr, "Failed to update VolumeAttachment status")
			return ctrl.Result{}, fmt.Errorf("failed to update status: %w", updateErr)
		}
		return ctrl.Result{RequeueAfter: time.Second * 1}, nil
	}

	if err := r.backfillFuncVUID(ctx, client, volumeAttachment, volume); err != nil {
		klog.ErrorS(err, "Failed to backfill FuncVUID",
			"Name", volumeAttachment.Name,
			"PCIDeviceAddress", volumeAttachment.Status.DPU.PrimaryPCIDevice().PCIDeviceAddress)
	}

	return ctrl.Result{RequeueAfter: time.Second * 10}, nil
}

// handleDetachment handles the detachment workflow once deletionTimestamp is set
func (r *VolumeAttachmentReconciler) handleDetachment(ctx context.Context, volumeAttachment *snapstoragev1.VolumeAttachment) error {
	klog.InfoS("Handling detachment for VolumeAttachment", "Name", volumeAttachment.Name)

	// Before proceeding, verify the object still exists
	existing := &snapstoragev1.VolumeAttachment{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(volumeAttachment), existing); err != nil {
		if apierrors.IsNotFound(err) {
			// Object already deleted, nothing to do
			klog.InfoS("VolumeAttachment already deleted, skipping detachment process",
				"Name", volumeAttachment.Name)
			return nil
		}
		return err
	}

	// Use the fresh object
	volumeAttachment = existing

	// The cache can still serve the object after our finalizer was removed and
	// the object deleted; detachment for it has already completed.
	if !controllerutil.ContainsFinalizer(volumeAttachment, dpuFinalizer) {
		klog.InfoS("Finalizer already removed, skipping detachment process",
			"Name", volumeAttachment.Name)
		return nil
	}

	if volumeAttachment.Spec.Source.VolumeRef.Name == "" {
		// No VolumeRef specified, just proceed with finalizer removal
		klog.InfoS("No VolumeRef specified in VolumeAttachment, nothing to detach")
		return nil
	}

	// The device name is persisted with the rest of the device, so an entry
	// without one never reached SNAP. A PCI address or VUID without a name means
	// the status is damaged, and only an operator can tell what to tear down.
	if primary := volumeAttachment.Status.DPU.PrimaryPCIDevice(); primary.DeviceName == "" {
		if primary.PCIDeviceAddress != "" || primary.FuncVUID != "" {
			return fmt.Errorf("VolumeAttachment %s records PCI device %q (funcVUID %q) without a device name, refusing to detach",
				volumeAttachment.Name, primary.PCIDeviceAddress, primary.FuncVUID)
		}
		klog.InfoS("No device recorded in VolumeAttachment status, nothing to detach", "Name", volumeAttachment.Name)
		return nil
	}

	volumeKey := client.ObjectKey{
		Namespace: volumeAttachment.Spec.Source.VolumeRef.Namespace,
		Name:      volumeAttachment.Spec.Source.VolumeRef.Name,
	}

	volume := &snapstoragev1.Volume{}
	if err := r.Get(ctx, volumeKey, volume); err != nil {
		if apierrors.IsNotFound(err) {
			klog.InfoS("Referenced Volume not found, no volume to detach from", "Volume", volumeKey)
			return nil
		}
		klog.ErrorS(err, "Failed to retrieve Volume during detachment", "Volume", volumeKey)
		return err
	}

	klog.InfoS("Fetched referenced Volume CR",
		"Namespace", volume.Namespace,
		"Name", volume.Name,
		"StorageVendorName", volume.Spec.VolumeSpecDPU.StorageVendorName,
		"StorageVendorPluginName", volume.Spec.VolumeSpecDPU.StorageVendorPluginName,
		"Status", volume.Status,
	)

	// Dial the plugin to call DeleteDevice
	pluginName := volume.Spec.VolumeSpecDPU.StorageVendorPluginName
	client, _, cleanup, err := r.dialPluginClient(ctx, pluginName)
	if err != nil {
		klog.ErrorS(err, "Failed to dial plugin client", "pluginName", pluginName)
		return err
	}
	defer cleanup()

	// Retrieve SNAP provider
	snapProvResp, err := client.GetSNAPProvider(ctx, &pb.GetSNAPProviderRequest{})
	if err != nil {
		r.logGRPCError("GetSNAPProvider", err)
	} else {
		klog.InfoS("GetSNAPProvider success", "ProviderName", snapProvResp.GetProviderName())
	}

	// If SNAP provider is retrieved, proceed to detach from SNAP
	if snapProvResp.GetProviderName() != "" {
		if err := r.detachFromSNAP(snapProvResp.GetProviderName(), volumeAttachment, volume.Spec.Request.VolumeMode, volume.Spec.StorageParameters); err != nil {
			klog.ErrorS(err, "Failed to detach from SNAP")
			return err
		}
		klog.InfoS("Successfully detached from SNAP",
			"SNAPProvider", snapProvResp.GetProviderName(),
			"PCIDeviceAddress", volumeAttachment.Status.DPU.PrimaryPCIDevice().PCIDeviceAddress)
	}

	deviceName := volumeAttachment.Status.DPU.PrimaryPCIDevice().DeviceName
	if err := r.callDeleteDeviceAPI(ctx, client, volume.Spec.VolumeSpecDPU.CSIReference.PVCRef.Name, deviceName); err != nil {
		klog.ErrorS(err, "Failed to delete device via gRPC API", "DeviceName", deviceName)
		return err
	}
	klog.InfoS("Successfully deleted device via gRPC API", "DeviceName", deviceName)

	// The device is gone, so its record goes in the same write. A reconcile that
	// reads this version from a stale cache, before the finalizer removal
	// reaches it, then finds nothing to detach instead of tearing down again.
	volumeAttachment.Status.DPU.Attached = false
	volumeAttachment.Status.DPU.PCIDevices = nil
	volumeAttachment.Status.DPU.ClearLegacyPCIDevice()
	if err := r.updateVolumeAttachment(ctx, volumeAttachment); err != nil {
		if apierrors.IsNotFound(err) {
			klog.InfoS("VolumeAttachment deleted during detachment, skipping status update",
				"Name", volumeAttachment.Name)
			return nil
		}
		klog.ErrorS(err, "Failed to update VolumeAttachment status during detachment")
		return err
	}
	klog.InfoS("VolumeAttachment DPU attributes updated", "Attached", volumeAttachment.Status.DPU.Attached)

	klog.InfoS("Detachment completed successfully for VolumeAttachment",
		"Name", volumeAttachment.Name)

	return nil
}

// removeFinalizer removes the finalizer from the VolumeAttachment
func (r *VolumeAttachmentReconciler) removeFinalizer(ctx context.Context, volumeAttachment *snapstoragev1.VolumeAttachment) error {
	if controllerutil.ContainsFinalizer(volumeAttachment, dpuFinalizer) {
		klog.InfoS("Removing finalizer",
			"Finalizer", dpuFinalizer,
			"VolumeAttachment", volumeAttachment.Name)

		return retry.RetryOnConflict(retry.DefaultRetry, func() error {
			// Get latest version to avoid conflicts
			latest := &snapstoragev1.VolumeAttachment{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(volumeAttachment), latest); err != nil {
				if apierrors.IsNotFound(err) {
					// Object already deleted, nothing to do
					return nil
				}
				return err
			}

			if controllerutil.ContainsFinalizer(latest, dpuFinalizer) {
				controllerutil.RemoveFinalizer(latest, dpuFinalizer)
				return r.Update(ctx, latest)
			}
			return nil
		})
	}
	return nil
}

// dialPluginClient dials the plugin client for the given plugin name if the function is not set, it will use the default implementation
func (r *VolumeAttachmentReconciler) dialPluginClient(ctx context.Context, pluginName string) (pb.StoragePluginServiceClient, pb.IdentityServiceClient, func(), error) {
	if r.dialPluginClientFunc != nil {
		return r.dialPluginClientFunc(ctx, pluginName)
	}
	return r.defaultDialPluginClientFunc(ctx, pluginName)
}

// defaultDialPluginClientFunc dials the plugin client for the given plugin name
//
//nolint:staticcheck
func (r *VolumeAttachmentReconciler) defaultDialPluginClientFunc(ctx context.Context, pluginName string) (pb.StoragePluginServiceClient, pb.IdentityServiceClient, func(), error) {
	socketRPCPath := fmt.Sprintf("/var/lib/nvidia/storage/snap/plugins/%s/dpu.sock", pluginName)

	ctxDial, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	conn, err := grpc.DialContext(
		ctxDial,
		"unix://"+socketRPCPath,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		klog.ErrorS(err, "Failed to connect to plugin", "pluginName", pluginName, "socketRPCPath", socketRPCPath)
		return nil, nil, nil, err
	}

	// Cleanup function to close the connection
	cleanup := func() {
		if cerr := conn.Close(); cerr != nil {
			klog.ErrorS(cerr, "Failed to close gRPC connection")
		}
	}

	client := pb.NewStoragePluginServiceClient(conn)
	identityClient := pb.NewIdentityServiceClient(conn)
	return client, identityClient, cleanup, nil
}

// createSNAPClient creates a SNAP client for the given SNAP provider, if the function is not set, it will use the default implementation
func (r *VolumeAttachmentReconciler) createSNAPClient(snapProvider string) (rpcClient.Client, error) {
	if r.createSNAPClientFunc != nil {
		return r.createSNAPClientFunc(snapProvider)
	}
	return r.defaultCreateSNAPClientFunc(snapProvider)
}

// defaultCreateSNAPClientFunc creates a JSON-RPC client for the given SNAP provider
func (r *VolumeAttachmentReconciler) defaultCreateSNAPClientFunc(snapProvider string) (rpcClient.Client, error) {
	unixSocketPath := filepath.Join(basePath, snapProvider, "snap.sock")
	klog.Infof("Constructed Socket Path: %s", unixSocketPath)

	c, err := rpcClient.NewJSONRPCSnapClient(unixSocketPath, timeout)
	if err != nil {
		return nil, fmt.Errorf("failed to create JSON-RPC client: %v", err)
	}
	return rpcClient.NewClient(c), nil
}

func (r *VolumeAttachmentReconciler) logGRPCError(methodName string, err error) {
	st, ok := status.FromError(err)
	if !ok {
		klog.ErrorS(err, fmt.Sprintf("%s call failed with non-gRPC error", methodName))
		return
	}

	switch st.Code() {
	case codes.FailedPrecondition:
		klog.ErrorS(err, fmt.Sprintf("%s call failed: plugin is unable to complete the call successfully", methodName))
	default:
		klog.ErrorS(err, fmt.Sprintf("%s call failed with code %s", methodName, st.Code()))
	}
}

// validateVolumePlugin validates the plugin for the given volume.
func validateVolumePlugin(ctx context.Context, volumeMode *corev1.PersistentVolumeMode, client pb.StoragePluginServiceClient, identityClient pb.IdentityServiceClient) error {
	// Call GetPluginInfo
	infoResp, err := identityClient.GetPluginInfo(ctx, &pb.GetPluginInfoRequest{})
	if err != nil {
		klog.ErrorS(err, "GetPluginInfo failed")
		return fmt.Errorf("GetPluginInfo failed: %w", err)
	}
	klog.InfoS("GetPluginInfo success",
		"Name", infoResp.GetName(),
		"VendorVersion", infoResp.GetVendorVersion(),
		"Manifest", infoResp.GetManifest(),
	)

	// Call Probe
	probeResp, err := identityClient.Probe(ctx, &pb.ProbeRequest{})
	if err != nil {
		klog.ErrorS(err, "Probe failed")
		return fmt.Errorf("probe failed: %w", err)
	}
	klog.InfoS("Probe success", "Ready", probeResp.GetReady().GetValue())
	if !probeResp.GetReady().GetValue() {
		return fmt.Errorf("plugin is not ready (Probe not ready)")
	}

	// Call StoragePluginGetCapabilities
	capResp, err := client.StoragePluginGetCapabilities(ctx, &pb.StoragePluginGetCapabilitiesRequest{})
	if err != nil {
		klog.ErrorS(err, "StoragePluginGetCapabilities failed")
		return fmt.Errorf("StoragePluginGetCapabilities failed: %w", err)
	}
	klog.InfoS("StoragePluginGetCapabilities success", "Capabilities", capResp.GetCapabilities())

	// Determine the required capability based on volumeMode
	var requiredCapability pb.StoragePluginServiceCapability_RPC_Type
	if volumeMode != nil && *volumeMode == corev1.PersistentVolumeBlock {
		requiredCapability = pb.StoragePluginServiceCapability_RPC_TYPE_CREATE_DELETE_BLOCK_DEVICE
	} else if volumeMode != nil && *volumeMode == corev1.PersistentVolumeFilesystem {
		requiredCapability = pb.StoragePluginServiceCapability_RPC_TYPE_CREATE_DELETE_FS_DEVICE
	} else {
		err := fmt.Errorf("unsupported volume mode: %v", volumeMode)
		klog.ErrorS(err, "Volume mode unsupported")
		return err
	}

	// Check if the required capability is present
	if !hasCapability(capResp.GetCapabilities(), requiredCapability) {
		err := status.Errorf(codes.FailedPrecondition,
			"plugin does not support required capability %v for volume mode %v",
			requiredCapability, *volumeMode)
		klog.ErrorS(err, "Required capability not present")
		return err
	}

	// All checks passed
	klog.InfoS("validateVolumePlugin successful",
		"VolumeMode", volumeMode, "RequiredCapability", requiredCapability)
	return nil
}

func hasCapability(caps []*pb.StoragePluginServiceCapability, required pb.StoragePluginServiceCapability_RPC_Type) bool {
	for _, c := range caps {
		if rpc := c.GetRpc(); rpc != nil && rpc.Type == required {
			return true
		}
	}
	return false
}

func (r *VolumeAttachmentReconciler) callCreateDeviceAPI(
	ctx context.Context,
	client pb.StoragePluginServiceClient,
	volumeAttachment *snapstoragev1.VolumeAttachment,
	volume *snapstoragev1.Volume,
	storageParameters map[string]string,
) (deviceName string, err error) {
	volumeID := volume.Spec.VolumeSpecDPU.CSIReference.PVCRef.Name

	// If the device exists, get the device name and exit
	if recordedDeviceName := volumeAttachment.Status.DPU.PrimaryPCIDevice().DeviceName; recordedDeviceName != "" {
		req := &pb.GetDeviceRequest{
			VolumeId:   volumeID,
			DeviceName: recordedDeviceName,
		}
		_, err := client.GetDevice(ctx, req)
		if err != nil && status.Code(err) != codes.NotFound {
			return "", fmt.Errorf("failed to get device: %w", err)
		} else if err == nil {
			return recordedDeviceName, nil
		}
	}

	// 2. volumeContext
	// volumeContext should be the value of volume.volumeAttributes
	volumeContext := make(map[string]string)
	for k, v := range volume.Spec.VolumeSpecDPU.VolumeAttributes {
		volumeContext[k] = v
	}

	// 3. publishContext
	// publishContext should contain the parameters from the NV-VolumeAttachment object.
	// In addition, add nv-volumeName and nv-volumeAttachmentName keys.
	// If nv-volumeName or nv-volumeAttachmentName already exist in the parameters map, return error (13 INTERNAL).
	publishContext := make(map[string]string)
	for k, v := range volumeAttachment.Spec.Parameters {
		publishContext[k] = v
	}

	// Check if nv-volumeName or nv-volumeAttachmentName already exist
	if _, exists := publishContext["nv-volumeName"]; exists {
		return "", status.Errorf(codes.Internal, "nv-volumeName already exists in parameters")
	}
	if _, exists := publishContext["nv-volumeAttachmentName"]; exists {
		return "", status.Errorf(codes.Internal, "nv-volumeAttachmentName already exists in parameters")
	}

	// Add nv-volumeName and nv-volumeAttachmentName
	publishContext["nv-volumeName"] = volume.Name
	publishContext["nv-volumeAttachmentName"] = volumeAttachment.Name

	// Translate Kubernetes volume mode to a string recognized by the CreateDeviceRequest
	volumeMode := volume.Spec.Request.VolumeMode
	var mode string
	if volumeMode != nil && *volumeMode == corev1.PersistentVolumeBlock {
		mode = "Block"
	} else {
		mode = "Filesystem"
	}

	// Translate access modes from Kubernetes to the plugin's AccessMode enum
	var pbAccessModes []pb.AccessMode
	for _, m := range volume.Spec.VolumeSpecDPU.AccessModes {
		switch m {
		case corev1.ReadWriteOnce:
			pbAccessModes = append(pbAccessModes, pb.AccessMode_ACCESS_MODE_RWO)
		case corev1.ReadOnlyMany:
			pbAccessModes = append(pbAccessModes, pb.AccessMode_ACCESS_MODE_ROX)
		case corev1.ReadWriteMany:
			pbAccessModes = append(pbAccessModes, pb.AccessMode_ACCESS_MODE_RWX)
		case corev1.ReadWriteOncePod:
			pbAccessModes = append(pbAccessModes, pb.AccessMode_ACCESS_MODE_RWOP)
		default:
			return "", fmt.Errorf("unsupported access mode: %s", m)
		}
	}

	req := &pb.CreateDeviceRequest{
		VolumeId:          volumeID,
		AccessModes:       pbAccessModes,
		VolumeMode:        mode,
		PublishContext:    publishContext,
		VolumeContext:     volumeContext,
		StorageParameters: storageParameters,
	}

	resp, err := client.CreateDevice(ctx, req)
	if err != nil {
		return "", fmt.Errorf("failed to create device: %w", err)
	}

	return resp.DeviceName, nil
}

func (r *VolumeAttachmentReconciler) callDeleteDeviceAPI(
	ctx context.Context,
	client pb.StoragePluginServiceClient,
	volumeID, deviceName string,
) error {

	req := &pb.DeleteDeviceRequest{
		VolumeId:   volumeID,
		DeviceName: deviceName,
	}

	_, err := client.DeleteDevice(ctx, req)
	if err != nil {
		return fmt.Errorf("failed to delete device: %w", err)
	}
	return nil
}

func (r *VolumeAttachmentReconciler) exposeBlockDeviceOnSNAP(snapProvider string, volumeAttachment *snapstoragev1.VolumeAttachment, storageParameters map[string]string) (int, string, string, string, int32, error) {
	client, err := r.createSNAPClient(snapProvider)
	if err != nil {
		return 0, "", "", "", 0, err
	}
	defer func() {
		if err := client.Close(); err != nil {
			klog.ErrorS(err, "Failed to close SNAP client")
		}
	}()

	return client.ExposeBlockDevice(volumeAttachment.Status.DPU, volumeAttachment.Spec, storageParameters)
}

func (r *VolumeAttachmentReconciler) exposeMemosDeviceOnSNAP(snapProvider string, volumeAttachment *snapstoragev1.VolumeAttachment, storageParameters map[string]string) (int, string, string, string, int32, error) {
	client, err := r.createSNAPClient(snapProvider)
	if err != nil {
		return 0, "", "", "", 0, err
	}
	defer func() {
		if err := client.Close(); err != nil {
			klog.ErrorS(err, "Failed to close SNAP client")
		}
	}()

	klog.InfoS("Exposing MEMOS KV device on SNAP",
		"DeviceName", volumeAttachment.Status.DPU.PrimaryPCIDevice().DeviceName,
		"BlockType", blockType(storageParameters))
	return client.ExposeMemosDevice(volumeAttachment.Status.DPU, volumeAttachment.Spec, storageParameters)
}

func (r *VolumeAttachmentReconciler) exposeFSDeviceOnSNAP(snapProvider string,
	volumeAttachment *snapstoragev1.VolumeAttachment, storageParameters map[string]string) (string, string, string, error) {
	client, err := r.createSNAPClient(snapProvider)
	if err != nil {
		return "", "", "", err
	}
	defer func() {
		if err := client.Close(); err != nil {
			klog.ErrorS(err, "Failed to close SNAP client")
		}
	}()

	return client.ExposeFSDevice(volumeAttachment.Status.DPU.PrimaryPCIDevice().DeviceName, volumeAttachment.Status.DPU, storageParameters)
}

// backfillFuncVUID populates the funcVUID of the first status.dpu.pciDevices entry
// when it is missing. It is a no-op once the field is set, and it is skipped
// when the PCI address is unknown because the VUID is looked up through it.
func (r *VolumeAttachmentReconciler) backfillFuncVUID(ctx context.Context, pluginClient pb.StoragePluginServiceClient,
	volumeAttachment *snapstoragev1.VolumeAttachment, volume *snapstoragev1.Volume) error {
	device := volumeAttachment.Status.DPU.PrimaryPCIDevice()
	if device.FuncVUID != "" {
		return nil
	}

	pciAddr := device.PCIDeviceAddress
	if pciAddr == "" {
		klog.InfoS("Skipping FuncVUID backfill, PCI device address is unknown", "Name", volumeAttachment.Name)
		return nil
	}

	volumeMode := volume.Spec.Request.VolumeMode
	if volumeMode == nil {
		return fmt.Errorf("volume mode is nil")
	}

	snapProvResp, err := pluginClient.GetSNAPProvider(ctx, &pb.GetSNAPProviderRequest{})
	if err != nil {
		r.logGRPCError("GetSNAPProvider", err)
		return fmt.Errorf("failed to get SNAP provider: %w", err)
	}
	if snapProvResp.GetProviderName() == "" {
		return fmt.Errorf("SNAP provider name is empty")
	}

	funcVUID, err := r.getFuncVUIDFromSNAP(snapProvResp.GetProviderName(), device.DeviceName, pciAddr,
		ptr.Deref(device.PCIController, 0), *volumeMode, volume.Spec.StorageParameters)
	if err != nil {
		return err
	}

	volumeAttachment.Status.DPU.PCIDevices[0].FuncVUID = funcVUID
	if err := r.updateVolumeAttachment(ctx, volumeAttachment); err != nil {
		return fmt.Errorf("failed to update status: %w", err)
	}

	klog.InfoS("Backfilled FuncVUID on attached VolumeAttachment",
		"Name", volumeAttachment.Name,
		"PCIDeviceAddress", pciAddr,
		"FuncVUID", funcVUID)
	return nil
}

// getFuncVUIDFromSNAP queries SNAP for the emulated function VUID deviceName is
// exposed through at pciAddr.
func (r *VolumeAttachmentReconciler) getFuncVUIDFromSNAP(snapProvider, deviceName, pciAddr string, pciController int32,
	volumeMode corev1.PersistentVolumeMode, storageParameters map[string]string) (string, error) {
	client, err := r.createSNAPClient(snapProvider)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := client.Close(); err != nil {
			klog.ErrorS(err, "Failed to close SNAP client")
		}
	}()

	switch volumeMode {
	case corev1.PersistentVolumeBlock:
		if isKVBlockType(storageParameters) {
			return client.GetMemosFuncVUID(pciAddr, pciController)
		}
		return client.GetBlockFuncVUID(deviceName, pciAddr)
	case corev1.PersistentVolumeFilesystem:
		return client.GetFSFuncVUID(pciAddr)
	default:
		return "", fmt.Errorf("unsupported volume mode: %v", volumeMode)
	}
}

func (r *VolumeAttachmentReconciler) detachFromSNAP(snapProvider string, volumeAttachment *snapstoragev1.VolumeAttachment, volumeMode *corev1.PersistentVolumeMode, storageParameters map[string]string) error {
	client, err := r.createSNAPClient(snapProvider)
	if err != nil {
		return err
	}
	defer func() {
		if err := client.Close(); err != nil {
			klog.ErrorS(err, "Failed to close SNAP client")
		}
	}()

	if volumeMode == nil {
		return fmt.Errorf("volumeMode is nil - cannot determine detach routine")
	}

	primary := volumeAttachment.Status.DPU.PrimaryPCIDevice()
	switch *volumeMode {
	case corev1.PersistentVolumeBlock:
		if isKVBlockType(storageParameters) {
			return client.DestroyMemosDevice(
				primary.FuncVUID,
				int(primary.BdevAttrs.NVMeNsID),
				primary.PCIDeviceAddress,
				ptr.Deref(primary.PCIController, 0),
				volumeAttachment.Spec.FunctionTypeConfig.HotplugFunction,
				primary.DeviceName)
		}
		return client.DestroyBlockDevice(primary.DeviceName,
			int(primary.BdevAttrs.NVMeNsID), primary.PCIDeviceAddress, primary.FuncVUID,
			volumeAttachment.Spec.FunctionTypeConfig.HotplugFunction)
	case corev1.PersistentVolumeFilesystem:
		return client.DestroyFSDevice(primary.DeviceName, primary.PCIDeviceAddress)
	default:
		return fmt.Errorf("unsupported volume mode: %s", *volumeMode)
	}
}

// blockType returns the block protocol from storage parameters.
// It matches csi.snap.dpf.nvidia.com/blocktype on the SNAP StorageClass
// (nvme, virtio, or kv). Default is nvme.
func blockType(storageParameters map[string]string) string {
	if v := strings.TrimSpace(strings.ToLower(storageParameters[snapstoragev1.ParamBlockType])); v != "" {
		return v
	}
	if v := strings.TrimSpace(strings.ToLower(storageParameters[snapstoragev1.ParamBlockTypeCSIKey])); v != "" {
		return v
	}
	return snapstoragev1.BlockTypeNVMe
}

// isKVBlockType returns true if the block type is kv.
func isKVBlockType(storageParameters map[string]string) bool {
	return blockType(storageParameters) == snapstoragev1.BlockTypeKV
}

// validatePCIControllers rejects a malformed pciControllers value, and any value
// on a volume that is not exposed as an NVMe block or NVMe KV (CMX) device, the
// only emulations that support choosing PCI controllers.
func validatePCIControllers(pciControllers []int32, volumeMode *corev1.PersistentVolumeMode, storageParameters map[string]string) error {
	pciController, err := snapstoragev1.ParsePCIControllers(pciControllers)
	if err != nil {
		return err
	}
	if pciController == 0 {
		return nil
	}
	if volumeMode == nil || *volumeMode != corev1.PersistentVolumeBlock {
		return fmt.Errorf("pciControllers %v is only supported for NVMe block and KV volumes", pciControllers)
	}
	if bt := blockType(storageParameters); bt != snapstoragev1.BlockTypeNVMe && bt != snapstoragev1.BlockTypeKV {
		return fmt.Errorf("pciControllers %v is only supported for NVMe block and KV volumes", pciControllers)
	}
	return nil
}

// withVolumeFields sets on device the function type, hotplug flag and publish
// parameters the volume is attached with, and its block or filesystem
// attributes. A device without a PCI controller gets 0, since only the NVMe
// block and KV paths read the link of their function from SNAP.
func withVolumeFields(device snapstoragev1.PCIDevice, spec snapstoragev1.VolumeAttachmentSpec,
	bdevAttrs snapstoragev1.BdevAttrs, fsdevAttrs snapstoragev1.FSdevAttrs) snapstoragev1.PCIDevice {
	if device.PCIController == nil {
		device.PCIController = ptr.To[int32](0)
	}
	device.FuncType = spec.FunctionTypeConfig.FunctionType
	device.HotplugFunc = ptr.To(spec.FunctionTypeConfig.HotplugFunction)
	device.BdevAttrs = bdevAttrs
	device.FSdevAttrs = fsdevAttrs
	device.Parameters = nil
	if len(spec.Parameters) > 0 {
		device.Parameters = maps.Clone(spec.Parameters)
	}
	return device
}

// migrateLegacyStatus copies the device recorded in the deprecated status.dpu
// fields into pciDevices, and rewrites those fields when they do not match the
// primary pciDevices entry. A VolumeAttachment attached by an older node driver
// records its device only in those fields.
func (r *VolumeAttachmentReconciler) migrateLegacyStatus(ctx context.Context,
	volumeAttachment *snapstoragev1.VolumeAttachment) error {
	dpuStatus := &volumeAttachment.Status.DPU
	if len(dpuStatus.PCIDevices) == 0 {
		if !dpuStatus.HasLegacyPCIDevice() {
			return nil
		}
		legacy := dpuStatus.LegacyPCIDevice()
		dpuStatus.PCIDevices = []snapstoragev1.PCIDevice{
			withVolumeFields(legacy, volumeAttachment.Spec, legacy.BdevAttrs, legacy.FSdevAttrs),
		}
		klog.InfoS("Copying the deprecated status fields into pciDevices",
			"VolumeAttachment", volumeAttachment.Name,
			"DeviceName", legacy.DeviceName,
			"PCIDeviceAddress", legacy.PCIDeviceAddress)
	} else if !dpuStatus.SyncLegacyPCIDevice() {
		return nil
	}
	return r.updateVolumeAttachment(ctx, volumeAttachment)
}

// rejectSharedDevice reports whether deviceName is already recorded by another
// VolumeAttachment on this node, recording the conflict in the status message.
// SNAP objects are found through the device name alone, so a second attachment
// would reuse the first one's controller and destroy it on detach.
func (r *VolumeAttachmentReconciler) rejectSharedDevice(ctx context.Context,
	volumeAttachment *snapstoragev1.VolumeAttachment, deviceName string) (bool, error) {
	owner, err := r.deviceOwner(ctx, volumeAttachment, deviceName)
	if err != nil {
		return false, err
	}
	if owner == "" {
		return false, nil
	}

	conflict := fmt.Errorf("device %s is already attached by VolumeAttachment %s", deviceName, owner)
	klog.ErrorS(conflict, "Refusing to attach", "VolumeAttachment", volumeAttachment.Name)
	volumeAttachment.Status.Message = conflict.Error()
	if err := r.updateVolumeAttachment(ctx, volumeAttachment); err != nil {
		klog.ErrorS(err, "Failed to update VolumeAttachment status with error message")
		return true, err
	}
	return true, nil
}

// deviceOwner returns another VolumeAttachment on this node whose status
// already records deviceName, or an empty string when there is none.
func (r *VolumeAttachmentReconciler) deviceOwner(ctx context.Context,
	self *snapstoragev1.VolumeAttachment, deviceName string) (string, error) {
	volumeAttachments := &snapstoragev1.VolumeAttachmentList{}
	if err := r.List(ctx, volumeAttachments); err != nil {
		return "", fmt.Errorf("failed to list VolumeAttachments: %w", err)
	}
	for i := range volumeAttachments.Items {
		other := &volumeAttachments.Items[i]
		if other.UID == self.UID || other.Spec.NodeName != r.NodeName {
			continue
		}
		for _, device := range other.Status.DPU.PCIDevices {
			if device.DeviceName == deviceName {
				return client.ObjectKeyFromObject(other).String(), nil
			}
		}
		// An attachment not yet copied into pciDevices records its device only in
		// the deprecated field. Once pciDevices is set, it is the record and the
		// deprecated field only mirrors its primary entry.
		if len(other.Status.DPU.PCIDevices) == 0 && other.Status.DPU.DeviceName == deviceName { //nolint:staticcheck
			return client.ObjectKeyFromObject(other).String(), nil
		}
	}
	return "", nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *VolumeAttachmentReconciler) SetupWithManager(mgr ctrl.Manager) error {

	return ctrl.NewControllerManagedBy(mgr).
		For(&snapstoragev1.VolumeAttachment{}).
		Complete(r)
}

func (r *VolumeAttachmentReconciler) updateVolumeAttachment(ctx context.Context, volumeAttachment *snapstoragev1.VolumeAttachment) error {
	// A host controller or node driver older than pciDevices reads only the
	// deprecated fields, and the compatibility policy requires both to keep
	// working until v32.0.0 removes them.
	volumeAttachment.Status.DPU.SyncLegacyPCIDevice()

	// Get desired state values that we'll check for after update
	desiredDPU := volumeAttachment.Status.DPU
	desiredMessage := volumeAttachment.Status.Message

	// First, perform the update with retry on conflict
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Get latest version to avoid conflicts
		latest := &snapstoragev1.VolumeAttachment{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(volumeAttachment), latest); err != nil {
			return err
		}

		// Preserve the status updates we want to make
		latest.Status.DPU = desiredDPU
		latest.Status.Message = desiredMessage

		return r.Status().Update(ctx, latest)
	})
	if err != nil {
		return err
	}

	// Now wait for client cache to be in sync
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// Poll until the cache is updated with our changes
	return wait.PollUntilContextTimeout(waitCtx, 100*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		latest := &snapstoragev1.VolumeAttachment{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(volumeAttachment), latest); err != nil {
			if apierrors.IsNotFound(err) {
				return false, err
			}
			klog.V(4).InfoS("Get error when waiting for cache sync", "error", err)
			return false, nil // retry on any error other than NotFound
		}

		// Check if our changes are reflected in the retrieved object
		dpu := latest.Status.DPU
		message := latest.Status.Message

		if !reflect.DeepEqual(dpu, desiredDPU) || message != desiredMessage {
			return false, nil
		}
		return true, nil
	})
}
