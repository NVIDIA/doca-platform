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

package nicprovisioning

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/cmd/dpuagent/opts"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/operations"
	"github.com/nvidia/doca-platform/internal/provisioning/dpuagent/statusmanager"

	nicconfigurationv1alpha1 "github.com/Mellanox/nic-configuration-operator/api/v1alpha1"
	nicdms "github.com/Mellanox/nic-configuration-operator/pkg/dms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// newTestStatus returns a started status manager holding initial, if given. It pushes to a fake
// client of its own and, when pushes is not nil, counts the pushes there.
func newTestStatus(t *testing.T, pushes *atomic.Int32, initial ...provisioningv1.AgentStatus) *statusmanager.Manager {
	t.Helper()
	scheme := runtime.NewScheme()
	utilruntime.Must(provisioningv1.AddToScheme(scheme))
	dpu := &provisioningv1.DPU{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "dpu-1"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dpu).WithStatusSubresource(dpu).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, c crclient.Client, subResource string, obj crclient.Object, patch crclient.Patch, opts ...crclient.SubResourcePatchOption) error {
				if pushes != nil {
					pushes.Add(1)
				}
				return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
			},
		}).Build()
	m := statusmanager.New(c, "default", "dpu-1", "")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	m.Start(ctx)
	for _, status := range initial {
		m.UpdateLocal(func(s *provisioningv1.AgentStatus) { *s = *status.DeepCopy() })
	}
	return m
}

func TestNICProvisioning_ShouldSkip(t *testing.T) {
	op := &NICProvisioning{}

	baseCtx := func() *operations.Context {
		return &operations.Context{
			Options: opts.Options{
				SkipAstra:      false,
				AstraEnabled:   true,
				BFBRegistryURL: "https://registry.example.com",
				NICDeviceCount: opts.DefaultNICDeviceCount,
			},
			LatestDPU: &provisioningv1.DPU{
				Status: provisioningv1.DPUStatus{
					DPUType: provisioningv1.DPUTypeBlueField4,
				},
			},
		}
	}
	t.Run("skip when astra is disabled", func(t *testing.T) {
		ctx := baseCtx()
		ctx.Options.AstraEnabled = false
		assert.True(t, op.ShouldSkip(ctx))
	})

	t.Run("skip when SkipAstra is true", func(t *testing.T) {
		ctx := baseCtx()
		ctx.Options.SkipAstra = true
		assert.True(t, op.ShouldSkip(ctx))
	})

	t.Run("do not skip when latest dpu is unavailable", func(t *testing.T) {
		ctx := baseCtx()
		ctx.LatestDPU = nil
		assert.False(t, op.ShouldSkip(ctx))
	})

	t.Run("run when astra enabled and bluefield4 with bfb registry url", func(t *testing.T) {
		assert.False(t, op.ShouldSkip(baseCtx()))
	})
}

func newTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(provisioningv1.AddToScheme(s))
	return s
}

type fakeDMSServer struct {
	running    bool
	stopCalled bool
	stopErr    error
}

func (f *fakeDMSServer) StartDMSServer(_ []nicconfigurationv1alpha1.NicDevice) error {
	f.running = true
	return nil
}

func (f *fakeDMSServer) StopDMSServer() error {
	f.stopCalled = true
	if f.stopErr != nil {
		return f.stopErr
	}
	f.running = false
	return nil
}

func (f *fakeDMSServer) IsRunning() bool {
	return f.running
}

func (f *fakeDMSServer) GetDMSClientByPCIAddress(_ string) (nicdms.DMSClient, error) {
	return nil, nil
}

