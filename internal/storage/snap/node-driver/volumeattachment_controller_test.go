/*
Copyright 2025 NVIDIA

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
	"sync"

	pb "github.com/nvidia/doca-platform/api/grpc/nvidia/storage/plugins/v1"
	snapstoragev1 "github.com/nvidia/doca-platform/api/storage/v1alpha1"
	mock "github.com/nvidia/doca-platform/internal/storage/snap/node-driver/mock"
	rpcclient "github.com/nvidia/doca-platform/internal/storage/snap/node-driver/snap-rpc"
	testutils "github.com/nvidia/doca-platform/test/utils"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/wrapperspb"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	testNodeName      = "test-node"
	testVolumeAttName = "test-volume-attachment"
	testVolumeName    = "test-volume"
	testPluginName    = "test-plugin"
	testProviderName  = "test-provider"
	testDeviceName    = "test-device"
	testPCIAddr       = "0000:85:00.0"
	// testSNAPPickedPCIController is the link the SNAP mock exposes a block
	// volume on when the spec requests no specific link.
	testSNAPPickedPCIController int32 = 2
	// testHoldFinalizer keeps a VolumeAttachment after the driver removes its
	// finalizer, so the status the driver left can be inspected.
	testHoldFinalizer = "test.storage.dpu.nvidia.com/hold"
)

// destroyBlockDeviceArgs are the arguments of a DestroyBlockDevice call.
type destroyBlockDeviceArgs struct {
	deviceName string
	nsid       int
	pciAddr    string
	funcVUID   string
	hotplug    bool
}

var _ = Describe("ParsePCIControllers", func() {
	DescribeTable("should accept no controller or a single controller of 1 or 2",
		func(pciControllers []int32, want int32) {
			got, err := snapstoragev1.ParsePCIControllers(pciControllers)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want))
		},
		Entry("nil", nil, int32(0)),
		Entry("empty", []int32{}, int32(0)),
		Entry("controller 1", []int32{1}, int32(1)),
		Entry("controller 2", []int32{2}, int32(2)),
	)

	DescribeTable("should reject",
		func(pciControllers []int32) {
			_, err := snapstoragev1.ParsePCIControllers(pciControllers)
			Expect(err).To(HaveOccurred())
		},
		Entry("controller 0", []int32{0}),
		Entry("controller 3", []int32{3}),
		Entry("a negative controller", []int32{-1}),
		Entry("two controllers", []int32{1, 2}),
		Entry("two controllers in reverse order", []int32{2, 1}),
		Entry("the same controller twice", []int32{1, 1}),
	)
})

var _ = Describe("VolumeAttachment Controller", func() {
	var (
		testCtx            context.Context
		volumeAttachment   *snapstoragev1.VolumeAttachment
		volume             *snapstoragev1.Volume
		testCtrl           *gomock.Controller
		mockPluginClient   *mock.MockStoragePluginServiceClient
		mockIdentityClient *mock.MockIdentityServiceClient
		mockSNAPClient     *mock.MockClient
		cleanupObjects     []client.Object
		k8sManager         ctrl.Manager
		controllerCtx      context.Context
		controllerCancel   context.CancelFunc
		controllerFinished chan struct{}
		reconciler         *VolumeAttachmentReconciler
		// mockMu guards the fields below, which the SNAP client mock writes from
		// the controller goroutine.
		mockMu sync.Mutex
		// exposedSpec is the spec the last ExposeBlockDevice call received.
		exposedSpec snapstoragev1.VolumeAttachmentSpec
		// exposeBlockErr, when set, makes ExposeBlockDevice fail after reporting
		// the function VUID but no PCI address.
		exposeBlockErr error
		// getDeviceErr, when set, makes GetDevice fail with it.
		getDeviceErr error
		// destroyedBlockDevice records the arguments of the last DestroyBlockDevice call.
		destroyedBlockDevice destroyBlockDeviceArgs
		// teardownCalls counts the DestroyBlockDevice and DeleteDevice calls.
		teardownCalls int
	)

	lastExposedSpec := func() snapstoragev1.VolumeAttachmentSpec {
		mockMu.Lock()
		defer mockMu.Unlock()
		return exposedSpec
	}
	setExposeBlockErr := func(err error) {
		mockMu.Lock()
		defer mockMu.Unlock()
		exposeBlockErr = err
	}
	setGetDeviceErr := func(err error) {
		mockMu.Lock()
		defer mockMu.Unlock()
		getDeviceErr = err
	}
	lastDestroyedBlockDevice := func() destroyBlockDeviceArgs {
		mockMu.Lock()
		defer mockMu.Unlock()
		return destroyedBlockDevice
	}
	getTeardownCalls := func() int {
		mockMu.Lock()
		defer mockMu.Unlock()
		return teardownCalls
	}

	BeforeEach(func() {
		testCtx = context.Background()
		mockMu.Lock()
		exposedSpec = snapstoragev1.VolumeAttachmentSpec{}
		exposeBlockErr = nil
		getDeviceErr = nil
		destroyedBlockDevice = destroyBlockDeviceArgs{}
		teardownCalls = 0
		mockMu.Unlock()
		testCtrl = gomock.NewController(GinkgoT())
		mockPluginClient = mock.NewMockStoragePluginServiceClient(testCtrl)
		mockIdentityClient = mock.NewMockIdentityServiceClient(testCtrl)
		mockSNAPClient = mock.NewMockClient(testCtrl)
		cleanupObjects = []client.Object{}

		// Create controller manager for each test
		var err error
		k8sManager, err = ctrl.NewManager(cfg, ctrl.Options{
			Scheme: k8sClient.Scheme(),
			Metrics: server.Options{
				BindAddress: "0",
			},
			// Disable leader election: enabling it would add recurring Lease writes and a startup delay
			// of ~LeaseDuration whenever a stale Lease from a previous run is still present.
			LeaderElection: false,
			Controller: config.Controller{
				SkipNameValidation: ptr.To(true),
			},
		})
		Expect(err).ToNot(HaveOccurred())

		// Create reconciler with mocked dependencies
		reconciler = &VolumeAttachmentReconciler{
			Client:   k8sManager.GetClient(),
			Scheme:   k8sManager.GetScheme(),
			NodeName: testNodeName,
		}

		// Configure mock functions
		reconciler.dialPluginClientFunc = func(ctx context.Context, pluginName string) (pb.StoragePluginServiceClient, pb.IdentityServiceClient, func(), error) {
			return mockPluginClient, mockIdentityClient, func() {}, nil
		}
		reconciler.createSNAPClientFunc = func(snapProvider string) (rpcclient.Client, error) {
			return mockSNAPClient, nil
		}

		// Set up controller with manager
		err = reconciler.SetupWithManager(k8sManager)
		Expect(err).ToNot(HaveOccurred())

		controllerFinished = make(chan struct{})
		// Start controller manager
		controllerCtx, controllerCancel = context.WithCancel(context.Background())
		go func() {
			defer GinkgoRecover()
			defer close(controllerFinished)
			err := k8sManager.Start(controllerCtx)
			Expect(err).ToNot(HaveOccurred(), "failed to run manager")
		}()
		// Wait for manager to be ready
		Eventually(func(g Gomega) {
			g.Expect(k8sManager.GetCache().WaitForCacheSync(controllerCtx)).To(BeTrue())
		}, testTimeout, testInterval).Should(Succeed())
	})

	AfterEach(func() {
		By("Cleaning up the objects")
		Expect(testutils.CleanupAndWait(testCtx, k8sClient, cleanupObjects...)).To(Succeed())
		cleanupObjects = nil
		// Stop controller manager
		if controllerCancel != nil {
			controllerCancel()
			Eventually(controllerFinished, testTimeout, testInterval).Should(BeClosed())
		}
		testCtrl.Finish()
	})

	getVolumeAttachment := func(storageAttached bool, dpuAttached bool) *snapstoragev1.VolumeAttachment {
		va := &snapstoragev1.VolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testVolumeAttName,
				Namespace: testNamespace,
			},
			Spec: snapstoragev1.VolumeAttachmentSpec{
				NodeName: testNodeName,
				Source: snapstoragev1.VolumeSource{
					VolumeRef: &snapstoragev1.ObjectRef{
						Name:      testVolumeName,
						Namespace: testNamespace,
					},
				},
				FunctionTypeConfig: snapstoragev1.FunctionTypeConfig{
					FunctionType:    "vf",
					HotplugFunction: false,
				},
			},
		}
		va.Status.StorageAttached = storageAttached
		va.Status.DPU.Attached = dpuAttached
		return va
	}

	getVolume := func(volumeMode corev1.PersistentVolumeMode) *snapstoragev1.Volume {
		v := &snapstoragev1.Volume{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testVolumeName,
				Namespace: testNamespace,
			},
			Spec: snapstoragev1.VolumeSpec{
				Request: snapstoragev1.VolumeRequest{
					VolumeMode: &volumeMode,
					CapacityRange: snapstoragev1.CapacityRange{
						Request: resource.MustParse("1Gi"),
					},
				},
				VolumeSpecDPU: snapstoragev1.VolumeSpecDPU{
					StorageVendorPluginName: testPluginName,
					CSIReference: snapstoragev1.CSIReference{
						PVCRef: &snapstoragev1.ObjectRef{
							Name: testVolumeName,
						},
					},
				},
			},
		}
		return v
	}

	createVolumeAttachment := func(cr *snapstoragev1.VolumeAttachment) {
		orig := cr.DeepCopy()
		Expect(k8sClient.Create(testCtx, cr)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(cr), cr)).NotTo(HaveOccurred())
			cr.Status = orig.Status
			g.Expect(k8sClient.Status().Update(testCtx, cr)).To(Succeed())
		}, testTimeout, testInterval).Should(Succeed())
	}

	createVolume := func(cr *snapstoragev1.Volume) {
		orig := cr.DeepCopy()
		Expect(k8sClient.Create(testCtx, cr)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(cr), cr)).NotTo(HaveOccurred())
			cr.Status = orig.Status
			g.Expect(k8sClient.Status().Update(testCtx, cr)).To(Succeed())
		}, testTimeout, testInterval).Should(Succeed())
	}

	setupMockExpectations := func(volumeMode corev1.PersistentVolumeMode) {
		// Mock Identity Service calls
		mockIdentityClient.EXPECT().
			GetPluginInfo(gomock.Any(), gomock.Any()).
			Return(&pb.GetPluginInfoResponse{
				Name:          testPluginName,
				VendorVersion: "1.0.0",
			}, nil).
			AnyTimes()

		mockIdentityClient.EXPECT().
			Probe(gomock.Any(), gomock.Any()).
			Return(&pb.ProbeResponse{Ready: &wrapperspb.BoolValue{Value: true}}, nil).
			AnyTimes()

		// Mock Storage Plugin Service calls
		mockPluginClient.EXPECT().
			StoragePluginGetCapabilities(gomock.Any(), gomock.Any()).
			Return(&pb.StoragePluginGetCapabilitiesResponse{
				Capabilities: []*pb.StoragePluginServiceCapability{
					{Type: &pb.StoragePluginServiceCapability_Rpc{
						Rpc: &pb.StoragePluginServiceCapability_RPC{
							Type: pb.StoragePluginServiceCapability_RPC_TYPE_CREATE_DELETE_BLOCK_DEVICE,
						},
					}},
					{Type: &pb.StoragePluginServiceCapability_Rpc{
						Rpc: &pb.StoragePluginServiceCapability_RPC{
							Type: pb.StoragePluginServiceCapability_RPC_TYPE_CREATE_DELETE_FS_DEVICE,
						},
					}},
				},
			}, nil).
			AnyTimes()

		mockPluginClient.EXPECT().
			GetSNAPProvider(gomock.Any(), gomock.Any()).
			Return(&pb.GetSNAPProviderResponse{
				ProviderName: testProviderName,
			}, nil).
			AnyTimes()

		mockPluginClient.EXPECT().
			CreateDevice(gomock.Any(), gomock.Any()).
			Return(&pb.CreateDeviceResponse{
				DeviceName: testDeviceName,
			}, nil).
			AnyTimes()

		mockPluginClient.EXPECT().
			GetDevice(gomock.Any(), gomock.Any()).
			DoAndReturn(func(context.Context, *pb.GetDeviceRequest, ...grpc.CallOption) (*pb.GetDeviceResponse, error) {
				mockMu.Lock()
				defer mockMu.Unlock()
				if getDeviceErr != nil {
					return nil, getDeviceErr
				}
				return &pb.GetDeviceResponse{VolumeMode: string(volumeMode)}, nil
			}).
			AnyTimes()

		// Mock SNAP client calls based on volume mode
		if volumeMode == corev1.PersistentVolumeBlock {
			mockSNAPClient.EXPECT().
				ExposeBlockDevice(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ snapstoragev1.VolumeAttachmentStatusDPU, spec snapstoragev1.VolumeAttachmentSpec,
					_ map[string]string) (int, string, string, string, int32, error) {
					mockMu.Lock()
					defer mockMu.Unlock()
					exposedSpec = spec
					if exposeBlockErr != nil {
						return 1, "", "test-uuid", "test-function-vuid", 0, exposeBlockErr
					}
					pciController, _ := snapstoragev1.ParsePCIControllers(spec.PCIControllers)
					if pciController == 0 {
						pciController = testSNAPPickedPCIController
					}
					return 1, testPCIAddr, "test-uuid", "test-function-vuid", pciController, nil
				}).
				AnyTimes()

			mockSNAPClient.EXPECT().
				GetBlockFuncVUID(gomock.Any(), testPCIAddr).
				Return("test-function-vuid", nil).
				AnyTimes()

			mockSNAPClient.EXPECT().
				ExposeMemosDevice(gomock.Any(), gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ snapstoragev1.VolumeAttachmentStatusDPU, spec snapstoragev1.VolumeAttachmentSpec,
					_ map[string]string) (int, string, string, string, int32, error) {
					mockMu.Lock()
					defer mockMu.Unlock()
					exposedSpec = spec
					pciController, _ := snapstoragev1.ParsePCIControllers(spec.PCIControllers)
					if pciController == 0 {
						pciController = testSNAPPickedPCIController
					}
					return 1, testPCIAddr, "test-uuid", "test-function-vuid", pciController, nil
				}).
				AnyTimes()

			mockSNAPClient.EXPECT().
				DestroyMemosDevice(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
				Return(nil).
				AnyTimes()
		} else {
			mockSNAPClient.EXPECT().
				ExposeFSDevice(gomock.Any(), gomock.Any(), gomock.Any()).
				Return("test-tag", testPCIAddr, "test-function-vuid", nil).
				AnyTimes()

			mockSNAPClient.EXPECT().
				GetFSFuncVUID(testPCIAddr).
				Return("test-function-vuid", nil).
				AnyTimes()
		}
		// Mock detachment calls
		mockPluginClient.EXPECT().
			DeleteDevice(gomock.Any(), gomock.Any()).
			DoAndReturn(func(context.Context, *pb.DeleteDeviceRequest, ...grpc.CallOption) (*pb.DeleteDeviceResponse, error) {
				mockMu.Lock()
				defer mockMu.Unlock()
				teardownCalls++
				return &pb.DeleteDeviceResponse{}, nil
			}).
			AnyTimes()

		mockSNAPClient.EXPECT().
			DestroyBlockDevice(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(deviceName string, nsid int, pciAddr, funcVUID string, hotplug bool) error {
				mockMu.Lock()
				defer mockMu.Unlock()
				destroyedBlockDevice = destroyBlockDeviceArgs{deviceName: deviceName, nsid: nsid, pciAddr: pciAddr,
					funcVUID: funcVUID, hotplug: hotplug}
				teardownCalls++
				return nil
			}).
			AnyTimes()

		mockSNAPClient.EXPECT().
			Close().
			Return(nil).
			AnyTimes()
	}

	Context("When VolumeAttachment is created", func() {
		It("should skip reconciliation if NodeName doesn't match", func() {
			By("Creating VolumeAttachment with different NodeName")
			volumeAttachment = getVolumeAttachment(true, false)
			volumeAttachment.Spec.NodeName = "different-node"
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying finalizer is not added and VolumeAttachment is not attached")
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(controllerutil.ContainsFinalizer(volumeAttachment, dpuFinalizer)).To(BeFalse())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeFalse())
			}, testConsistentlyTimeout, testInterval).Should(Succeed())
		})

		It("should skip attachment if storageAttached is false", func() {
			By("Creating VolumeAttachment with storageAttached=false")
			volumeAttachment = getVolumeAttachment(false, false)
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying finalizer is not added and VolumeAttachment is not attached")
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(controllerutil.ContainsFinalizer(volumeAttachment, dpuFinalizer)).To(BeFalse())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeFalse())
			}, testConsistentlyTimeout, testInterval).Should(Succeed())
		})
	})

	Context("When handling attachment with Volume reference", func() {
		It("should successfully attach a block volume", func() {
			By("Setting up mock expectations for block volume")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating VolumeAttachment with storageAttached=true")
			volumeAttachment = getVolumeAttachment(true, false)
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying VolumeAttachment gets attached")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(controllerutil.ContainsFinalizer(volumeAttachment, dpuFinalizer)).To(BeTrue())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).NotTo(BeEmpty())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].DeviceName).NotTo(BeEmpty())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).To(HaveLen(1))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].PCIController).To(Equal(ptr.To(testSNAPPickedPCIController)))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].PCIDeviceAddress).NotTo(BeEmpty())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].FuncVUID).To(Equal("test-function-vuid"))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].BdevAttrs).To(Equal(snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"}))
				primary := volumeAttachment.Status.DPU.PCIDevices[0]
				g.Expect(volumeAttachment.Status.DPU.LegacyPCIDevice()).To(Equal(snapstoragev1.PCIDevice{
					PCIDeviceAddress: primary.PCIDeviceAddress,
					DeviceName:       primary.DeviceName,
					FuncVUID:         primary.FuncVUID,
					BdevAttrs:        primary.BdevAttrs,
				}), "the deprecated fields mirror the primary entry")
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should pass pciControllers to SNAP and record pciDevices", func() {
			By("Setting up mock expectations for block volume")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating VolumeAttachment with pciControllers=1")
			volumeAttachment = getVolumeAttachment(true, false)
			volumeAttachment.Spec.PCIControllers = []int32{1}
			volumeAttachment.Spec.Parameters = map[string]string{"key1": "value1"}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying the attachment records the PCI device per controller")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
				g.Expect(lastExposedSpec().PCIControllers).To(Equal([]int32{1}))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).To(HaveLen(1))
				device := volumeAttachment.Status.DPU.PCIDevices[0]
				g.Expect(device.PCIController).To(Equal(ptr.To[int32](1)))
				g.Expect(device.FuncType).To(Equal(snapstoragev1.FunctionTypeVF))
				g.Expect(device.HotplugFunc).To(Equal(ptr.To(false)))
				g.Expect(device.PCIDeviceAddress).To(Equal(testPCIAddr))
				g.Expect(device.FuncVUID).To(Equal("test-function-vuid"))
				g.Expect(device.Parameters).To(Equal(map[string]string{"key1": "value1"}))
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should refuse a device already attached by another VolumeAttachment", func() {
			By("Setting up mock expectations for block volume")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Attaching the first VolumeAttachment")
			volumeAttachment = getVolumeAttachment(true, false)
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
			}, testTimeout, testInterval).Should(Succeed())

			By("Creating a second VolumeAttachment that the plugin maps to the same device")
			second := getVolumeAttachment(true, false)
			second.Name = testVolumeAttName + "-second"
			createVolumeAttachment(second)
			cleanupObjects = append(cleanupObjects, second)

			By("Verifying the second attachment is refused without exposing anything")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(second), second)).NotTo(HaveOccurred())
				g.Expect(second.Status.Message).To(ContainSubstring("already attached by VolumeAttachment"))
				g.Expect(second.Status.Message).To(ContainSubstring(volumeAttachment.Name))
			}, testTimeout, testInterval).Should(Succeed())
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(second), second)).NotTo(HaveOccurred())
				g.Expect(second.Status.DPU.Attached).To(BeFalse())
				g.Expect(second.Status.DPU.PCIDevices).To(BeEmpty())
			}, testConsistentlyTimeout, testInterval).Should(Succeed())
		})

		It("should reject pciControllers for a filesystem volume", func() {
			By("Setting up mock expectations for filesystem volume")
			setupMockExpectations(corev1.PersistentVolumeFilesystem)

			By("Creating Volume with filesystem mode")
			volume = getVolume(corev1.PersistentVolumeFilesystem)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating VolumeAttachment with pciControllers=2")
			volumeAttachment = getVolumeAttachment(true, false)
			volumeAttachment.Spec.PCIControllers = []int32{2}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying the attachment reports the error and is not attached")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(volumeAttachment.Status.Message).To(ContainSubstring("pciControllers"))
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeFalse())
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should attach a block volume with blocktype kv via MEMOS", func() {
			By("Setting up mock expectations for MEMOS")
			mockIdentityClient.EXPECT().
				GetPluginInfo(gomock.Any(), gomock.Any()).
				Return(&pb.GetPluginInfoResponse{
					Name:          testPluginName,
					VendorVersion: "1.0.0",
				}, nil).
				AnyTimes()
			mockIdentityClient.EXPECT().
				Probe(gomock.Any(), gomock.Any()).
				Return(&pb.ProbeResponse{Ready: &wrapperspb.BoolValue{Value: true}}, nil).
				AnyTimes()
			mockPluginClient.EXPECT().
				StoragePluginGetCapabilities(gomock.Any(), gomock.Any()).
				Return(&pb.StoragePluginGetCapabilitiesResponse{
					Capabilities: []*pb.StoragePluginServiceCapability{
						{Type: &pb.StoragePluginServiceCapability_Rpc{
							Rpc: &pb.StoragePluginServiceCapability_RPC{
								Type: pb.StoragePluginServiceCapability_RPC_TYPE_CREATE_DELETE_BLOCK_DEVICE,
							},
						}},
					},
				}, nil).
				AnyTimes()
			mockPluginClient.EXPECT().
				GetSNAPProvider(gomock.Any(), gomock.Any()).
				Return(&pb.GetSNAPProviderResponse{ProviderName: testProviderName}, nil).
				AnyTimes()
			mockPluginClient.EXPECT().
				CreateDevice(gomock.Any(), gomock.Any()).
				Return(&pb.CreateDeviceResponse{DeviceName: testDeviceName}, nil).
				AnyTimes()
			mockPluginClient.EXPECT().
				GetDevice(gomock.Any(), gomock.Any()).
				Return(&pb.GetDeviceResponse{VolumeMode: string(corev1.PersistentVolumeBlock)}, nil).
				AnyTimes()
			mockSNAPClient.EXPECT().
				ExposeMemosDevice(gomock.Any(), gomock.Any(), gomock.Any()).
				Return(1, testPCIAddr, "test-uuid", "test-function-vuid", int32(0), nil).
				AnyTimes()
			mockSNAPClient.EXPECT().
				GetMemosFuncVUID(testPCIAddr, gomock.Any()).
				Return("test-function-vuid", nil).
				AnyTimes()
			mockSNAPClient.EXPECT().
				Close().
				Return(nil).
				AnyTimes()

			By("Creating Volume with volumeMode Block and blocktype kv")
			volume = getVolume(corev1.PersistentVolumeBlock)
			volume.Spec.StorageParameters = map[string]string{
				snapstoragev1.ParamBlockType: snapstoragev1.BlockTypeKV,
			}
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating VolumeAttachment with storageAttached=true")
			volumeAttachment = getVolumeAttachment(true, false)
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying VolumeAttachment gets attached through MEMOS")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(controllerutil.ContainsFinalizer(volumeAttachment, dpuFinalizer)).To(BeTrue())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).NotTo(BeEmpty())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].DeviceName).NotTo(BeEmpty())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).To(HaveLen(1))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].PCIController).To(Equal(ptr.To[int32](0)))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].PCIDeviceAddress).To(Equal(testPCIAddr))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].FuncVUID).To(Equal("test-function-vuid"))
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should successfully attach a filesystem volume", func() {
			By("Setting up mock expectations for filesystem volume")
			setupMockExpectations(corev1.PersistentVolumeFilesystem)

			By("Creating Volume with filesystem mode")
			volume = getVolume(corev1.PersistentVolumeFilesystem)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating VolumeAttachment with storageAttached=true")
			volumeAttachment = getVolumeAttachment(true, false)
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying VolumeAttachment gets attached")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(controllerutil.ContainsFinalizer(volumeAttachment, dpuFinalizer)).To(BeTrue())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).NotTo(BeEmpty())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].DeviceName).NotTo(BeEmpty())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].FSdevAttrs.FilesystemTag).To(Equal("test-tag"))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).To(HaveLen(1))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].PCIController).To(Equal(ptr.To[int32](0)))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].PCIDeviceAddress).NotTo(BeEmpty())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].FuncVUID).To(Equal("test-function-vuid"))
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should backfill FuncVUID on an attachment exposed before the field existed", func() {
			By("Setting up mock expectations for block volume")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating an attached VolumeAttachment without FuncVUID")
			volumeAttachment = getVolumeAttachment(true, true)
			volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{{PCIController: ptr.To[int32](1), FuncType: snapstoragev1.FunctionTypeVF,
				HotplugFunc: ptr.To(false), PCIDeviceAddress: testPCIAddr, DeviceName: testDeviceName,
				BdevAttrs: snapstoragev1.BdevAttrs{NVMeNsID: 1}}}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying FuncVUID is filled in without re-exposing the device")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).To(HaveLen(1))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].FuncVUID).To(Equal("test-function-vuid"))
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].DeviceName).To(Equal(testDeviceName))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].PCIDeviceAddress).To(Equal(testPCIAddr))
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should keep an attachment attached when the device lookup fails transiently", func() {
			By("Setting up mock expectations with an unavailable plugin")
			setupMockExpectations(corev1.PersistentVolumeBlock)
			setGetDeviceErr(status.Error(codes.Unavailable, "plugin unavailable"))

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating an attached VolumeAttachment")
			volumeAttachment = getVolumeAttachment(true, true)
			volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{{PCIController: ptr.To[int32](0), FuncType: snapstoragev1.FunctionTypeVF,
				HotplugFunc: ptr.To(false), PCIDeviceAddress: testPCIAddr, DeviceName: testDeviceName, FuncVUID: "test-function-vuid",
				BdevAttrs: snapstoragev1.BdevAttrs{NVMeNsID: 1}}}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying the attachment is neither marked detached nor exposed again")
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
				g.Expect(lastExposedSpec().NodeName).To(BeEmpty())
			}, testConsistentlyTimeout, testInterval).Should(Succeed())
		})

		It("should expose the device again when the plugin reports it is gone", func() {
			By("Setting up mock expectations with a missing device")
			setupMockExpectations(corev1.PersistentVolumeBlock)
			setGetDeviceErr(status.Error(codes.NotFound, "device not found"))

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating an attached VolumeAttachment")
			volumeAttachment = getVolumeAttachment(true, true)
			volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{{PCIController: ptr.To[int32](0), FuncType: snapstoragev1.FunctionTypeVF,
				HotplugFunc: ptr.To(false), PCIDeviceAddress: testPCIAddr, DeviceName: testDeviceName, FuncVUID: "test-function-vuid",
				BdevAttrs: snapstoragev1.BdevAttrs{NVMeNsID: 1}}}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying the device is exposed again")
			Eventually(func(g Gomega) {
				g.Expect(lastExposedSpec().NodeName).To(Equal(testNodeName))
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should copy a status written by an older node driver into pciDevices", func() {
			By("Setting up mock expectations for block volume")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating an attached VolumeAttachment with only the deprecated status fields")
			volumeAttachment = getVolumeAttachment(true, true)
			volumeAttachment.Status.DPU.PCIDeviceAddress = testPCIAddr                                          //nolint:staticcheck
			volumeAttachment.Status.DPU.DeviceName = testDeviceName                                             //nolint:staticcheck
			volumeAttachment.Status.DPU.FuncVUID = "legacy-function-vuid"                                       //nolint:staticcheck
			volumeAttachment.Status.DPU.BdevAttrs = snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"} //nolint:staticcheck
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying the device is copied into pciDevices without re-exposing it and the deprecated fields are kept")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				dpuStatus := volumeAttachment.Status.DPU
				g.Expect(dpuStatus.LegacyPCIDevice()).To(Equal(snapstoragev1.PCIDevice{
					PCIDeviceAddress: testPCIAddr,
					DeviceName:       testDeviceName,
					FuncVUID:         "legacy-function-vuid",
					BdevAttrs:        snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"},
				}))
				g.Expect(dpuStatus.Attached).To(BeTrue())
				g.Expect(dpuStatus.PCIDevices).To(ConsistOf(snapstoragev1.PCIDevice{
					PCIController:    ptr.To[int32](0),
					FuncType:         snapstoragev1.FunctionTypeVF,
					HotplugFunc:      ptr.To(false),
					PCIDeviceAddress: testPCIAddr,
					DeviceName:       testDeviceName,
					FuncVUID:         "legacy-function-vuid",
					BdevAttrs:        snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"},
				}))
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should keep pciDevices and rewrite stale deprecated fields from it", func() {
			By("Setting up mock expectations for block volume")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating an attached VolumeAttachment with pciDevices and stale deprecated fields")
			recorded := snapstoragev1.PCIDevice{
				PCIController:    ptr.To[int32](1),
				FuncType:         snapstoragev1.FunctionTypeVF,
				HotplugFunc:      ptr.To(false),
				PCIDeviceAddress: testPCIAddr,
				DeviceName:       testDeviceName,
				FuncVUID:         "test-function-vuid",
				BdevAttrs:        snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"},
			}
			volumeAttachment = getVolumeAttachment(true, true)
			volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{recorded}
			volumeAttachment.Status.DPU.PCIDeviceAddress = "00:04.0"                     //nolint:staticcheck
			volumeAttachment.Status.DPU.DeviceName = "legacy-device"                     //nolint:staticcheck
			volumeAttachment.Status.DPU.FuncVUID = "legacy-function-vuid"                //nolint:staticcheck
			volumeAttachment.Status.DPU.BdevAttrs = snapstoragev1.BdevAttrs{NVMeNsID: 2} //nolint:staticcheck
			Expect(volumeAttachment.Status.DPU.PrimaryPCIDevice()).To(Equal(recorded))
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying pciDevices is unchanged and the deprecated fields mirror it")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				dpuStatus := volumeAttachment.Status.DPU
				g.Expect(dpuStatus.LegacyPCIDevice()).To(Equal(snapstoragev1.PCIDevice{
					PCIDeviceAddress: testPCIAddr,
					DeviceName:       testDeviceName,
					FuncVUID:         "test-function-vuid",
					BdevAttrs:        snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"},
				}))
				g.Expect(dpuStatus.PCIDevices).To(ConsistOf(recorded))
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should backfill FuncVUID for a MEMOS attachment from the SNAP5 function list", func() {
			By("Setting up mock expectations for MEMOS")
			mockIdentityClient.EXPECT().
				GetPluginInfo(gomock.Any(), gomock.Any()).
				Return(&pb.GetPluginInfoResponse{
					Name:          testPluginName,
					VendorVersion: "1.0.0",
				}, nil).
				AnyTimes()
			mockIdentityClient.EXPECT().
				Probe(gomock.Any(), gomock.Any()).
				Return(&pb.ProbeResponse{Ready: &wrapperspb.BoolValue{Value: true}}, nil).
				AnyTimes()
			mockPluginClient.EXPECT().
				GetSNAPProvider(gomock.Any(), gomock.Any()).
				Return(&pb.GetSNAPProviderResponse{ProviderName: testProviderName}, nil).
				AnyTimes()
			mockPluginClient.EXPECT().
				GetDevice(gomock.Any(), gomock.Any()).
				Return(&pb.GetDeviceResponse{VolumeMode: string(corev1.PersistentVolumeBlock)}, nil).
				AnyTimes()
			mockSNAPClient.EXPECT().
				GetMemosFuncVUID(testPCIAddr, gomock.Any()).
				Return("test-function-vuid", nil).
				AnyTimes()
			mockSNAPClient.EXPECT().
				Close().
				Return(nil).
				AnyTimes()

			By("Creating Volume with volumeMode Block and blocktype kv")
			volume = getVolume(corev1.PersistentVolumeBlock)
			volume.Spec.StorageParameters = map[string]string{
				snapstoragev1.ParamBlockType: snapstoragev1.BlockTypeKV,
			}
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating an attached VolumeAttachment without FuncVUID")
			volumeAttachment = getVolumeAttachment(true, true)
			volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{{PCIController: ptr.To[int32](0), FuncType: snapstoragev1.FunctionTypeVF,
				HotplugFunc: ptr.To(false), PCIDeviceAddress: testPCIAddr, DeviceName: testDeviceName,
				BdevAttrs: snapstoragev1.BdevAttrs{NVMeNsID: 1}}}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying FuncVUID is filled from doca_nvme_get_emulation_functions")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).To(HaveLen(1))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].FuncVUID).To(Equal("test-function-vuid"))
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should not attach if Volume is not found", func() {
			By("Creating VolumeAttachment without corresponding Volume")
			volumeAttachment = getVolumeAttachment(true, false)
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying VolumeAttachment is not attached")
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeFalse())
			}, testConsistentlyTimeout, testInterval).Should(Succeed())
		})
	})

	Context("When handling socket direct (pciControllers)", func() {
		It("should reject pciControllers other than a single 1 or 2", func() {
			for _, value := range [][]int32{{0}, {3}, {-1}, {1, 2}, {2, 1}, {1, 1}} {
				volumeAttachment = getVolumeAttachment(true, false)
				volumeAttachment.Spec.PCIControllers = value
				err := k8sClient.Create(testCtx, volumeAttachment)
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "pciControllers %v: got %v", value, err)
			}
		})

		It("should reject changing pciControllers", func() {
			By("Creating VolumeAttachment with pciControllers=1")
			volumeAttachment = getVolumeAttachment(false, false)
			volumeAttachment.Spec.PCIControllers = []int32{1}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Updating pciControllers to 2")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				volumeAttachment.Spec.PCIControllers = []int32{2}
				err := k8sClient.Update(testCtx, volumeAttachment)
				g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
				g.Expect(err.Error()).To(ContainSubstring("pciControllers field is immutable"))
			}, testTimeout, testInterval).Should(Succeed())
		})

		DescribeTable("should reject adding or removing pciControllers",
			func(created, updated []int32) {
				volumeAttachment = getVolumeAttachment(false, false)
				volumeAttachment.Spec.PCIControllers = created
				createVolumeAttachment(volumeAttachment)
				cleanupObjects = append(cleanupObjects, volumeAttachment)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
					volumeAttachment.Spec.PCIControllers = updated
					err := k8sClient.Update(testCtx, volumeAttachment)
					g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
					g.Expect(err.Error()).To(ContainSubstring("pciControllers field is immutable"))
				}, testTimeout, testInterval).Should(Succeed())
			},
			Entry("adding a controller", nil, []int32{1}),
			Entry("removing the controller", []int32{2}, nil),
		)

		It("should accept an empty pciControllers list in place of an omitted one", func() {
			volumeAttachment = getVolumeAttachment(false, false)
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			Expect(k8sClient.Patch(testCtx, volumeAttachment,
				client.RawPatch(types.MergePatchType, []byte(`{"spec":{"pciControllers":[]}}`)))).To(Succeed())
		})

		It("should reject a status pciController above 2", func() {
			volumeAttachment = getVolumeAttachment(false, false)
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{{PCIController: ptr.To[int32](3), FuncType: snapstoragev1.FunctionTypeVF,
					HotplugFunc: ptr.To(false), PCIDeviceAddress: testPCIAddr}}
				err := k8sClient.Status().Update(testCtx, volumeAttachment)
				g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should reject a status pciDevices entry without pciController", func() {
			volumeAttachment = getVolumeAttachment(false, false)
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{{FuncType: snapstoragev1.FunctionTypeVF,
					HotplugFunc: ptr.To(false), PCIDeviceAddress: testPCIAddr}}
				err := k8sClient.Status().Update(testCtx, volumeAttachment)
				g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
				g.Expect(err.Error()).To(ContainSubstring("pciController: Required value"))
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should reject a status pciDevices entry with both bdevAttrs and fsdevAttrs", func() {
			volumeAttachment = getVolumeAttachment(false, false)
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{{
					PCIController: ptr.To[int32](1),
					FuncType:      snapstoragev1.FunctionTypeVF,
					HotplugFunc:   ptr.To(false),
					BdevAttrs:     snapstoragev1.BdevAttrs{NVMeNsID: 1},
					FSdevAttrs:    snapstoragev1.FSdevAttrs{FilesystemTag: "tag"},
				}}
				err := k8sClient.Status().Update(testCtx, volumeAttachment)
				g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
				g.Expect(err.Error()).To(ContainSubstring("bdevAttrs and fsdevAttrs are mutually exclusive"))
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should reject an attached volume whose pciDevices entry has neither bdevAttrs nor fsdevAttrs", func() {
			volumeAttachment = getVolumeAttachment(false, false)
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			partial := snapstoragev1.PCIDevice{PCIController: ptr.To[int32](1), FuncType: snapstoragev1.FunctionTypeVF,
				HotplugFunc: ptr.To(false), DeviceName: testDeviceName}

			By("Accepting the partial entry while the volume is not attached")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{partial}
				g.Expect(k8sClient.Status().Update(testCtx, volumeAttachment)).To(Succeed())
			}, testTimeout, testInterval).Should(Succeed())

			By("Rejecting it once the volume is marked attached")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{partial}
				volumeAttachment.Status.DPU.Attached = true
				err := k8sClient.Status().Update(testCtx, volumeAttachment)
				g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
				g.Expect(err.Error()).To(ContainSubstring("must set exactly one of bdevAttrs and fsdevAttrs"))
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should attach a hotplug PF on PCI controller 2", func() {
			By("Setting up mock expectations for block volume")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating a hotplug PF VolumeAttachment with pciControllers=2")
			volumeAttachment = getVolumeAttachment(true, false)
			volumeAttachment.Spec.PCIControllers = []int32{2}
			volumeAttachment.Spec.FunctionTypeConfig = snapstoragev1.FunctionTypeConfig{
				FunctionType:    snapstoragev1.FunctionTypePF,
				HotplugFunction: true,
			}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying the single pciDevices entry describes the function on controller 2")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
				g.Expect(lastExposedSpec().PCIControllers).To(Equal([]int32{2}))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).To(Equal([]snapstoragev1.PCIDevice{{
					PCIController:    ptr.To[int32](2),
					FuncType:         snapstoragev1.FunctionTypePF,
					HotplugFunc:      ptr.To(true),
					PCIDeviceAddress: testPCIAddr,
					DeviceName:       testDeviceName,
					FuncVUID:         "test-function-vuid",
					BdevAttrs:        snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"},
				}}))
				g.Expect(volumeAttachment.Status.Message).To(BeEmpty())
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should attach a MEMOS (blocktype kv) volume on the requested PCI controller", func() {
			By("Setting up mock expectations")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume with volumeMode Block and blocktype kv")
			volume = getVolume(corev1.PersistentVolumeBlock)
			volume.Spec.StorageParameters = map[string]string{
				snapstoragev1.ParamBlockType: snapstoragev1.BlockTypeKV,
			}
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating VolumeAttachment with pciControllers=1")
			volumeAttachment = getVolumeAttachment(true, false)
			volumeAttachment.Spec.PCIControllers = []int32{1}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying the volume is exposed on PCI controller 1")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).To(HaveLen(1))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].PCIController).To(Equal(ptr.To[int32](1)))
				g.Expect(volumeAttachment.Status.Message).To(BeEmpty())
			}, testTimeout, testInterval).Should(Succeed())
			Expect(lastExposedSpec().PCIControllers).To(Equal([]int32{1}))
		})

		It("should accept pciControllers only for NVMe block and KV volumes", func() {
			block := corev1.PersistentVolumeBlock
			filesystem := corev1.PersistentVolumeFilesystem
			Expect(validatePCIControllers([]int32{1}, &block, nil)).To(Succeed())
			Expect(validatePCIControllers([]int32{2}, &block, map[string]string{
				snapstoragev1.ParamBlockType: snapstoragev1.BlockTypeNVMe,
			})).To(Succeed())
			Expect(validatePCIControllers([]int32{2}, &block, map[string]string{
				snapstoragev1.ParamBlockType: snapstoragev1.BlockTypeKV,
			})).To(Succeed())
			Expect(validatePCIControllers([]int32{1}, &block, map[string]string{
				snapstoragev1.ParamBlockType: snapstoragev1.BlockTypeVirtio,
			})).To(MatchError(ContainSubstring("only supported for NVMe block and KV volumes")))
			Expect(validatePCIControllers([]int32{1}, &block, map[string]string{
				snapstoragev1.ParamBlockTypeCSIKey: snapstoragev1.BlockTypeVirtio,
			})).To(MatchError(ContainSubstring("only supported for NVMe block and KV volumes")))
			Expect(validatePCIControllers([]int32{1}, &filesystem, nil)).
				To(MatchError(ContainSubstring("only supported for NVMe block and KV volumes")))
			Expect(validatePCIControllers(nil, &block, map[string]string{
				snapstoragev1.ParamBlockType: snapstoragev1.BlockTypeVirtio,
			})).To(Succeed())
		})

		It("should record what a failed expose reported and attach on retry", func() {
			By("Setting up mock expectations with a failing expose")
			setupMockExpectations(corev1.PersistentVolumeBlock)
			setExposeBlockErr(errors.New("failed to create controller"))

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating VolumeAttachment with pciControllers=1")
			volumeAttachment = getVolumeAttachment(true, false)
			volumeAttachment.Spec.PCIControllers = []int32{1}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying the failed attempt keeps the function VUID and namespace for the retry")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				g.Expect(volumeAttachment.Status.Message).To(ContainSubstring("failed to create controller"))
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeFalse())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).To(HaveLen(1))
				device := volumeAttachment.Status.DPU.PCIDevices[0]
				g.Expect(device.PCIController).To(Equal(ptr.To[int32](0)))
				g.Expect(device.PCIDeviceAddress).To(BeEmpty())
				g.Expect(device.FuncVUID).To(Equal("test-function-vuid"))
				g.Expect(device.BdevAttrs).To(Equal(snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"}))
			}, testTimeout, testInterval).Should(Succeed())

			By("Letting the next expose succeed")
			setExposeBlockErr(nil)

			By("Verifying the retry attaches and fills in the PCI address")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
				g.Expect(volumeAttachment.Status.Message).To(BeEmpty())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).To(HaveLen(1))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].PCIController).To(Equal(ptr.To[int32](1)))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].PCIDeviceAddress).To(Equal(testPCIAddr))
				g.Expect(volumeAttachment.Status.DPU.PCIDevices[0].FuncVUID).To(Equal("test-function-vuid"))
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should report a PCI link mismatch once and not retry it", func() {
			By("Setting up mock expectations with an expose on the wrong PCI link")
			setupMockExpectations(corev1.PersistentVolumeBlock)
			setExposeBlockErr(fmt.Errorf("failed to create controller: %w", rpcclient.ErrPCILinkMismatch))

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating VolumeAttachment with pciControllers=2")
			volumeAttachment = getVolumeAttachment(true, false)
			volumeAttachment.Spec.PCIControllers = []int32{2}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying the mismatch is reported")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				g.Expect(volumeAttachment.Status.Message).To(ContainSubstring(rpcclient.ErrPCILinkMismatch.Error()))
			}, testTimeout, testInterval).Should(Succeed())
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeFalse())
			}, testConsistentlyTimeout, testInterval).Should(Succeed())

			By("Verifying no retry reaches an expose that would now succeed")
			setExposeBlockErr(nil)
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeFalse())
				g.Expect(volumeAttachment.Status.Message).To(ContainSubstring(rpcclient.ErrPCILinkMismatch.Error()))
			}, testConsistentlyTimeout, testInterval).Should(Succeed())
		})

		It("should detach a socket-direct volume using the recorded pciDevices entry", func() {
			By("Setting up mock expectations for block volume")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume with block mode")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating a hotplug VolumeAttachment with pciControllers=2")
			volumeAttachment = getVolumeAttachment(true, false)
			volumeAttachment.Spec.PCIControllers = []int32{2}
			volumeAttachment.Spec.FunctionTypeConfig = snapstoragev1.FunctionTypeConfig{
				FunctionType:    snapstoragev1.FunctionTypePF,
				HotplugFunction: true,
			}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeTrue())
			}, testTimeout, testInterval).Should(Succeed())

			By("Deleting VolumeAttachment to trigger detachment")
			Expect(k8sClient.Delete(testCtx, volumeAttachment)).To(Succeed())

			By("Verifying SNAP is asked to destroy the recorded device")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}, testTimeout, testInterval).Should(Succeed())
			Expect(lastDestroyedBlockDevice()).To(Equal(destroyBlockDeviceArgs{
				deviceName: testDeviceName,
				nsid:       1,
				pciAddr:    testPCIAddr,
				funcVUID:   "test-function-vuid",
				hotplug:    true,
			}))
		})
	})

	Context("When handling detachment", func() {
		It("should successfully detach a volume", func() {
			By("Setting up mock expectations for detachment")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating attached VolumeAttachment")
			volumeAttachment = getVolumeAttachment(true, true)
			volumeAttachment.Finalizers = []string{dpuFinalizer}
			createVolumeAttachment(volumeAttachment)

			// Update status fields separately using Eventually for retry logic
			Eventually(func() error {
				// Get obj object to avoid stale resourceVersion
				obj := &snapstoragev1.VolumeAttachment{}
				if err := k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), obj); err != nil {
					return err
				}
				// Update status fields
				obj.Status.StorageAttached = true
				obj.Status.DPU.Attached = true
				obj.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{{
					PCIController:    ptr.To[int32](1),
					FuncType:         snapstoragev1.FunctionTypeVF,
					HotplugFunc:      ptr.To(false),
					PCIDeviceAddress: testPCIAddr,
					DeviceName:       testDeviceName,
					BdevAttrs: snapstoragev1.BdevAttrs{
						NVMeNsID: 1,
						NVMeUUID: "test-uuid",
					},
				}}
				return k8sClient.Status().Update(testCtx, obj)
			}, testTimeout, testInterval).Should(Succeed())
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Deleting VolumeAttachment to trigger detachment")
			Expect(k8sClient.Delete(testCtx, volumeAttachment)).To(Succeed())

			By("Verifying VolumeAttachment is detached and finalizer removed")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)
				g.Expect(err).To(HaveOccurred())
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}, testTimeout, testInterval).Should(Succeed())
		})

		It("should detach a volume recorded only in the deprecated status fields", func() {
			By("Setting up mock expectations for detachment")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating a VolumeAttachment attached by an older node driver")
			volumeAttachment = getVolumeAttachment(true, true)
			volumeAttachment.Finalizers = []string{dpuFinalizer}
			volumeAttachment.Status.DPU.PCIDeviceAddress = testPCIAddr                                          //nolint:staticcheck
			volumeAttachment.Status.DPU.DeviceName = testDeviceName                                             //nolint:staticcheck
			volumeAttachment.Status.DPU.FuncVUID = "legacy-function-vuid"                                       //nolint:staticcheck
			volumeAttachment.Status.DPU.BdevAttrs = snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"} //nolint:staticcheck
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Deleting VolumeAttachment to trigger detachment")
			Expect(k8sClient.Delete(testCtx, volumeAttachment)).To(Succeed())

			By("Verifying SNAP is asked to destroy the recorded device")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}, testTimeout, testInterval).Should(Succeed())
			Expect(lastDestroyedBlockDevice()).To(Equal(destroyBlockDeviceArgs{
				deviceName: testDeviceName,
				nsid:       1,
				pciAddr:    testPCIAddr,
				funcVUID:   "legacy-function-vuid",
			}))
		})

		It("should clear the recorded device when detachment completes", func() {
			By("Setting up mock expectations for detachment")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating an attached VolumeAttachment that a second finalizer keeps after detachment")
			volumeAttachment = getVolumeAttachment(true, true)
			volumeAttachment.Finalizers = []string{dpuFinalizer, testHoldFinalizer}
			volumeAttachment.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{{
				PCIController:    ptr.To[int32](1),
				FuncType:         snapstoragev1.FunctionTypeVF,
				HotplugFunc:      ptr.To(false),
				PCIDeviceAddress: testPCIAddr,
				DeviceName:       testDeviceName,
				FuncVUID:         "test-function-vuid",
				BdevAttrs:        snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"},
			}}
			createVolumeAttachment(volumeAttachment)
			// Runs after AfterEach has stopped the manager, so both finalizers are
			// removed here; a later spec reuses the name.
			DeferCleanup(func() {
				key := client.ObjectKeyFromObject(volumeAttachment)
				Eventually(func(g Gomega) {
					held := &snapstoragev1.VolumeAttachment{}
					err := k8sClient.Get(testCtx, key, held)
					if apierrors.IsNotFound(err) {
						return
					}
					g.Expect(err).NotTo(HaveOccurred())
					held.Finalizers = nil
					g.Expect(k8sClient.Update(testCtx, held)).To(Succeed())
					if held.DeletionTimestamp == nil {
						g.Expect(k8sClient.Delete(testCtx, held)).To(Succeed())
					}
					g.Expect(apierrors.IsNotFound(k8sClient.Get(testCtx, key, held))).To(BeTrue())
				}, testTimeout, testInterval).Should(Succeed())
			})

			By("Deleting VolumeAttachment to trigger detachment")
			Expect(k8sClient.Delete(testCtx, volumeAttachment)).To(Succeed())

			By("Verifying the device record is cleared with attached and the finalizer removed")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).To(Succeed())
				g.Expect(volumeAttachment.Finalizers).To(Equal([]string{testHoldFinalizer}))
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeFalse())
				g.Expect(volumeAttachment.Status.DPU.PCIDevices).To(BeEmpty())
				g.Expect(volumeAttachment.Status.DPU.HasLegacyPCIDevice()).To(BeFalse())
			}, testTimeout, testInterval).Should(Succeed())
			Expect(getTeardownCalls()).To(Equal(2), "one DestroyBlockDevice and one DeleteDevice call")
		})

		It("should not tear down again when the device record was already cleared", func() {
			By("Setting up mock expectations for detachment")
			setupMockExpectations(corev1.PersistentVolumeBlock)

			By("Creating Volume")
			volume = getVolume(corev1.PersistentVolumeBlock)
			createVolume(volume)
			cleanupObjects = append(cleanupObjects, volume)

			By("Creating a VolumeAttachment as the detachment status write leaves it")
			volumeAttachment = getVolumeAttachment(false, false)
			volumeAttachment.Finalizers = []string{dpuFinalizer}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Deleting VolumeAttachment")
			Expect(k8sClient.Delete(testCtx, volumeAttachment)).To(Succeed())

			By("Verifying the finalizer is removed without touching SNAP or the plugin")
			Eventually(func(g Gomega) {
				err := k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}, testTimeout, testInterval).Should(Succeed())
			Expect(getTeardownCalls()).To(BeZero())
		})
	})

	Context("When VolumeAttachment has no VolumeRef", func() {
		It("should skip processing when VolumeRef is empty", func() {
			By("Creating VolumeAttachment without VolumeRef")
			volumeAttachment = getVolumeAttachment(true, false)
			volumeAttachment.Spec.Source.VolumeRef = &snapstoragev1.ObjectRef{
				Name: "", // Empty name
			}
			createVolumeAttachment(volumeAttachment)
			cleanupObjects = append(cleanupObjects, volumeAttachment)

			By("Verifying VolumeAttachment remains unattached")
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(testCtx, client.ObjectKeyFromObject(volumeAttachment), volumeAttachment)).NotTo(HaveOccurred())
				g.Expect(volumeAttachment.Status.DPU.Attached).To(BeFalse())
			}, testConsistentlyTimeout, testInterval).Should(Succeed())
		})
	})
})

var _ = Describe("Deprecated VolumeAttachment status fields", func() {
	DescribeTable("should be detected and cleared on their own",
		func(dpuStatus snapstoragev1.VolumeAttachmentStatusDPU) {
			Expect(dpuStatus.HasLegacyPCIDevice()).To(BeTrue())
			dpuStatus.ClearLegacyPCIDevice()
			Expect(dpuStatus.HasLegacyPCIDevice()).To(BeFalse())
		},
		Entry("pciDeviceAddress", snapstoragev1.VolumeAttachmentStatusDPU{PCIDeviceAddress: testPCIAddr}),                        //nolint:staticcheck
		Entry("deviceName", snapstoragev1.VolumeAttachmentStatusDPU{DeviceName: testDeviceName}),                                 //nolint:staticcheck
		Entry("funcVUID", snapstoragev1.VolumeAttachmentStatusDPU{FuncVUID: "legacy-function-vuid"}),                             //nolint:staticcheck
		Entry("bdevAttrs", snapstoragev1.VolumeAttachmentStatusDPU{BdevAttrs: snapstoragev1.BdevAttrs{NVMeNsID: 1}}),             //nolint:staticcheck
		Entry("fsdevAttrs", snapstoragev1.VolumeAttachmentStatusDPU{FSdevAttrs: snapstoragev1.FSdevAttrs{FilesystemTag: "tag"}}), //nolint:staticcheck
	)

	It("should not be reported for a status with only pciDevices", func() {
		dpuStatus := snapstoragev1.VolumeAttachmentStatusDPU{PCIDevices: []snapstoragev1.PCIDevice{{DeviceName: testDeviceName}}}
		Expect(dpuStatus.HasLegacyPCIDevice()).To(BeFalse())
	})

	It("should be synced from the primary pciDevices entry", func() {
		primary := snapstoragev1.PCIDevice{
			PCIController:    ptr.To[int32](1),
			PCIDeviceAddress: testPCIAddr,
			DeviceName:       testDeviceName,
			FuncVUID:         "test-function-vuid",
			BdevAttrs:        snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"},
		}
		dpuStatus := snapstoragev1.VolumeAttachmentStatusDPU{PCIDevices: []snapstoragev1.PCIDevice{primary}}
		dpuStatus.DeviceName = "stale-device" //nolint:staticcheck

		Expect(dpuStatus.SyncLegacyPCIDevice()).To(BeTrue())
		Expect(dpuStatus.LegacyPCIDevice()).To(Equal(snapstoragev1.PCIDevice{
			PCIDeviceAddress: testPCIAddr,
			DeviceName:       testDeviceName,
			FuncVUID:         "test-function-vuid",
			BdevAttrs:        snapstoragev1.BdevAttrs{NVMeNsID: 1, NVMeUUID: "test-uuid"},
		}))
		Expect(dpuStatus.SyncLegacyPCIDevice()).To(BeFalse(), "a second sync has nothing to change")
	})

	It("should be left unchanged by a sync without pciDevices", func() {
		dpuStatus := snapstoragev1.VolumeAttachmentStatusDPU{DeviceName: testDeviceName} //nolint:staticcheck
		Expect(dpuStatus.SyncLegacyPCIDevice()).To(BeFalse())
		Expect(dpuStatus.DeviceName).To(Equal(testDeviceName)) //nolint:staticcheck
	})

	It("should count a device recorded only in them as owned", func() {
		owner := &snapstoragev1.VolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "legacy-owner", Namespace: "default", UID: "owner-uid"},
			Spec:       snapstoragev1.VolumeAttachmentSpec{NodeName: testNodeName},
		}
		owner.Status.DPU.DeviceName = testDeviceName //nolint:staticcheck
		self := &snapstoragev1.VolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "default", UID: "self-uid"},
			Spec:       snapstoragev1.VolumeAttachmentSpec{NodeName: testNodeName},
		}
		r := &VolumeAttachmentReconciler{
			Client:   fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(owner, self).Build(),
			NodeName: testNodeName,
		}

		got, err := r.deviceOwner(context.Background(), self, testDeviceName)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("default/legacy-owner"))
	})

	It("should ignore them once pciDevices records another device", func() {
		owner := &snapstoragev1.VolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "migrated-owner", Namespace: "default", UID: "owner-uid"},
			Spec:       snapstoragev1.VolumeAttachmentSpec{NodeName: testNodeName},
		}
		owner.Status.DPU.PCIDevices = []snapstoragev1.PCIDevice{{PCIController: ptr.To[int32](0), DeviceName: "other-device"}}
		owner.Status.DPU.DeviceName = testDeviceName //nolint:staticcheck
		self := &snapstoragev1.VolumeAttachment{
			ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "default", UID: "self-uid"},
			Spec:       snapstoragev1.VolumeAttachmentSpec{NodeName: testNodeName},
		}
		r := &VolumeAttachmentReconciler{
			Client:   fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(owner, self).Build(),
			NodeName: testNodeName,
		}

		got, err := r.deviceOwner(context.Background(), self, testDeviceName)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty())
	})
})
