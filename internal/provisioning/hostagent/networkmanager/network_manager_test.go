//go:build linux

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

package networkmanager

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	hostagenttypes "github.com/nvidia/doca-platform/internal/provisioning/hostagent/service/types"
	hostutil "github.com/nvidia/doca-platform/internal/provisioning/hostagent/util"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func newTestNetworkManager(objects ...crclient.Object) *NetworkManager {
	scheme := runtime.NewScheme()
	utilruntime.Must(provisioningv1.AddToScheme(scheme))
	return NewNetworkManager(fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build())
}

func newDPUFlavor(namespace, name string, numOfVFs int) *provisioningv1.DPUFlavor {
	return &provisioningv1.DPUFlavor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: provisioningv1.DPUFlavorSpec{
			NVConfig: []provisioningv1.NVConfig{
				{Parameters: []string{fmt.Sprintf("NUM_OF_VFS=%d", numOfVFs)}},
			},
		},
	}
}

var _ = Describe("NetworkManager", func() {
	Context("NetworkManager.NewNetworkManager", Label("NewNetworkManager"), func() {
		It("should create NetworkManager with nil client", func() {
			nm := NewNetworkManager(nil)
			Expect(nm).NotTo(BeNil())
			Expect(nm.initialized).To(BeFalse())
			Expect(nm.devicesBySN).NotTo(BeNil())
			Expect(nm.reqs).NotTo(BeNil())
		})

		It("should initialize empty maps", func() {
			nm := NewNetworkManager(nil)
			Expect(nm.devicesBySN).To(BeEmpty())
			Expect(nm.reqs).To(BeEmpty())
		})
	})

	Context("NetworkManager.GetDevice", Label("GetDevice"), func() {
		It("should return false for non-existent device", func() {
			nm := NewNetworkManager(nil)
			_, found := nm.GetDevice("nonexistent-serial")
			Expect(found).To(BeFalse())
		})

		It("should return device when it exists", func() {
			nm := NewNetworkManager(nil)
			// Manually add a device for testing
			nm.devicesBySN["MT2334XZ0L"] = hostutil.Device{
				Address:      "0000:03:00",
				SerialNumber: "MT2334XZ0L",
				NumOfPFs:     2,
			}

			dev, found := nm.GetDevice("MT2334XZ0L")
			Expect(found).To(BeTrue())
			Expect(dev.Address).To(Equal("0000:03:00"))
			Expect(dev.SerialNumber).To(Equal("MT2334XZ0L"))
			Expect(dev.NumOfPFs).To(Equal(2))
		})

		It("should be thread-safe for concurrent reads", func() {
			nm := NewNetworkManager(nil)
			nm.devicesBySN["MT2334XZ0L"] = hostutil.Device{
				Address:      "0000:03:00",
				SerialNumber: "MT2334XZ0L",
			}

			// Multiple concurrent reads should not panic
			done := make(chan bool)
			for i := 0; i < 10; i++ {
				go func() {
					_, _ = nm.GetDevice("MT2334XZ0L")
					done <- true
				}()
			}
			for i := 0; i < 10; i++ {
				<-done
			}
		})
	})

	Context("NetworkManager.AddNetworkRequest", Label("AddNetworkRequest"), func() {
		It("should return error when not initialized", func() {
			nm := NewNetworkManager(nil)
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu",
					Namespace: "default",
					UID:       "test-uid",
				},
			}

			err := nm.AddNetworkRequest(dpu, nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("network manager is not initialized"))
		})

		It("should return error when DPU is nil", func() {
			nm := NewNetworkManager(nil)
			nm.initialized = true // Bypass initialization check

			err := nm.AddNetworkRequest(nil, nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("DPU is nil"))
		})

		It("should return nil when request already exists", func() {
			nm := newTestNetworkManager(newDPUFlavor("default", "test-flavor", 4))
			nm.initialized = true

			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu",
					Namespace: "default",
					UID:       "test-uid-123",
				},
				Spec: provisioningv1.DPUSpec{
					DPUFlavor: "test-flavor",
				},
			}

			// Pre-add the request
			nm.reqs["test-uid-123"] = NetworkRequest{
				UID:      "test-uid-123",
				NumOfVFs: 4,
			}

			// Should return nil since request already exists
			err := nm.AddNetworkRequest(dpu, nil)
			Expect(err).NotTo(HaveOccurred())
		})

		Context("vfCount override on existing request", func() {
			var (
				tempDir               string
				origNetworkRequestDir string
			)

			BeforeEach(func() {
				var err error
				tempDir, err = os.MkdirTemp("", "nm-vfcount-test-*")
				Expect(err).NotTo(HaveOccurred())
				origNetworkRequestDir = NetworkRequestDir
				NetworkRequestDir = tempDir
			})

			AfterEach(func() {
				NetworkRequestDir = origNetworkRequestDir
				_ = os.RemoveAll(tempDir)
			})

			It("should update VF count on existing request when vfCount is provided", func() {
				nm := NewNetworkManager(nil)
				nm.initialized = true

				dpu := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-dpu",
						Namespace: "default",
						UID:       "test-uid-vf-update",
					},
				}
				nm.reqs["test-uid-vf-update"] = NetworkRequest{
					UID:      "test-uid-vf-update",
					NumOfVFs: 4,
					DpuName:  "test-dpu",
				}

				vfCount := 8
				err := nm.AddNetworkRequest(dpu, &vfCount)
				Expect(err).NotTo(HaveOccurred())
				Expect(nm.reqs["test-uid-vf-update"].NumOfVFs).To(Equal(8))
			})

			It("should update VF count from DPUFlavor when vfCount is nil", func() {
				nm := newTestNetworkManager(newDPUFlavor("default", "test-flavor", 8))
				nm.initialized = true

				dpu := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-dpu",
						Namespace: "default",
						UID:       "test-uid-nil-vf",
					},
					Spec: provisioningv1.DPUSpec{
						DPUFlavor: "test-flavor",
					},
				}
				nm.reqs["test-uid-nil-vf"] = NetworkRequest{
					UID:      "test-uid-nil-vf",
					NumOfVFs: 4,
				}

				err := nm.AddNetworkRequest(dpu, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(nm.reqs["test-uid-nil-vf"].NumOfVFs).To(Equal(8))
			})

			It("should not update VF count when vfCount is zero", func() {
				nm := NewNetworkManager(nil)
				nm.initialized = true

				dpu := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-dpu",
						Namespace: "default",
						UID:       "test-uid-zero-vf",
					},
				}
				nm.reqs["test-uid-zero-vf"] = NetworkRequest{
					UID:      "test-uid-zero-vf",
					NumOfVFs: 4,
				}

				vfCount := 0
				err := nm.AddNetworkRequest(dpu, &vfCount)
				Expect(err).NotTo(HaveOccurred())
				Expect(nm.reqs["test-uid-zero-vf"].NumOfVFs).To(Equal(4))
			})

			It("should not update VF count when it matches existing", func() {
				nm := NewNetworkManager(nil)
				nm.initialized = true

				dpu := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-dpu",
						Namespace: "default",
						UID:       "test-uid-same-vf",
					},
				}
				nm.reqs["test-uid-same-vf"] = NetworkRequest{
					UID:      "test-uid-same-vf",
					NumOfVFs: 4,
				}

				vfCount := 4
				err := nm.AddNetworkRequest(dpu, &vfCount)
				Expect(err).NotTo(HaveOccurred())
				Expect(nm.reqs["test-uid-same-vf"].NumOfVFs).To(Equal(4))
			})
		})

		It("should return error when device not found by serial number", func() {
			nm := NewNetworkManager(nil)
			nm.initialized = true

			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu",
					Namespace: "default",
					UID:       "test-uid-456",
				},
				Spec: provisioningv1.DPUSpec{
					SerialNumber: "unknown-serial",
					NodeEffect:   provisioningv1.NodeEffect{Action: provisioningv1.Action{NoEffect: ptr.To(true)}},
				},
			}

			err := nm.AddNetworkRequest(dpu, nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("PCI address of device"))
			Expect(err.Error()).To(ContainSubstring("not found"))
		})
	})

	Context("NetworkManager.RebindHostDriver", Label("RebindHostDriver"), func() {
		It("should rebind every PF and clear the in-progress marker", func() {
			nm := NewNetworkManager(nil)
			nm.initialized = true
			nm.devicesBySN["test-serial"] = hostutil.Device{
				Address:      "0000:03:00",
				SerialNumber: "test-serial",
				NumOfPFs:     2,
			}

			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu",
					Namespace: "default",
					UID:       "test-uid",
				},
				Spec: provisioningv1.DPUSpec{SerialNumber: "test-serial"},
			}

			var reboundPFs []int
			nm.rebindHostDriverPF = func(_ context.Context, address string, pf int) error {
				Expect(address).To(Equal("0000:03:00"))
				Expect(nm.rebinding).To(HaveKey("test-uid"))
				reboundPFs = append(reboundPFs, pf)
				return nil
			}

			Expect(nm.RebindHostDriver(context.Background(), dpu)).To(Succeed())
			Expect(reboundPFs).To(Equal([]int{0, 1}))
			Expect(nm.rebinding).NotTo(HaveKey("test-uid"))
		})

		It("should reject a concurrent rebind for the same UID", func() {
			nm := NewNetworkManager(nil)
			nm.initialized = true
			nm.devicesBySN["test-serial"] = hostutil.Device{
				Address:      "0000:03:00",
				SerialNumber: "test-serial",
				NumOfPFs:     1,
			}

			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu",
					Namespace: "default",
					UID:       "test-uid",
				},
				Spec: provisioningv1.DPUSpec{SerialNumber: "test-serial"},
			}

			started := make(chan struct{})
			release := make(chan struct{})
			nm.rebindHostDriverPF = func(_ context.Context, _ string, _ int) error {
				close(started)
				<-release
				return nil
			}

			var firstErr error
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				firstErr = nm.RebindHostDriver(context.Background(), dpu)
			}()

			Eventually(started).Should(BeClosed())
			err := nm.RebindHostDriver(context.Background(), dpu)
			Expect(errors.Is(err, hostagenttypes.ErrRebindInProgress)).To(BeTrue())
			Expect(nm.rebinding).To(HaveKey("test-uid"))

			close(release)
			wg.Wait()
			Expect(firstErr).NotTo(HaveOccurred())
			Expect(nm.rebinding).NotTo(HaveKey("test-uid"))
		})
	})

	Context("NetworkManager.Start", Label("Start"), func() {
		var (
			tempDir               string
			origNetworkRequestDir string
		)

		BeforeEach(func() {
			var err error
			tempDir, err = os.MkdirTemp("", "nm-start-test-*")
			Expect(err).NotTo(HaveOccurred())

			// Save original path and override for testing to avoid permission issues
			// with /var/lib/dpf which requires root access
			origNetworkRequestDir = NetworkRequestDir
			NetworkRequestDir = tempDir
		})

		AfterEach(func() {
			NetworkRequestDir = origNetworkRequestDir
			_ = os.RemoveAll(tempDir)
		})

		It("should run Start and handle result", func() {
			nm := NewNetworkManager(nil)

			// Start will either succeed or fail depending on system configuration
			err := nm.Start()
			if err != nil {
				// Could fail at systemd-networkd check or later stages
				Expect(err.Error()).To(SatisfyAny(
					ContainSubstring("systemd-networkd"),
					ContainSubstring("failed to"),
				))
			}
		})

		It("should set initialized to true on successful Start", func() {
			nm := NewNetworkManager(nil)

			err := nm.Start()
			if err == nil {
				// If Start succeeded, initialized should be true
				Expect(nm.initialized).To(BeTrue())
			} else {
				// If Start failed, initialized should remain false
				Expect(nm.initialized).To(BeFalse())
			}
		})
	})
})