func TestNICProvisioning_Execute(t *testing.T) {
	op := &NICProvisioning{
		prepareLocalDMSServerFn:   func(_ *operations.Context) error { return nil },
		installNICFirmwareFn:      func(_ context.Context, _ *operations.Context, _ string) error { return nil },
		applyNVConfigFn:           func(_ context.Context, _ *operations.Context) error { return nil },
		configureRestrictedModeFn: func(_ context.Context, _ *operations.Context) error { return nil },
	}
	originalDir := nicFirmwareDir
	tempDir := t.TempDir()
	nicFirmwareDir = tempDir
	t.Cleanup(func() { nicFirmwareDir = originalDir })

	newBFS := func(nicFWLocation string) *provisioningv1.BlueFieldSoftware {
		return &provisioningv1.BlueFieldSoftware{
			ObjectMeta: metav1.ObjectMeta{Name: "bfs-1", Namespace: "default"},
			Spec: provisioningv1.BlueFieldSpec{
				PlatformPldmFwBundle: ptr.To("https://example.com/pldm.fwpkg"),
			},
			Status: provisioningv1.BlueFieldSoftwareStatus{
				DownloadedComponents: provisioningv1.DownloadedComponents{
					NicFw: nicFWLocation,
				},
			},
		}
	}

	newOptCtx := func(client crclient.Client, bfbRegistryURL string) *operations.Context {
		return &operations.Context{
			Status: newTestStatus(t, nil),
			Options: opts.Options{
				DPUName:        "dpu-1",
				DPUNamespace:   "default",
				BFBRegistryURL: bfbRegistryURL,
				NICDeviceCount: opts.DefaultNICDeviceCount,
			},
			Client: client,
			LatestDPU: &provisioningv1.DPU{
				Spec: provisioningv1.DPUSpec{
					BlueFieldSoftware: ptr.To("bfs-1"),
				},
				Status: provisioningv1.DPUStatus{
					DPUType: provisioningv1.DPUTypeBlueField4,
				},
			},
		}
	}

	t.Run("skip download when local firmware already exists", func(t *testing.T) {
		existingFile := filepath.Join(tempDir, "astra-nic-fw.fwpkg")
		require.NoError(t, os.WriteFile(existingFile, []byte("already here"), 0600))

		bfs := newBFS("downloads/astra-nic-fw.fwpkg")
		fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(bfs).Build()
		ctx := newOptCtx(fakeClient, "https://registry.example.com")
		// Result left over from a previous boot must not survive Execute.
		ctx.Status.UpdateLocal(func(s *provisioningv1.AgentStatus) {
			s.EWNICRuntimeConfig = &provisioningv1.EWNICRuntimeConfigStatus{DiscoveredDevices: ptr.To(int32(8)), ConfiguredDevices: ptr.To(int32(8))}
		})
		runner := &fakeBashRunner{}
		op.runBash = runner.run

		require.NoError(t, op.Execute(context.Background(), ctx))
		content, err := os.ReadFile(existingFile)
		require.NoError(t, err)
		assert.Equal(t, "already here", string(content))
		assert.Equal(t, []string{"flint -i '" + existingFile + "' q"}, runner.commands)
		assert.Equal(t, &provisioningv1.EWNICRuntimeConfigStatus{DiscoveredDevices: ptr.To(int32(0))}, ctx.Status.GetLocal().EWNICRuntimeConfig)
	})

	t.Run("reports discovered device count for runtime config", func(t *testing.T) {
		existingFile := filepath.Join(tempDir, "astra-nic-fw-count.fwpkg")
		require.NoError(t, os.WriteFile(existingFile, []byte("already here"), 0600))
		opWithDevices := &NICProvisioning{
			runBash: (&fakeBashRunner{}).run,
			prepareLocalDMSServerFn: func(_ *operations.Context) error {
				return nil
			},
			installNICFirmwareFn:      func(_ context.Context, _ *operations.Context, _ string) error { return nil },
			applyNVConfigFn:           func(_ context.Context, _ *operations.Context) error { return nil },
			configureRestrictedModeFn: func(_ context.Context, _ *operations.Context) error { return nil },
			discoveredNICDevices: []nicconfigurationv1alpha1.NicDevice{
				newNicDevice("SN1", "0000:03:00.0"),
				newNicDevice("SN2", "0000:04:00.0"),
			},
		}

		bfs := newBFS("downloads/astra-nic-fw-count.fwpkg")
		fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(bfs).Build()
		ctx := newOptCtx(fakeClient, "https://registry.example.com")

		require.NoError(t, opWithDevices.Execute(context.Background(), ctx))
		assert.Equal(t, &provisioningv1.EWNICRuntimeConfigStatus{DiscoveredDevices: ptr.To(int32(2))}, ctx.Status.GetLocal().EWNICRuntimeConfig)
	})

	t.Run("download firmware to local nic-firmware directory", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("firmware-bytes"))
		}))
		defer server.Close()

		localFile := filepath.Join(tempDir, "astra-nic-fw-new.fwpkg")
		require.NoError(t, os.RemoveAll(localFile))

		bfs := newBFS("download/astra-nic-fw-new.fwpkg")
		fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(bfs).Build()
		ctx := newOptCtx(fakeClient, server.URL)
		runner := &fakeBashRunner{}
		op.runBash = runner.run

		require.NoError(t, op.Execute(context.Background(), ctx))
		content, err := os.ReadFile(localFile)
		require.NoError(t, err)
		assert.Equal(t, "firmware-bytes", string(content))
		assert.Equal(t, []string{"flint -i '" + localFile + "' q"}, runner.commands)
	})

	t.Run("keeps local dms server running when execute returns", func(t *testing.T) {
		existingFile := filepath.Join(tempDir, "astra-nic-fw-stop.fwpkg")
		require.NoError(t, os.WriteFile(existingFile, []byte("already here"), 0600))
		dmsServer := &fakeDMSServer{running: true}
		opWithRunningDMS := &NICProvisioning{
			runBash:                   (&fakeBashRunner{}).run,
			dmsServer:                 dmsServer,
			prepareLocalDMSServerFn:   func(_ *operations.Context) error { return nil },
			installNICFirmwareFn:      func(_ context.Context, _ *operations.Context, _ string) error { return nil },
			applyNVConfigFn:           func(_ context.Context, _ *operations.Context) error { return nil },
			configureRestrictedModeFn: func(_ context.Context, _ *operations.Context) error { return nil },
		}

		bfs := newBFS("downloads/astra-nic-fw-stop.fwpkg")
		fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(bfs).Build()
		ctx := newOptCtx(fakeClient, "https://registry.example.com")

		require.NoError(t, opWithRunningDMS.Execute(context.Background(), ctx))
		assert.False(t, dmsServer.stopCalled)
		assert.True(t, dmsServer.running)

		require.NoError(t, opWithRunningDMS.Shutdown())
		assert.True(t, dmsServer.stopCalled)
		assert.False(t, dmsServer.running)
	})

	t.Run("skip firmware download and install when PlatformPldmFwBundle is empty", func(t *testing.T) {
		installCalled := false
		opSkipFirmware := &NICProvisioning{
			prepareLocalDMSServerFn: func(_ *operations.Context) error { return nil },
			installNICFirmwareFn: func(_ context.Context, _ *operations.Context, _ string) error {
				installCalled = true
				return nil
			},
			applyNVConfigFn:           func(_ context.Context, _ *operations.Context) error { return nil },
			configureRestrictedModeFn: func(_ context.Context, _ *operations.Context) error { return nil },
		}

		// No PlatformPldmFwBundle and no AstraNicFw: download would fail if not skipped.
		bfs := &provisioningv1.BlueFieldSoftware{
			ObjectMeta: metav1.ObjectMeta{Name: "bfs-1", Namespace: "default"},
			Spec:       provisioningv1.BlueFieldSpec{},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(bfs).Build()
		ctx := newOptCtx(fakeClient, "https://registry.example.com")

		require.NoError(t, opSkipFirmware.Execute(context.Background(), ctx))
		assert.False(t, installCalled)
	})

	t.Run("return error when shutdown cannot stop local dms server", func(t *testing.T) {
		existingFile := filepath.Join(tempDir, "astra-nic-fw-stop-error.fwpkg")
		require.NoError(t, os.WriteFile(existingFile, []byte("already here"), 0600))
		dmsServer := &fakeDMSServer{
			running: true,
			stopErr: errors.New("stop failed"),
		}
		opWithRunningDMS := &NICProvisioning{
			runBash:                   (&fakeBashRunner{}).run,
			dmsServer:                 dmsServer,
			prepareLocalDMSServerFn:   func(_ *operations.Context) error { return nil },
			installNICFirmwareFn:      func(_ context.Context, _ *operations.Context, _ string) error { return nil },
			applyNVConfigFn:           func(_ context.Context, _ *operations.Context) error { return nil },
			configureRestrictedModeFn: func(_ context.Context, _ *operations.Context) error { return nil },
		}

		bfs := newBFS("downloads/astra-nic-fw-stop-error.fwpkg")
		fakeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(bfs).Build()
		ctx := newOptCtx(fakeClient, "https://registry.example.com")

		require.NoError(t, opWithRunningDMS.Execute(context.Background(), ctx))

		err := opWithRunningDMS.Shutdown()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to stop local DMS server")
		assert.True(t, dmsServer.stopCalled)
	})
}

func TestNICProvisioning_updateRuntimeConfigStatus(t *testing.T) {
	t.Run("reports every device configured on success", func(t *testing.T) {
		devices := []nicconfigurationv1alpha1.NicDevice{
			newNicDevice("SN1", "0000:03:00.0"),
			newNicDevice("SN2", "0000:04:00.0"),
		}
		op := &NICProvisioning{
			discoveredNICDevices: devices,
			applyRuntimeConfigFn: func(_ context.Context, _ *operations.Context, _ []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				return nil
			},
		}
		var updates atomic.Int32
		ctx := &operations.Context{
			Status: newTestStatus(t, &updates, provisioningv1.AgentStatus{EWNICRuntimeConfig: &provisioningv1.EWNICRuntimeConfigStatus{DiscoveredDevices: ptr.To(int32(2))}}),
		}

		op.applyRuntimeConfigAndRecordFailures(context.Background(), ctx, devices)
		require.NoError(t, op.updateRuntimeConfigStatus(ctx))
		assert.Equal(t, &provisioningv1.EWNICRuntimeConfigStatus{DiscoveredDevices: ptr.To(int32(2)), ConfiguredDevices: ptr.To(int32(2))}, ctx.Status.GetLocal().EWNICRuntimeConfig)
		assert.Equal(t, int32(1), updates.Load())
	})

	t.Run("reports failed devices sorted by PCI address", func(t *testing.T) {
		devices := []nicconfigurationv1alpha1.NicDevice{
			newNicDevice("SN1", "0000:03:00.0", "0000:03:00.1"),
			newNicDevice("SN2", "0000:04:00.0", "0000:04:00.1"),
			newNicDevice("SN3", "0000:05:00.0", "0000:05:00.1"),
		}
		op := &NICProvisioning{
			discoveredNICDevices: devices,
			applyRuntimeConfigFn: func(_ context.Context, _ *operations.Context, _ []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				return []runtimeConfigDeviceResult{
					{device: devices[2], reason: runtimeConfigReasonApplyFailed, err: errors.New("spectrumx runtime config failed to apply")},
					{device: devices[1], reason: runtimeConfigReasonNoCarrier, err: errors.New("network interface eth2 for device port 0000:04:00.0 has NO-CARRIER")},
				}
			},
		}
		ctx := &operations.Context{Status: newTestStatus(t, nil)}

		op.applyRuntimeConfigAndRecordFailures(context.Background(), ctx, devices)
		require.NoError(t, op.updateRuntimeConfigStatus(ctx))
		assert.Equal(t, &provisioningv1.EWNICRuntimeConfigStatus{
			DiscoveredDevices: ptr.To(int32(3)),
			ConfiguredDevices: ptr.To(int32(1)),
			FailedDevices: []provisioningv1.EWNICDeviceFailure{
				{PCIAddress: ptr.To("0000:04:00"), Reason: ptr.To("NoCarrier"), Message: ptr.To("network interface eth2 for device port 0000:04:00.0 has NO-CARRIER")},
				{PCIAddress: ptr.To("0000:05:00"), Reason: ptr.To("ApplyFailed"), Message: ptr.To("spectrumx runtime config failed to apply")},
			},
		}, ctx.Status.GetLocal().EWNICRuntimeConfig)
	})

	t.Run("patches status only when it changes", func(t *testing.T) {
		devices := []nicconfigurationv1alpha1.NicDevice{
			newNicDevice("SN1", "0000:03:00.0"),
			newNicDevice("SN2", "0000:04:00.0"),
		}
		var failures []runtimeConfigDeviceResult
		op := &NICProvisioning{
			discoveredNICDevices: devices,
			applyRuntimeConfigFn: func(_ context.Context, _ *operations.Context, _ []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				return failures
			},
		}
		var updates atomic.Int32
		ctx := &operations.Context{Status: newTestStatus(t, &updates)}

		// First apply: SN2 fails. The status is new, so it is patched.
		failures = []runtimeConfigDeviceResult{{device: devices[1], reason: runtimeConfigReasonNoCarrier, err: errors.New("has NO-CARRIER")}}
		op.applyRuntimeConfigAndRecordFailures(context.Background(), ctx, devices)
		require.NoError(t, op.updateRuntimeConfigStatus(ctx))
		assert.Equal(t, int32(1), updates.Load())

		// Retry on SN2 only, same failure: nothing changed, no patch.
		op.applyRuntimeConfigAndRecordFailures(context.Background(), ctx, devices[1:])
		require.NoError(t, op.updateRuntimeConfigStatus(ctx))
		assert.Equal(t, int32(1), updates.Load())

		// SN2 succeeds: the failed list empties and the status is patched again.
		failures = nil
		op.applyRuntimeConfigAndRecordFailures(context.Background(), ctx, devices[1:])
		require.NoError(t, op.updateRuntimeConfigStatus(ctx))
		assert.Equal(t, int32(2), updates.Load())
		assert.Equal(t, &provisioningv1.EWNICRuntimeConfigStatus{DiscoveredDevices: ptr.To(int32(2)), ConfiguredDevices: ptr.To(int32(2))}, ctx.Status.GetLocal().EWNICRuntimeConfig)
		assert.Empty(t, op.failedDevices)
	})

	t.Run("reports devices with the same serial number by PCI address", func(t *testing.T) {
		// The two ASICs of a Network Bay card share one serial number.
		devices := []nicconfigurationv1alpha1.NicDevice{
			newNicDevice("SN1", "0000:03:00.0"),
			newNicDevice("SN1", "0000:04:00.0"),
		}
		op := &NICProvisioning{
			discoveredNICDevices: devices,
			applyRuntimeConfigFn: func(_ context.Context, _ *operations.Context, _ []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				return []runtimeConfigDeviceResult{
					{device: devices[1], reason: runtimeConfigReasonNoCarrier, err: errors.New("has NO-CARRIER")},
					{device: devices[0], reason: runtimeConfigReasonNoCarrier, err: errors.New("has NO-CARRIER")},
				}
			},
		}
		ctx := &operations.Context{Status: newTestStatus(t, nil)}

		op.applyRuntimeConfigAndRecordFailures(context.Background(), ctx, devices)
		require.NoError(t, op.updateRuntimeConfigStatus(ctx))
		failed := ctx.Status.GetLocal().EWNICRuntimeConfig.FailedDevices
		require.Len(t, failed, 2)
		assert.Equal(t, ptr.To("0000:03:00"), failed[0].PCIAddress)
		assert.Equal(t, ptr.To("0000:04:00"), failed[1].PCIAddress)
	})
}

func TestNICProvisioning_applyRuntimeConfig(t *testing.T) {
	t.Run("fails every device when the local DMS server is not running", func(t *testing.T) {
		devices := []nicconfigurationv1alpha1.NicDevice{
			newNicDevice("SN1", "0000:03:00.0"),
			newNicDevice("SN2", "0000:04:00.0"),
		}
		op := &NICProvisioning{dmsServer: &fakeDMSServer{running: false}}

		failures := op.applyRuntimeConfig(context.Background(), &operations.Context{}, devices)
		require.Len(t, failures, 2)
		for i, failure := range failures {
			assert.Equal(t, devices[i].Status.Ports, failure.device.Status.Ports)
			assert.Equal(t, runtimeConfigReasonApplyFailed, failure.reason)
			assert.EqualError(t, failure.err, "local DMS server is not running for NIC runtime config apply")
		}
	})
}

func TestIsNoCarrierError(t *testing.T) {
	ncoErr := errors.New("network interface eth2 for device port 0000:03:00.1 has NO-CARRIER")
	assert.True(t, isNoCarrierError(fmt.Errorf("failed to apply runtime config on NIC %q (type %q): %w", "SN1", cx9NICDeviceType, ncoErr)))
	assert.False(t, isNoCarrierError(errors.New("spectrumx runtime config failed to apply")))
	assert.False(t, isNoCarrierError(nil))
}