// TestShouldApplyHostNVConfig verifies that host NVConfig is only applied while the DPU is in host network configuration.
func TestShouldApplyHostNVConfig(t *testing.T) {
	cases := []struct {
		phase provisioningv1.DPUPhase
		want  bool
	}{
		{
			phase: provisioningv1.DPUHostNetworkConfiguration,
			want:  true,
		},
		{
			phase: provisioningv1.DPUReady,
			want:  false,
		},
		{
			phase: provisioningv1.DPURebooting,
			want:  false,
		},
		{
			phase: provisioningv1.DPUClusterConfig,
			want:  false,
		},
		{
			phase: "",
			want:  false,
		},
	}
	for _, tc := range cases {
		if got := shouldApplyHostNVConfig(tc.phase); got != tc.want {
			t.Errorf("shouldApplyHostNVConfig(%q) = %v, want %v", tc.phase, got, tc.want)
		}
	}
}

// TestRefreshHostNVConfigAddsNVConfigToSavedRequest verifies that a saved request whose port configs lack NVConfig receives the flavor's host NVConfig, and that a second refresh is a no-op.
func TestRefreshHostNVConfigAddsNVConfigToSavedRequest(t *testing.T) {
	flavor := &provisioningv1.DPUFlavor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "flavor",
			Namespace: "ns",
		},
		Spec: provisioningv1.DPUFlavorSpec{
			HostNetworkInterfaceConfigs: []provisioningv1.NetworkInterfaceConfig{
				{
					PortNumber: 0,
					NVConfig: &provisioningv1.NVConfig{
						Parameters: []string{"PF_NUM_OF_VF_VALID=1", "PF_NUM_OF_VF=8"},
					},
				},
			},
		},
	}
	dpu := &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpu",
			Namespace: "ns",
		},
		Spec: provisioningv1.DPUSpec{
			DPUFlavor: "flavor",
		},
	}
	nm := newTestNetworkManager(flavor)
	nr := &NetworkRequest{
		PortConfigs: []hostutil.PortConfig{
			{
				PortNumber: 0,
			},
		},
	}

	changed, err := nm.refreshHostNVConfig(dpu, nr)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !changed {
		t.Fatalf("expected the saved request to change when it lacked NVConfig")
	}
	if got := nr.PortConfigs[0].NVConfig; got == nil || len(got.Parameters) != 2 {
		t.Fatalf("expected flavor NVConfig on port 0, got %+v", got)
	}

	changed, err = nm.refreshHostNVConfig(dpu, nr)
	if err != nil {
		t.Fatalf("expected no error on second refresh, got %v", err)
	}
	if changed {
		t.Fatalf("expected second refresh to be a no-op")
	}
}