func TestNICProvisioning_StartRuntimeConfigLoop(t *testing.T) {
	t.Run("no-op when dms session was never started", func(t *testing.T) {
		op := &NICProvisioning{}
		op.StartRuntimeConfigLoop(context.Background(), &operations.Context{})
		// Shutdown must not block when the loop was never started.
		require.NoError(t, op.Shutdown())
	})

	t.Run("retries every device after the first apply cannot run", func(t *testing.T) {
		originalInterval := RuntimeConfigInterval
		originalRetry := RuntimeConfigRetryInterval
		RuntimeConfigInterval = time.Hour
		RuntimeConfigRetryInterval = 10 * time.Millisecond
		t.Cleanup(func() {
			RuntimeConfigInterval = originalInterval
			RuntimeConfigRetryInterval = originalRetry
		})

		var calls atomic.Int32
		op := &NICProvisioning{
			dmsServer:            &fakeDMSServer{running: true},
			discoveredNICDevices: []nicconfigurationv1alpha1.NicDevice{newNicDevice("SN1", "0000:03:00.0")},
			applyRuntimeConfigFn: func(_ context.Context, _ *operations.Context, applied []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				if calls.Add(1) < 3 {
					return failRuntimeConfig(applied, errors.New("local DMS server is not running"))
				}
				return nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		optCtx := &operations.Context{
			Status: newTestStatus(t, nil, provisioningv1.AgentStatus{EWNICRuntimeConfig: &provisioningv1.EWNICRuntimeConfigStatus{DiscoveredDevices: ptr.To(int32(1))}}),
		}

		op.StartRuntimeConfigLoop(ctx, optCtx)
		// Wait on the call counter only — reading Status while the loop goroutine
		// writes it races under -race.
		require.Eventually(t, func() bool { return calls.Load() >= 3 }, time.Second, 10*time.Millisecond)
		cancel()
		require.NoError(t, op.Shutdown())
		assert.Equal(t, &provisioningv1.EWNICRuntimeConfigStatus{DiscoveredDevices: ptr.To(int32(1)), ConfiguredDevices: ptr.To(int32(1))}, optCtx.Status.GetLocal().EWNICRuntimeConfig)
	})

	t.Run("applies runtime config then stops on context cancel", func(t *testing.T) {
		originalInterval := RuntimeConfigInterval
		originalRetry := RuntimeConfigRetryInterval
		RuntimeConfigInterval = time.Hour
		RuntimeConfigRetryInterval = 10 * time.Millisecond
		t.Cleanup(func() {
			RuntimeConfigInterval = originalInterval
			RuntimeConfigRetryInterval = originalRetry
		})

		var calls atomic.Int32
		op := &NICProvisioning{
			dmsServer: &fakeDMSServer{running: true},
			applyRuntimeConfigFn: func(_ context.Context, _ *operations.Context, _ []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				calls.Add(1)
				return nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		optCtx := &operations.Context{
			Status: newTestStatus(t, nil, provisioningv1.AgentStatus{Conditions: []metav1.Condition{}}),
		}

		op.StartRuntimeConfigLoop(ctx, optCtx)
		require.Eventually(t, func() bool { return calls.Load() >= 1 }, time.Second, 10*time.Millisecond)
		cancel()
		require.NoError(t, op.Shutdown())
	})

	t.Run("coalesces bursty CC terminations into one reapply", func(t *testing.T) {
		originalInterval := RuntimeConfigInterval
		originalRetry := RuntimeConfigRetryInterval
		originalCoalesce := CCTerminationCoalesceWindow
		RuntimeConfigInterval = time.Hour
		RuntimeConfigRetryInterval = 10 * time.Millisecond
		CCTerminationCoalesceWindow = 50 * time.Millisecond
		t.Cleanup(func() {
			RuntimeConfigInterval = originalInterval
			RuntimeConfigRetryInterval = originalRetry
			CCTerminationCoalesceWindow = originalCoalesce
		})

		ccCh := make(chan string, 8)
		var calls atomic.Int32
		op := &NICProvisioning{
			dmsServer:       &fakeDMSServer{running: true},
			ccTerminationCh: ccCh,
			applyRuntimeConfigFn: func(_ context.Context, _ *operations.Context, _ []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				calls.Add(1)
				return nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		optCtx := &operations.Context{
			Status: newTestStatus(t, nil, provisioningv1.AgentStatus{Conditions: []metav1.Condition{}}),
		}

		op.StartRuntimeConfigLoop(ctx, optCtx)
		require.Eventually(t, func() bool { return calls.Load() == 1 }, time.Second, 10*time.Millisecond)

		ccCh <- "mlx5_0"
		ccCh <- "mlx5_1"
		ccCh <- "mlx5_2"
		require.Eventually(t, func() bool { return calls.Load() == 2 }, time.Second, 10*time.Millisecond)
		// Give the coalesce window another beat to ensure we did not get 1:1 applies.
		time.Sleep(2 * CCTerminationCoalesceWindow)
		assert.Equal(t, int32(2), calls.Load())

		cancel()
		require.NoError(t, op.Shutdown())
	})

	t.Run("stop waits for the loop and a restart resumes applies", func(t *testing.T) {
		ccCh := make(chan string, 8)
		var calls atomic.Int32
		var blockFirst atomic.Bool
		blockFirst.Store(true)
		applyStarted := make(chan struct{})
		releaseApply := make(chan struct{})
		op := &NICProvisioning{
			dmsServer:       &fakeDMSServer{running: true},
			ccTerminationCh: ccCh,
			applyRuntimeConfigFn: func(_ context.Context, _ *operations.Context, _ []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				calls.Add(1)
				if blockFirst.CompareAndSwap(true, false) {
					close(applyStarted)
					<-releaseApply
				}
				return nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		optCtx := &operations.Context{
			Status: newTestStatus(t, nil, provisioningv1.AgentStatus{Conditions: []metav1.Condition{}}),
		}

		op.StartRuntimeConfigLoop(ctx, optCtx)
		<-applyStarted
		op.StartRuntimeConfigLoop(ctx, optCtx)

		// Stop must wait for the in-flight apply to finish.
		stopped := make(chan struct{})
		go func() {
			op.StopRuntimeConfigLoop()
			close(stopped)
		}()
		select {
		case <-stopped:
			t.Fatal("StopRuntimeConfigLoop returned while an apply was in flight")
		case <-time.After(50 * time.Millisecond):
		}
		close(releaseApply)
		<-stopped
		require.EqualValues(t, 1, calls.Load(), "duplicate start must not launch another loop")

		// The loop goroutine has exited, so nothing consumes pending signals and
		// no further apply can happen.
		op.requestRuntimeReapply()
		ccCh <- "mlx5_0"
		assert.Equal(t, int32(1), calls.Load())

		// A restart applies everything again, including what was signaled above.
		op.StartRuntimeConfigLoop(ctx, optCtx)
		require.Eventually(t, func() bool { return calls.Load() >= 2 }, time.Second, 10*time.Millisecond)

		op.StopRuntimeConfigLoop()
		require.NoError(t, op.Shutdown())
	})

	t.Run("stop is a no-op when the loop is not running", func(t *testing.T) {
		op := &NICProvisioning{}
		op.StopRuntimeConfigLoop()
		// No DMS session: start stays a no-op, and stop after it is safe too.
		op.StartRuntimeConfigLoop(context.Background(), &operations.Context{})
		op.StopRuntimeConfigLoop()
		assert.Nil(t, op.runtimeCancel)
	})

	t.Run("retries only failed devices until they succeed", func(t *testing.T) {
		originalInterval := RuntimeConfigInterval
		originalRetry := RuntimeConfigRetryInterval
		RuntimeConfigInterval = time.Hour
		RuntimeConfigRetryInterval = 10 * time.Millisecond
		t.Cleanup(func() {
			RuntimeConfigInterval = originalInterval
			RuntimeConfigRetryInterval = originalRetry
		})

		devices := []nicconfigurationv1alpha1.NicDevice{
			newNicDevice("SN1", "0000:03:00.0"),
			newNicDevice("SN2", "0000:04:00.0"),
		}
		var fullApplies, retryApplies atomic.Int32
		var unexpectedRetryTarget atomic.Bool
		op := &NICProvisioning{
			dmsServer:            &fakeDMSServer{running: true},
			discoveredNICDevices: devices,
			applyRuntimeConfigFn: func(_ context.Context, _ *operations.Context, applied []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				if len(applied) == len(devices) {
					fullApplies.Add(1)
					// First full apply: SN2 fails. The first pass still finishes.
					return []runtimeConfigDeviceResult{{device: devices[1], reason: runtimeConfigReasonApplyFailed, err: errors.New("apply failed")}}
				}
				if len(applied) != 1 || applied[0].Status.SerialNumber != "SN2" {
					unexpectedRetryTarget.Store(true)
				}
				// First retry: still failing. Second retry: succeeds.
				if retryApplies.Add(1) == 1 {
					return []runtimeConfigDeviceResult{{device: applied[0], reason: runtimeConfigReasonApplyFailed, err: errors.New("apply failed")}}
				}
				return nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		optCtx := &operations.Context{
			Status: newTestStatus(t, nil, provisioningv1.AgentStatus{EWNICRuntimeConfig: &provisioningv1.EWNICRuntimeConfigStatus{DiscoveredDevices: ptr.To(int32(2))}}),
		}

		op.StartRuntimeConfigLoop(ctx, optCtx)
		require.Eventually(t, func() bool { return retryApplies.Load() >= 2 }, time.Second, 10*time.Millisecond)
		// Once the failed list is empty the retry timer must stay disarmed.
		time.Sleep(5 * RuntimeConfigRetryInterval)
		cancel()
		require.NoError(t, op.Shutdown())

		assert.Equal(t, int32(1), fullApplies.Load())
		assert.Equal(t, int32(2), retryApplies.Load())
		assert.False(t, unexpectedRetryTarget.Load())
		assert.Empty(t, op.failedDevices)
		assert.Equal(t, &provisioningv1.EWNICRuntimeConfigStatus{DiscoveredDevices: ptr.To(int32(2)), ConfiguredDevices: ptr.To(int32(2))}, optCtx.Status.GetLocal().EWNICRuntimeConfig)
	})

	t.Run("reloads the DPUFlavor before retrying a failed device", func(t *testing.T) {
		originalRetry := RuntimeConfigRetryInterval
		RuntimeConfigRetryInterval = 10 * time.Millisecond
		t.Cleanup(func() { RuntimeConfigRetryInterval = originalRetry })

		scheme := runtime.NewScheme()
		utilruntime.Must(provisioningv1.AddToScheme(scheme))
		flavor := &provisioningv1.DPUFlavor{
			ObjectMeta: metav1.ObjectMeta{Name: "flavor-1", Namespace: "test-ns"},
			Spec: provisioningv1.DPUFlavorSpec{
				EWNicConfigurations: []provisioningv1.NicConfiguration{{NumVfs: 1}},
			},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(flavor).Build()
		stored := &provisioningv1.DPUFlavor{}
		require.NoError(t, fakeClient.Get(context.Background(), crclient.ObjectKey{Namespace: "test-ns", Name: "flavor-1"}, stored))
		updated := stored.DeepCopy()
		updated.Spec.EWNicConfigurations[0].NumVfs = 8
		// The fake client does not bump generation. The apiserver does on this spec edit.
		updated.Generation = stored.Generation + 1
		require.NoError(t, fakeClient.Update(context.Background(), updated))

		var firstVfs, retryVfs atomic.Int32
		op := &NICProvisioning{
			dmsServer:            &fakeDMSServer{running: true},
			discoveredNICDevices: []nicconfigurationv1alpha1.NicDevice{newNicDevice("SN1", "0000:03:00.0")},
			applyRuntimeConfigFn: func(_ context.Context, optCtx *operations.Context, applied []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				flavor := optCtx.DPUFlavor
				vfs := int32(flavor.Spec.FirstEWNicConfiguration().NumVfs)
				if firstVfs.CompareAndSwap(0, vfs) {
					return failRuntimeConfig(applied, errors.New("apply failed"))
				}
				retryVfs.Store(vfs)
				return nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		optCtx := &operations.Context{
			Client: fakeClient,
			Options: opts.Options{
				DPUNamespace: "test-ns",
			},

			DeferredNVConfigParams: []operations.DeferredNVConfigParam{{Device: "0000:03:00.0", Params: "FOO=1"}},
			Status:                 newTestStatus(t, nil, provisioningv1.AgentStatus{}),
			DPUFlavor:              *stored,
		}

		optCtx.SetResolvedNVConfig(&operations.ResolvedNVConfig{})

		op.StartRuntimeConfigLoop(ctx, optCtx)
		require.Eventually(t, func() bool { return retryVfs.Load() != 0 }, time.Second, 10*time.Millisecond)
		cancel()
		require.NoError(t, op.Shutdown())

		assert.Equal(t, int32(1), firstVfs.Load())
		assert.Equal(t, int32(8), retryVfs.Load())
		sharedFlavor := optCtx.DPUFlavor
		assert.Equal(t, 1, sharedFlavor.Spec.FirstEWNicConfiguration().NumVfs)
		assert.Equal(t, []operations.DeferredNVConfigParam{{Device: "0000:03:00.0", Params: "FOO=1"}}, optCtx.DeferredNVConfigParams)
		assert.NotNil(t, optCtx.GetResolvedNVConfig())
	})

	t.Run("keeps the fetched DPUFlavor for a later reapply", func(t *testing.T) {
		originalRetry := RuntimeConfigRetryInterval
		originalCoalesce := CCTerminationCoalesceWindow
		RuntimeConfigRetryInterval = 10 * time.Millisecond
		CCTerminationCoalesceWindow = 20 * time.Millisecond
		t.Cleanup(func() {
			RuntimeConfigRetryInterval = originalRetry
			CCTerminationCoalesceWindow = originalCoalesce
		})

		scheme := runtime.NewScheme()
		utilruntime.Must(provisioningv1.AddToScheme(scheme))
		flavor := &provisioningv1.DPUFlavor{
			ObjectMeta: metav1.ObjectMeta{Name: "flavor-1", Namespace: "test-ns"},
			Spec:       provisioningv1.DPUFlavorSpec{EWNicConfigurations: []provisioningv1.NicConfiguration{{NumVfs: 1}}},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(flavor).Build()
		stored := &provisioningv1.DPUFlavor{}
		require.NoError(t, fakeClient.Get(context.Background(), crclient.ObjectKey{Namespace: "test-ns", Name: "flavor-1"}, stored))
		updated := stored.DeepCopy()
		updated.Spec.EWNicConfigurations[0].NumVfs = 8
		updated.Generation = stored.Generation + 1
		require.NoError(t, fakeClient.Update(context.Background(), updated))

		ccCh := make(chan string, 1)
		var firstVfs, retryVfs, reapplyVfs atomic.Int32
		op := &NICProvisioning{
			dmsServer:            &fakeDMSServer{running: true},
			ccTerminationCh:      ccCh,
			discoveredNICDevices: []nicconfigurationv1alpha1.NicDevice{newNicDevice("SN1", "0000:03:00.0")},
			applyRuntimeConfigFn: func(_ context.Context, optCtx *operations.Context, applied []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				flavor := optCtx.DPUFlavor
				vfs := int32(flavor.Spec.FirstEWNicConfiguration().NumVfs)
				if firstVfs.CompareAndSwap(0, vfs) {
					return failRuntimeConfig(applied, errors.New("apply failed"))
				}
				if retryVfs.CompareAndSwap(0, vfs) {
					return nil
				}
				reapplyVfs.Store(vfs)
				return nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		optCtx := &operations.Context{
			Client:  fakeClient,
			Options: opts.Options{DPUNamespace: "test-ns"},

			Status:    newTestStatus(t, nil, provisioningv1.AgentStatus{}),
			DPUFlavor: *stored,
		}

		op.StartRuntimeConfigLoop(ctx, optCtx)
		require.Eventually(t, func() bool { return retryVfs.Load() != 0 }, time.Second, 10*time.Millisecond)
		ccCh <- "mlx5_0"
		require.Eventually(t, func() bool { return reapplyVfs.Load() != 0 }, time.Second, 10*time.Millisecond)
		cancel()
		require.NoError(t, op.Shutdown())

		assert.Equal(t, int32(1), firstVfs.Load())
		assert.Equal(t, int32(8), retryVfs.Load())
		assert.Equal(t, int32(8), reapplyVfs.Load())
		sharedFlavor := optCtx.DPUFlavor
		assert.Equal(t, 1, sharedFlavor.Spec.FirstEWNicConfiguration().NumVfs)
	})

	t.Run("a newer shared DPUFlavor wins over the fetched one", func(t *testing.T) {
		originalRetry := RuntimeConfigRetryInterval
		originalCoalesce := CCTerminationCoalesceWindow
		RuntimeConfigRetryInterval = 10 * time.Millisecond
		CCTerminationCoalesceWindow = 20 * time.Millisecond
		t.Cleanup(func() {
			RuntimeConfigRetryInterval = originalRetry
			CCTerminationCoalesceWindow = originalCoalesce
		})

		scheme := runtime.NewScheme()
		utilruntime.Must(provisioningv1.AddToScheme(scheme))
		flavor := &provisioningv1.DPUFlavor{
			ObjectMeta: metav1.ObjectMeta{Name: "flavor-1", Namespace: "test-ns"},
			Spec:       provisioningv1.DPUFlavorSpec{EWNicConfigurations: []provisioningv1.NicConfiguration{{NumVfs: 1}}},
		}
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(flavor).Build()
		stored := &provisioningv1.DPUFlavor{}
		require.NoError(t, fakeClient.Get(context.Background(), crclient.ObjectKey{Namespace: "test-ns", Name: "flavor-1"}, stored))
		updated := stored.DeepCopy()
		updated.Spec.EWNicConfigurations[0].NumVfs = 8
		updated.Generation = stored.Generation + 1
		require.NoError(t, fakeClient.Update(context.Background(), updated))

		ccCh := make(chan string, 1)
		var calls atomic.Int32
		var retryVfs, reapplyVfs atomic.Int32
		op := &NICProvisioning{
			dmsServer:            &fakeDMSServer{running: true},
			ccTerminationCh:      ccCh,
			discoveredNICDevices: []nicconfigurationv1alpha1.NicDevice{newNicDevice("SN1", "0000:03:00.0")},
			applyRuntimeConfigFn: func(_ context.Context, applyCtx *operations.Context, applied []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				flavor := applyCtx.DPUFlavor
				vfs := int32(flavor.Spec.FirstEWNicConfiguration().NumVfs)
				switch calls.Add(1) {
				case 1:
					return failRuntimeConfig(applied, errors.New("apply failed"))
				case 2:
					retryVfs.Store(vfs)
					return nil
				default:
					reapplyVfs.Store(vfs)
					return nil
				}
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		optCtx := &operations.Context{
			Client:  fakeClient,
			Options: opts.Options{DPUNamespace: "test-ns"},

			Status:    newTestStatus(t, nil, provisioningv1.AgentStatus{}),
			DPUFlavor: *stored,
		}

		op.StartRuntimeConfigLoop(ctx, optCtx)
		require.Eventually(t, func() bool { return retryVfs.Load() == 8 }, time.Second, 10*time.Millisecond)

		newer := stored.DeepCopy()
		newer.Generation = stored.Generation + 2
		newer.Spec.EWNicConfigurations[0].NumVfs = 16
		newer.ResourceVersion = updated.ResourceVersion
		require.NoError(t, fakeClient.Update(ctx, newer))
		fetched, _, fetchErr := optCtx.FetchDPUFlavor(ctx)
		require.NoError(t, fetchErr)
		optCtx.DPUFlavor = *fetched
		ccCh <- "mlx5_0"
		require.Eventually(t, func() bool { return reapplyVfs.Load() != 0 }, time.Second, 10*time.Millisecond)
		cancel()
		require.NoError(t, op.Shutdown())

		assert.Equal(t, int32(16), reapplyVfs.Load())
		shared := optCtx.DPUFlavor
		assert.Equal(t, 16, shared.Spec.FirstEWNicConfiguration().NumVfs)
	})

	t.Run("a failed flavor GET keeps the fetched DPUFlavor", func(t *testing.T) {
		originalRetry := RuntimeConfigRetryInterval
		RuntimeConfigRetryInterval = 10 * time.Millisecond
		t.Cleanup(func() { RuntimeConfigRetryInterval = originalRetry })

		scheme := runtime.NewScheme()
		utilruntime.Must(provisioningv1.AddToScheme(scheme))
		flavor := &provisioningv1.DPUFlavor{
			ObjectMeta: metav1.ObjectMeta{Name: "flavor-1", Namespace: "test-ns"},
			Spec:       provisioningv1.DPUFlavorSpec{EWNicConfigurations: []provisioningv1.NicConfiguration{{NumVfs: 1}}},
		}
		var getFail atomic.Bool
		fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(flavor).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c crclient.WithWatch, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
				if getFail.Load() {
					return errors.New("get failed")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
		stored := &provisioningv1.DPUFlavor{}
		require.NoError(t, fakeClient.Get(context.Background(), crclient.ObjectKey{Namespace: "test-ns", Name: "flavor-1"}, stored))
		updated := stored.DeepCopy()
		updated.Spec.EWNicConfigurations[0].NumVfs = 8
		updated.Generation = stored.Generation + 1
		require.NoError(t, fakeClient.Update(context.Background(), updated))

		var applies atomic.Int32
		var secondVfs, thirdVfs atomic.Int32
		op := &NICProvisioning{
			dmsServer:            &fakeDMSServer{running: true},
			discoveredNICDevices: []nicconfigurationv1alpha1.NicDevice{newNicDevice("SN1", "0000:03:00.0")},
			applyRuntimeConfigFn: func(_ context.Context, applyCtx *operations.Context, applied []nicconfigurationv1alpha1.NicDevice) []runtimeConfigDeviceResult {
				flavor := applyCtx.DPUFlavor
				vfs := int32(flavor.Spec.FirstEWNicConfiguration().NumVfs)
				switch applies.Add(1) {
				case 1:
					return failRuntimeConfig(applied, errors.New("apply failed"))
				case 2:
					secondVfs.Store(vfs)
					getFail.Store(true)
					return failRuntimeConfig(applied, errors.New("apply failed"))
				default:
					thirdVfs.Store(vfs)
					return nil
				}
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		optCtx := &operations.Context{
			Client:  fakeClient,
			Options: opts.Options{DPUNamespace: "test-ns"},

			Status:    newTestStatus(t, nil, provisioningv1.AgentStatus{}),
			DPUFlavor: *stored,
		}

		op.StartRuntimeConfigLoop(ctx, optCtx)
		require.Eventually(t, func() bool { return thirdVfs.Load() != 0 }, time.Second, 10*time.Millisecond)
		cancel()
		require.NoError(t, op.Shutdown())

		assert.Equal(t, int32(8), secondVfs.Load())
		assert.Equal(t, int32(8), thirdVfs.Load())
		sharedFlavor := optCtx.DPUFlavor
		assert.Equal(t, 1, sharedFlavor.Spec.FirstEWNicConfiguration().NumVfs)
	})
}

func TestNewerFlavor(t *testing.T) {
	shared := &provisioningv1.DPUFlavor{ObjectMeta: metav1.ObjectMeta{Name: "flavor-1", Generation: 1, ResourceVersion: "9"}}
	remembered := shared.DeepCopy()
	remembered.Generation = 2
	remembered.ResourceVersion = "1"

	assert.Same(t, remembered, newerFlavor(shared, remembered))

	shared.Generation = 3
	assert.Same(t, shared, newerFlavor(shared, remembered))

	shared.Generation = 2
	shared.ResourceVersion = "100"
	assert.Same(t, remembered, newerFlavor(shared, remembered))
}

func TestNICProvisioning_applyNVConfigAndUpdateStatus(t *testing.T) {
	t.Run("sets EWNICNVConfigApplied true on success", func(t *testing.T) {
		op := &NICProvisioning{
			applyNVConfigFn: func(_ context.Context, _ *operations.Context) error { return nil },
		}
		ctx := &operations.Context{
			Status: newTestStatus(t, nil, provisioningv1.AgentStatus{Conditions: []metav1.Condition{}}),
		}

		require.NoError(t, op.applyNVConfigAndUpdateStatus(context.Background(), ctx))
		require.Len(t, ctx.Status.GetLocal().Conditions, 1)
		assert.Equal(t, cutil.AgentCondEWNICNVConfigApplied, ctx.Status.GetLocal().Conditions[0].Type)
		assert.Equal(t, metav1.ConditionTrue, ctx.Status.GetLocal().Conditions[0].Status)
		assert.Equal(t, "NICNVConfigApplied", ctx.Status.GetLocal().Conditions[0].Reason)
	})

	t.Run("sets EWNICNVConfigApplied false on failure", func(t *testing.T) {
		op := &NICProvisioning{
			applyNVConfigFn: func(_ context.Context, _ *operations.Context) error { return errors.New("nvconfig apply failed") },
		}
		ctx := &operations.Context{
			Status: newTestStatus(t, nil, provisioningv1.AgentStatus{Conditions: []metav1.Condition{}}),
		}

		err := op.applyNVConfigAndUpdateStatus(context.Background(), ctx)
		require.Error(t, err)
		require.Len(t, ctx.Status.GetLocal().Conditions, 1)
		assert.Equal(t, cutil.AgentCondEWNICNVConfigApplied, ctx.Status.GetLocal().Conditions[0].Type)
		assert.Equal(t, metav1.ConditionFalse, ctx.Status.GetLocal().Conditions[0].Status)
		assert.Equal(t, "NICNVConfigApplyFailed", ctx.Status.GetLocal().Conditions[0].Reason)
	})
}

func TestIsNICFirmwareSourceConfigured(t *testing.T) {
	assert.False(t, isNICFirmwareSourceConfigured(nil))
	assert.False(t, isNICFirmwareSourceConfigured(&provisioningv1.BlueFieldSoftware{}))
	assert.False(t, isNICFirmwareSourceConfigured(&provisioningv1.BlueFieldSoftware{
		Spec: provisioningv1.BlueFieldSpec{PlatformPldmFwBundle: ptr.To("  ")},
	}))
	assert.False(t, isNICFirmwareSourceConfigured(&provisioningv1.BlueFieldSoftware{
		Spec: provisioningv1.BlueFieldSpec{PldmFwBundle: map[string]string{"MT_0000001665": "https://example.com/fw.fwpkg"}},
	}))
	assert.True(t, isNICFirmwareSourceConfigured(&provisioningv1.BlueFieldSoftware{
		Spec: provisioningv1.BlueFieldSpec{PlatformPldmFwBundle: ptr.To("https://example.com/fw.fwpkg")},
	}))
	assert.True(t, isNICFirmwareSourceConfigured(&provisioningv1.BlueFieldSoftware{
		Spec: provisioningv1.BlueFieldSpec{NicFw: ptr.To("https://example.com/nic-fw.fwpkg")},
	}))
}

func TestResolveNICFirmwareDownloadURL(t *testing.T) {
	t.Run("defaults registry URL scheme to HTTPS", func(t *testing.T) {
		got, err := resolveNICFirmwareDownloadURL("10.233.14.188:8082", "/bfb/components/fw.bin")
		require.NoError(t, err)
		assert.Equal(t, "https://10.233.14.188:8082/bfb/components/fw.bin", got)
	})

	t.Run("keeps absolute firmware URL", func(t *testing.T) {
		got, err := resolveNICFirmwareDownloadURL("10.233.14.188:8082", "https://registry.example.com/fw.bin")
		require.NoError(t, err)
		assert.Equal(t, "https://registry.example.com/fw.bin", got)
	})

	t.Run("joins a registry URL with an IPv6 host in brackets", func(t *testing.T) {
		got, err := resolveNICFirmwareDownloadURL("https://[fd00:10:110::20]:30443", "/bfb/components/fw.bin")
		require.NoError(t, err)
		assert.Equal(t, "https://[fd00:10:110::20]:30443/bfb/components/fw.bin", got)
	})

	t.Run("rejects a registry URL with an IPv6 host without brackets", func(t *testing.T) {
		_, err := resolveNICFirmwareDownloadURL("https://fd00:10:110::20", "/bfb/components/fw.bin")
		require.Error(t, err)
	})
}

func TestNICProvisioning_ensureNICFirmwareImageSignature(t *testing.T) {
	t.Run("does nothing when flint query succeeds", func(t *testing.T) {
		runner := &fakeBashRunner{}
		op := &NICProvisioning{runBash: runner.run}

		require.NoError(t, op.ensureNICFirmwareImageSignature("/tmp/fw.bin"))
		assert.Equal(t, []string{"flint -i '/tmp/fw.bin' q"}, runner.commands)
	})

	t.Run("writes signature words when flint reports invalid image signature", func(t *testing.T) {
		runner := &fakeBashSequenceRunner{
			results: []fakeBashResult{
				{stderr: invalidImageSignature, err: errors.New("exit status 1")},
				{},
				{},
				{},
				{},
			},
		}
		op := &NICProvisioning{runBash: runner.run}

		require.NoError(t, op.ensureNICFirmwareImageSignature("/tmp/fw.bin"))
		assert.Equal(t, []string{
			"flint -i '/tmp/fw.bin' q",
			"flint -i '/tmp/fw.bin' ww 0x0 0x4d544657",
			"flint -i '/tmp/fw.bin' ww 0x4 0xabcdef00",
			"flint -i '/tmp/fw.bin' ww 0x8 0xfade1234",
			"flint -i '/tmp/fw.bin' ww 0xc 0x5678dead",
		}, runner.commands)
	})

	t.Run("returns non-signature flint query errors", func(t *testing.T) {
		runner := &fakeBashRunner{
			stderr: "some other flint error",
			err:    errors.New("exit status 1"),
		}
		op := &NICProvisioning{runBash: runner.run}

		err := op.ensureNICFirmwareImageSignature("/tmp/fw.bin")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "some other flint error")
		assert.Equal(t, []string{"flint -i '/tmp/fw.bin' q"}, runner.commands)
	})

	t.Run("returns error when writing signature word fails", func(t *testing.T) {
		runner := &fakeBashSequenceRunner{
			results: []fakeBashResult{
				{stderr: invalidImageSignature, err: errors.New("exit status 1")},
				{},
				{stderr: "write failed", err: errors.New("exit status 1")},
			},
		}
		op := &NICProvisioning{runBash: runner.run}

		err := op.ensureNICFirmwareImageSignature("/tmp/fw.bin")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "0x4")
		assert.Contains(t, err.Error(), "write failed")
		assert.Equal(t, []string{
			"flint -i '/tmp/fw.bin' q",
			"flint -i '/tmp/fw.bin' ww 0x0 0x4d544657",
			"flint -i '/tmp/fw.bin' ww 0x4 0xabcdef00",
		}, runner.commands)
	})
}

func TestFilterCX9Devices(t *testing.T) {
	devices := map[string]nicconfigurationv1alpha1.NicDevice{
		"0000:01:00.0": {
			Status: nicconfigurationv1alpha1.NicDeviceStatus{
				SerialNumber: "cx9-1",
				Type:         "1025",
			},
		},
		"0000:02:00.0": {
			Status: nicconfigurationv1alpha1.NicDeviceStatus{
				SerialNumber: "cx8-1",
				Type:         "1024",
			},
		},
		"0000:03:00.0": {
			Status: nicconfigurationv1alpha1.NicDeviceStatus{
				SerialNumber: "cx9-2",
				Type:         " 1025 ",
			},
		},
	}

	filtered := filterCX9Devices(devices)
	require.Len(t, filtered, 2)
	filteredSerialNumbers := []string{
		filtered[0].Status.SerialNumber,
		filtered[1].Status.SerialNumber,
	}
	assert.ElementsMatch(t, []string{"cx9-1", "cx9-2"}, filteredSerialNumbers)
}

func TestBuildEWNicConfigurationTemplate(t *testing.T) {
	t.Run("returns nil when flavor nic config is nil", func(t *testing.T) {
		assert.Nil(t, buildEWNicConfigurationTemplate(nil))
	})

	t.Run("maps linkType-based flavor nic config fields to NCO config template", func(t *testing.T) {
		cfg := &provisioningv1.NicConfiguration{
			NumVfs:   1,
			LinkType: provisioningv1.LinkTypeEthernet,
			Force:    true,
			RawNvConfig: []provisioningv1.NvConfigParam{
				{
					Name:  "A",
					Value: "1",
				},
			},
		}

		template := buildEWNicConfigurationTemplate(cfg)
		require.NotNil(t, template)
		assert.Equal(t, cfg.NumVfs, template.NumVfs)
		assert.Equal(t, nicconfigurationv1alpha1.LinkTypeEnum("Ethernet"), template.LinkType)
		assert.Equal(t, []nicconfigurationv1alpha1.NvConfigParam{
			{
				Name:  "A",
				Value: "1",
			},
		}, template.RawNvConfig)
		assert.Nil(t, template.NetworkBay)
	})

	t.Run("maps networkBay-based flavor nic config fields to NCO config template", func(t *testing.T) {
		cfg := &provisioningv1.NicConfiguration{
			NumVfs: 1,
			NetworkBay: &provisioningv1.NetworkBaySpec{
				Conf: "nb-template",
			},
			Force: true,
			RawNvConfig: []provisioningv1.NvConfigParam{
				{
					Name:  "A",
					Value: "1",
				},
			},
		}

		template := buildEWNicConfigurationTemplate(cfg)
		require.NotNil(t, template)
		assert.Equal(t, cfg.NumVfs, template.NumVfs)
		assert.Equal(t, &nicconfigurationv1alpha1.NetworkBaySpec{
			Conf: "nb-template",
		}, template.NetworkBay)
		assert.Equal(t, []nicconfigurationv1alpha1.NvConfigParam{
			{
				Name:  "A",
				Value: "1",
			},
		}, template.RawNvConfig)
		assert.Empty(t, template.LinkType)
	})

	t.Run("maps spectrumXOptimized fields to NCO config template", func(t *testing.T) {
		cfg := &provisioningv1.NicConfiguration{
			NumVfs:   1,
			LinkType: provisioningv1.LinkTypeEthernet,
			SpectrumXOptimized: &provisioningv1.SpectrumXOptimizedSpec{
				Enabled:        true,
				Version:        "RA2.2",
				Overlay:        "l3",
				MultiplaneMode: "hwplb",
				NumberOfPlanes: 2,
			},
		}

		template := buildEWNicConfigurationTemplate(cfg)
		require.NotNil(t, template)
		assert.Equal(t, &nicconfigurationv1alpha1.SpectrumXOptimizedSpec{
			Enabled:        true,
			Version:        "RA2.2",
			Overlay:        "l3",
			MultiplaneMode: "hwplb",
			NumberOfPlanes: 2,
		}, template.SpectrumXOptimized)
	})
}

func TestWarnUnrecognizedNetworkBayTargets(t *testing.T) {
	t.Run("does nothing when networkBay is not requested", func(t *testing.T) {
		require.NotPanics(t, func() {
			warnUnrecognizedNetworkBayTargets(nil, []nicconfigurationv1alpha1.NicDevice{
				newNicDevice("cx9-1", "0000:3b:00.0"),
			})
		})
	})

	t.Run("does nothing when all devices are recognized as network bay", func(t *testing.T) {
		cfg := &provisioningv1.NicConfiguration{
			NetworkBay: &provisioningv1.NetworkBaySpec{
				Conf: "nb-template",
			},
		}
		devices := []nicconfigurationv1alpha1.NicDevice{
			{
				Status: nicconfigurationv1alpha1.NicDeviceStatus{
					SerialNumber: "cx9-1",
					Type:         cx9NICDeviceType,
					Ports:        []nicconfigurationv1alpha1.NicDevicePortSpec{{PCI: "0000:3b:00.0"}},
					NetworkBay:   &nicconfigurationv1alpha1.NicDeviceNetworkBayStatus{Asic: 0},
				},
			},
		}
		require.NotPanics(t, func() {
			warnUnrecognizedNetworkBayTargets(cfg, devices)
		})
	})

	t.Run("logs warning and does not error when a target device is not recognized as network bay", func(t *testing.T) {
		cfg := &provisioningv1.NicConfiguration{
			NetworkBay: &provisioningv1.NetworkBaySpec{
				Conf: "nb-template",
			},
		}
		devices := []nicconfigurationv1alpha1.NicDevice{
			{
				Status: nicconfigurationv1alpha1.NicDeviceStatus{
					SerialNumber: "cx9-1",
					Type:         cx9NICDeviceType,
					Ports:        []nicconfigurationv1alpha1.NicDevicePortSpec{{PCI: "0000:3b:00.0"}},
					NetworkBay:   &nicconfigurationv1alpha1.NicDeviceNetworkBayStatus{Asic: 0},
				},
			},
			newNicDevice("cx9-2", "0000:af:00.0"),
		}
		require.NotPanics(t, func() {
			warnUnrecognizedNetworkBayTargets(cfg, devices)
		})
	})
}

func TestEnsureMSTStarted(t *testing.T) {
	t.Run("runs mst start", func(t *testing.T) {
		runner := &fakeBashRunner{stdout: "MST start completed successfully"}
		op := &NICProvisioning{runBash: runner.run}

		require.NoError(t, op.ensureMSTStarted())
		assert.Equal(t, []string{startMSTCommand}, runner.commands)
	})

	t.Run("returns error when mst start fails", func(t *testing.T) {
		runner := &fakeBashRunner{stderr: "failed to load mst module", err: errors.New("exit status 1")}
		op := &NICProvisioning{runBash: runner.run}

		err := op.ensureMSTStarted()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to start MST")
		assert.Contains(t, err.Error(), "failed to load mst module")
	})
}

func TestStopSystemDMSDServiceIfExists(t *testing.T) {
	t.Run("skips disable when dmsd service is not found", func(t *testing.T) {
		runner := &fakeBashRunner{stdout: "not-found\n"}
		op := &NICProvisioning{runBash: runner.run}

		require.NoError(t, op.stopSystemDMSDServiceIfExists())
		assert.Equal(t, []string{"systemctl show dmsd.service --property=LoadState --value"}, runner.commands)
	})

	t.Run("disables and stops dmsd without masking", func(t *testing.T) {
		runner := &fakeBashSequenceRunner{
			results: []fakeBashResult{
				{stdout: "loaded\n"},
				{},
			},
		}
		op := &NICProvisioning{runBash: runner.run}

		require.NoError(t, op.stopSystemDMSDServiceIfExists())
		assert.Equal(t, []string{
			"systemctl show dmsd.service --property=LoadState --value",
			"systemctl disable --now dmsd.service",
		}, runner.commands)
	})
}

type fakeBashRunner struct {
	commands []string
	stdout   string
	stderr   string
	err      error
}

func (f *fakeBashRunner) run(cmd string) (bytes.Buffer, bytes.Buffer, error) {
	f.commands = append(f.commands, cmd)
	var stdout, stderr bytes.Buffer
	stdout.WriteString(f.stdout)
	stderr.WriteString(f.stderr)
	return stdout, stderr, f.err
}

type fakeBashResult struct {
	stdout string
	stderr string
	err    error
}

type fakeBashSequenceRunner struct {
	commands []string
	results  []fakeBashResult
}

func (f *fakeBashSequenceRunner) run(cmd string) (bytes.Buffer, bytes.Buffer, error) {
	f.commands = append(f.commands, cmd)
	var result fakeBashResult
	if len(f.results) > 0 {
		result = f.results[0]
		f.results = f.results[1:]
	}
	var stdout, stderr bytes.Buffer
	stdout.WriteString(result.stdout)
	stderr.WriteString(result.stderr)
	return stdout, stderr, result.err
}

func newNicDevice(serialNumber string, pciAddresses ...string) nicconfigurationv1alpha1.NicDevice {
	ports := make([]nicconfigurationv1alpha1.NicDevicePortSpec, 0, len(pciAddresses))
	for _, pci := range pciAddresses {
		ports = append(ports, nicconfigurationv1alpha1.NicDevicePortSpec{PCI: pci})
	}
	return nicconfigurationv1alpha1.NicDevice{
		Status: nicconfigurationv1alpha1.NicDeviceStatus{
			SerialNumber: serialNumber,
			Type:         cx9NICDeviceType,
			Ports:        ports,
		},
	}
}

func TestNICProvisioning_configureRestrictedMode(t *testing.T) {
	const restrictArgs = "r --disable_tracer --disable_counter_rd --disable_port_owner"

	t.Run("runs mlxprivhost once per device using first port PCI", func(t *testing.T) {
		runner := &fakeBashRunner{}
		op := &NICProvisioning{
			runBash: runner.run,
			discoveredNICDevices: []nicconfigurationv1alpha1.NicDevice{
				newNicDevice("cx9-1", "0000:3b:00.0", "0000:3b:00.1"),
				newNicDevice("cx9-2", "0000:af:00.0", "0000:af:00.1"),
			},
		}

		require.NoError(t, op.configureRestrictedMode(context.Background(), &operations.Context{}))
		assert.Equal(t, []string{
			"mlxprivhost -d 0000:3b:00.0 " + restrictArgs,
			"mlxprivhost -d 0000:af:00.0 " + restrictArgs,
		}, runner.commands)
	})

	t.Run("trims whitespace around PCI address", func(t *testing.T) {
		runner := &fakeBashRunner{}
		op := &NICProvisioning{
			runBash: runner.run,
			discoveredNICDevices: []nicconfigurationv1alpha1.NicDevice{
				newNicDevice("cx9-1", "  0000:3b:00.0  "),
			},
		}

		require.NoError(t, op.configureRestrictedMode(context.Background(), &operations.Context{}))
		assert.Equal(t, []string{"mlxprivhost -d 0000:3b:00.0 " + restrictArgs}, runner.commands)
	})

	t.Run("returns error when no devices discovered", func(t *testing.T) {
		op := &NICProvisioning{runBash: (&fakeBashRunner{}).run}

		err := op.configureRestrictedMode(context.Background(), &operations.Context{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no discovered NIC devices")
	})

	t.Run("returns error when device has no ports", func(t *testing.T) {
		runner := &fakeBashRunner{}
		op := &NICProvisioning{
			runBash: runner.run,
			discoveredNICDevices: []nicconfigurationv1alpha1.NicDevice{
				newNicDevice("cx9-noport"),
			},
		}

		err := op.configureRestrictedMode(context.Background(), &operations.Context{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cx9-noport")
		assert.Empty(t, runner.commands)
	})

	t.Run("returns error when first port PCI is empty", func(t *testing.T) {
		runner := &fakeBashRunner{}
		op := &NICProvisioning{
			runBash: runner.run,
			discoveredNICDevices: []nicconfigurationv1alpha1.NicDevice{
				newNicDevice("cx9-emptypci", "   "),
			},
		}

		err := op.configureRestrictedMode(context.Background(), &operations.Context{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cx9-emptypci")
		assert.Empty(t, runner.commands)
	})

	t.Run("returns command failure with device context", func(t *testing.T) {
		runner := &fakeBashRunner{
			stdout: "some stdout",
			stderr: "boom stderr",
			err:    errors.New("exit status 1"),
		}
		op := &NICProvisioning{
			runBash: runner.run,
			discoveredNICDevices: []nicconfigurationv1alpha1.NicDevice{
				newNicDevice("cx9-fail", "0000:3b:00.0"),
			},
		}

		err := op.configureRestrictedMode(context.Background(), &operations.Context{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cx9-fail")
		assert.Contains(t, err.Error(), "0000:3b:00.0")
		assert.Contains(t, err.Error(), "boom stderr")
	})
}

func TestRequestRuntimeReapplyDoesNotBlock(t *testing.T) {
	op := &NICProvisioning{}
	op.requestRuntimeReapply()

	op.reapplyCh = make(chan struct{}, 1)
	op.requestRuntimeReapply()
	op.requestRuntimeReapply()
	select {
	case <-op.reapplyCh:
	default:
		t.Fatal("expected one buffered reapply signal")
	}
}