// TestProcessNetworkRequestSkipsWhileRebooting verifies that processNetworkRequest does not run host network operations or mutate HostNetworkReady while the DPU is in DPURebooting.
func TestProcessNetworkRequestSkipsWhileRebooting(t *testing.T) {
	dpu := &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpu",
			Namespace: "ns",
			UID:       "dpu-uid",
		},
		Status: provisioningv1.DPUStatus{
			Phase: provisioningv1.DPURebooting,
		},
	}
	nm := newTestNetworkManager(dpu)
	nr := NetworkRequest{
		UID:          "dpu-uid",
		DpuName:      "dpu",
		DPUNamespace: "ns",
	}

	if err := nm.processNetworkRequest(nr); err != nil {
		t.Fatalf("expected no error while rebooting, got %v", err)
	}

	got := &provisioningv1.DPU{}
	if err := nm.Get(context.Background(), crclient.ObjectKeyFromObject(dpu), got); err != nil {
		t.Fatalf("failed to get DPU: %v", err)
	}
	if len(got.Status.Conditions) != 0 {
		t.Fatalf("expected no conditions to be written while rebooting, got %+v", got.Status.Conditions)
	}
}

// TestGetNumOfVFsCaseInsensitive verifies that getNumOfVFs matches NUM_OF_VFS case-insensitively, matching the admission webhook parser.
func TestGetNumOfVFsCaseInsensitive(t *testing.T) {
	flavor := &provisioningv1.DPUFlavor{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "flavor",
			Namespace: "ns",
		},
		Spec: provisioningv1.DPUFlavorSpec{
			NVConfig: []provisioningv1.NVConfig{
				{
					Parameters: []string{"num_of_vfs=4"},
				},
			},
		},
	}
	dpu := &provisioningv1.DPU{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpu",
			Namespace: "ns",
		},
		Spec: provisioningv1.DPUSpec{
			DPUFlavor: "flavor",
		},
	}
	nm := newTestNetworkManager(flavor)
	got, err := nm.getNumOfVFs(dpu)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if got != 4 {
		t.Fatalf("expected 4, got %d", got)
	}
}
