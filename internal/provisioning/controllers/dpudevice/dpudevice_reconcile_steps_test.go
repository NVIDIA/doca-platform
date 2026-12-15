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
	"maps"
	"reflect"
	goruntime "runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rfclient "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/pkg/conditions"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// stepsTestNamespace is the namespace of the objects in the reconcile step tests.
const stepsTestNamespace = "steps-test"

// failingClientProvider is a ClientProvider that never yields a BMC client, so a step that needs
// the BMC fails without any network access.
type failingClientProvider struct{}

var _ rfclient.ClientProvider = &failingClientProvider{}

// AcquireForDevice always fails with a plain error that is not a certificate trust failure.
func (failingClientProvider) AcquireForDevice(context.Context, string, *provisioningv1.DPUDevice) (*rfclient.Client, error) {
	return nil, errors.New("BMC unreachable")
}

// RetireEndpoint does nothing.
func (failingClientProvider) RetireEndpoint(string) {}

// stepsTestScheme returns a scheme with the types the reconcile step tests store.
func stepsTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		provisioningv1.AddToScheme,
		operatorv1.AddToScheme,
		corev1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatalf("building scheme: %v", err)
		}
	}
	return scheme
}

// stepsTestClient returns a fake client that stores objs.
func stepsTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(stepsTestScheme(t)).WithObjects(objs...).Build()
}

// stepsTestDevice returns a DPUDevice with a BMC address in spec and status.
func stepsTestDevice() *provisioningv1.DPUDevice {
	return &provisioningv1.DPUDevice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpu-1",
			Namespace: stepsTestNamespace,
			Labels:    map[string]string{},
		},
		Spec: provisioningv1.DPUDeviceSpec{
			SerialNumber: "MT0000000001",
			BMCIP:        ptr.To("10.0.0.1"),
			BMCPort:      ptr.To(uint32(443)),
		},
		Status: provisioningv1.DPUDeviceStatus{
			BMCIP:   ptr.To("10.0.0.1"),
			BMCPort: ptr.To(uint32(443)),
		},
	}
}

// TestSerialNumberRequiredWithoutRedfishDiscovery checks that a device that is not discovered
// over Redfish and has no serial number stops without being Discovered or Ready, and that it goes
// on once the serial number is set.
func TestSerialNumberRequiredWithoutRedfishDiscovery(t *testing.T) {
	cases := map[string]struct {
		installInterface *operatorv1.ProvisioningInstallInterface
		labels           map[string]string
		// stopsWithSerial is whether the step stops once the serial number is set.
		stopsWithSerial bool
	}{
		"host agent install": {
			installInterface: &operatorv1.ProvisioningInstallInterface{InstallViaHostAgent: &operatorv1.InstallViaHostAgent{}},
			stopsWithSerial:  true,
		},
		"skip-hw-provisioning label": {
			installInterface: &operatorv1.ProvisioningInstallInterface{InstallViaRedfish: &operatorv1.InstallViaRedfish{}},
			labels:           map[string]string{provisioningv1.DPUDeviceLabelSkipHWProvisioning: labelValueTrue},
		},
	}
	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			device := stepsTestDevice()
			device.Spec.SerialNumber = ""
			device.Labels = tt.labels
			state := &reconcileState{operatorConfig: operatorConfigWith(tt.installInterface)}
			_, stop, err := (&DPUDeviceReconciler{}).applyInstallInterface(context.Background(), device, state)
			if !stop || err != nil {
				t.Fatalf("stop=%v err=%v, want the step to stop without an error", stop, err)
			}
			discovered := findCondition(device, string(provisioningv1.ConditionDpuDeviceDiscovered))
			if discovered == nil || discovered.Status != metav1.ConditionFalse || !strings.Contains(discovered.Message, "spec.serialNumber is required") {
				t.Fatalf("Discovered = %+v, want False with the serial number message", discovered)
			}
			if got := conditionStatus(device, string(provisioningv1.ConditionDpuDeviceReady)); got == metav1.ConditionTrue {
				t.Fatal("a device without a serial number is Ready")
			}

			device = stepsTestDevice()
			maps.Copy(device.Labels, tt.labels)
			_, stop, err = (&DPUDeviceReconciler{}).applyInstallInterface(context.Background(), device, state)
			if stop != tt.stopsWithSerial || err != nil {
				t.Fatalf("with a serial number: stop=%v err=%v, want stop=%v and no error", stop, err, tt.stopsWithSerial)
			}
			if discovered := findCondition(device, string(provisioningv1.ConditionDpuDeviceDiscovered)); discovered != nil && discovered.Status == metav1.ConditionFalse {
				t.Fatalf("Discovered = %+v, want no serial number wait", discovered)
			}
		})
	}
}

// operatorConfigWith returns a DPFOperatorConfig with installInterface.
func operatorConfigWith(installInterface *operatorv1.ProvisioningInstallInterface) *operatorv1.DPFOperatorConfig {
	return &operatorv1.DPFOperatorConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "dpfoperatorconfig",
			Namespace: stepsTestNamespace,
		},
		Spec: operatorv1.DPFOperatorConfigSpec{
			ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{
				InstallInterface: installInterface,
			},
		},
	}
}

// redfishOperatorConfig returns a DPFOperatorConfig that installs DPUs through Redfish.
func redfishOperatorConfig() *operatorv1.DPFOperatorConfig {
	return operatorConfigWith(&operatorv1.ProvisioningInstallInterface{
		InstallViaRedfish: &operatorv1.InstallViaRedfish{},
	})
}

// conditionStatus returns the status of the condition conditionType on dpuDevice, or "" when the
// condition is not set.
func conditionStatus(dpuDevice *provisioningv1.DPUDevice, conditionType string) metav1.ConditionStatus {
	if cond := findCondition(dpuDevice, conditionType); cond != nil {
		return cond.Status
	}
	return ""
}

// stepName returns the method name of a step, such as "prepareDevice".
func stepName(step reconcileStep) string {
	name := goruntime.FuncForPC(reflect.ValueOf(step).Pointer()).Name()
	name = strings.TrimSuffix(name, "-fm")
	return name[strings.LastIndex(name, ".")+1:]
}

// TestReconcileStepsOrder pins the order of the reconcile steps. Moving a step changes what
// reconcile does, so update this list only together with a deliberate change of the order.
func TestReconcileStepsOrder(t *testing.T) {
	want := []string{
		"prepareDevice",
		"attachDPUNode",
		"loadOperatorConfig",
		"syncSPIFFEEntry",
		"applyInstallInterface",
		"skipHWProvisioningIfLabeled",
		"requireBMCIP",
		"reconcileBMCAddress",
		"checkCredentialModeSwitch",
		"checkCredentialSecretUniqueness",
		"ensureInitialized",
		"ensureDiscovered",
		"markReady",
		"reconcileServerCertificate",
		"reconcileCATrust",
		"syncDynamicFields",
		"reconcileUEFIPassword",
	}
	steps := (&DPUDeviceReconciler{}).reconcileSteps()
	got := make([]string, 0, len(steps))
	for _, step := range steps {
		got = append(got, stepName(step))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("reconcile steps = %v, want %v", got, want)
	}
}

// TestRunReconcileSteps checks that the runner stops at the first step that asks to stop or
// fails, returns that step's result and error, and runs every step otherwise.
func TestRunReconcileSteps(t *testing.T) {
	errStep := errors.New("step failed")
	type outcome struct {
		result ctrl.Result
		stop   bool
		err    error
	}
	tests := []struct {
		name        string
		outcomes    []outcome
		wantRan     int
		wantStopped bool
		wantResult  ctrl.Result
		wantErr     error
	}{
		{
			name:     "every step continues",
			outcomes: []outcome{{}, {result: ctrl.Result{RequeueAfter: time.Minute}}, {}},
			wantRan:  3,
		},
		{
			name: "a step stops with a result",
			outcomes: []outcome{
				{},
				{
					result: ctrl.Result{RequeueAfter: 30 * time.Second},
					stop:   true,
				},
				{},
			},
			wantRan:     2,
			wantStopped: true,
			wantResult:  ctrl.Result{RequeueAfter: 30 * time.Second},
		},
		{
			name:        "an error stops even when the step does not ask to stop",
			outcomes:    []outcome{{err: errStep}, {}},
			wantRan:     1,
			wantStopped: true,
			wantErr:     errStep,
		},
		{
			name: "a stopping step returns its result together with its error",
			outcomes: []outcome{
				{
					result: ctrl.Result{RequeueAfter: time.Second},
					stop:   true,
					err:    errStep,
				},
				{},
			},
			wantRan:     1,
			wantStopped: true,
			wantResult:  ctrl.Result{RequeueAfter: time.Second},
			wantErr:     errStep,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ran := 0
			steps := make([]reconcileStep, 0, len(tt.outcomes))
			for _, o := range tt.outcomes {
				steps = append(steps, func(context.Context, *provisioningv1.DPUDevice, *reconcileState) (ctrl.Result, bool, error) {
					ran++
					return o.result, o.stop, o.err
				})
			}
			result, stopped, err := runReconcileSteps(context.Background(), stepsTestDevice(), &reconcileState{}, steps)
			if ran != tt.wantRan || stopped != tt.wantStopped || result != tt.wantResult || !errors.Is(err, tt.wantErr) {
				t.Fatalf("ran=%d stopped=%v result=%+v err=%v, want ran=%d stopped=%v result=%+v err=%v",
					ran, stopped, result, err, tt.wantRan, tt.wantStopped, tt.wantResult, tt.wantErr)
			}
		})
	}
}

// TestPrepareDevice checks that the device gets a label map and that a CMX device found before
// the hostless label existed is corrected.
func TestPrepareDevice(t *testing.T) {
	device := stepsTestDevice()
	device.Labels = nil
	device.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX

	_, stop, err := (&DPUDeviceReconciler{}).prepareDevice(context.Background(), device, &reconcileState{})
	if stop || err != nil {
		t.Fatalf("stop=%v err=%v", stop, err)
	}
	if device.Labels[cutil.DPUDeviceHostlessLabel] != labelValueTrue {
		t.Fatalf("labels = %v, want the hostless label", device.Labels)
	}
}

// TestAttachDPUNode checks that reconcile waits while no DPUNode lists the device, and continues
// once one does.
func TestAttachDPUNode(t *testing.T) {
	t.Run("no DPUNode", func(t *testing.T) {
		device := stepsTestDevice()
		r := &DPUDeviceReconciler{Client: stepsTestClient(t)}
		result, stop, err := r.attachDPUNode(context.Background(), device, &reconcileState{})
		if !stop || err != nil || result != (ctrl.Result{}) {
			t.Fatalf("result=%+v stop=%v err=%v", result, stop, err)
		}
		if got := conditionStatus(device, string(provisioningv1.ConditionDpuDeviceNodeAttached)); got != metav1.ConditionFalse {
			t.Fatalf("NodeAttached = %q, want False", got)
		}
	})

	t.Run("listed by a DPUNode", func(t *testing.T) {
		device := stepsTestDevice()
		node := &provisioningv1.DPUNode{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "node-1",
				Namespace: stepsTestNamespace,
			},
			Spec: provisioningv1.DPUNodeSpec{
				DPUs: []provisioningv1.DPURef{{Name: device.Name}},
			},
		}
		r := &DPUDeviceReconciler{Client: stepsTestClient(t, node)}
		_, stop, err := r.attachDPUNode(context.Background(), device, &reconcileState{})
		if stop || err != nil {
			t.Fatalf("stop=%v err=%v", stop, err)
		}
		if device.Labels[provisioningv1.DPUNodeNameLabel] != node.Name {
			t.Fatalf("labels = %v, want the DPUNode name label", device.Labels)
		}
	})
}

// TestLoadOperatorConfig checks that the step records the DPFOperatorConfig, and stops when
// there is none.
func TestLoadOperatorConfig(t *testing.T) {
	t.Run("config present", func(t *testing.T) {
		state := &reconcileState{}
		r := &DPUDeviceReconciler{Client: stepsTestClient(t, redfishOperatorConfig())}
		_, stop, err := r.loadOperatorConfig(context.Background(), stepsTestDevice(), state)
		if stop || err != nil {
			t.Fatalf("stop=%v err=%v", stop, err)
		}
		if state.operatorConfig == nil || state.operatorConfig.Name != "dpfoperatorconfig" {
			t.Fatalf("operatorConfig = %+v", state.operatorConfig)
		}
	})

	t.Run("config missing", func(t *testing.T) {
		r := &DPUDeviceReconciler{Client: stepsTestClient(t)}
		_, stop, err := r.loadOperatorConfig(context.Background(), stepsTestDevice(), &reconcileState{})
		if !stop || !errors.Is(err, utils.ErrDPFOperatorConfigNotFound) {
			t.Fatalf("stop=%v err=%v", stop, err)
		}
	})
}

// TestApplyInstallInterface checks the install interface decision and the BMC address copy.
func TestApplyInstallInterface(t *testing.T) {
	tests := []struct {
		name             string
		installInterface *operatorv1.ProvisioningInstallInterface
		skipLabel        bool
		wantStop         bool
		wantRedfish      bool
		wantIssuedFor    *string
	}{
		{
			name:             "Redfish tracks the certificate address on a BMC IP change",
			installInterface: &operatorv1.ProvisioningInstallInterface{InstallViaRedfish: &operatorv1.InstallViaRedfish{}},
			wantRedfish:      true,
			wantIssuedFor:    ptr.To("10.0.0.1"),
		},
		{
			name:             "Redfish with skip-hw-provisioning does not track the certificate address",
			installInterface: &operatorv1.ProvisioningInstallInterface{InstallViaRedfish: &operatorv1.InstallViaRedfish{}},
			skipLabel:        true,
			wantRedfish:      true,
		},
		{
			name:             "host agent install finishes reconcile",
			installInterface: &operatorv1.ProvisioningInstallInterface{InstallViaHostAgent: &operatorv1.InstallViaHostAgent{}},
			wantStop:         true,
		},
		{
			name:     "no install interface finishes reconcile",
			wantStop: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			device := stepsTestDevice()
			device.Spec.BMCIP = ptr.To("10.0.0.2")
			if tt.skipLabel {
				device.Labels[provisioningv1.DPUDeviceLabelSkipHWProvisioning] = labelValueTrue
			}
			state := &reconcileState{operatorConfig: operatorConfigWith(tt.installInterface)}

			result, stop, err := (&DPUDeviceReconciler{}).applyInstallInterface(context.Background(), device, state)
			if stop != tt.wantStop || err != nil || result != (ctrl.Result{}) {
				t.Fatalf("result=%+v stop=%v err=%v", result, stop, err)
			}
			if state.usesRedfish != tt.wantRedfish || state.skipHWProvisioning != tt.skipLabel {
				t.Fatalf("usesRedfish=%v skipHWProvisioning=%v", state.usesRedfish, state.skipHWProvisioning)
			}
			if got := ptr.Deref(device.Status.BMCIP, ""); got != "10.0.0.2" {
				t.Fatalf("status BMC IP = %q, want the spec value", got)
			}
			var issuedFor *string
			if device.Status.BMCServerCertificate != nil {
				issuedFor = device.Status.BMCServerCertificate.IssuedForBMCIP
			}
			if !reflect.DeepEqual(issuedFor, tt.wantIssuedFor) {
				t.Fatalf("IssuedForBMCIP = %v, want %v", ptr.Deref(issuedFor, "<nil>"), ptr.Deref(tt.wantIssuedFor, "<nil>"))
			}
			if tt.wantStop && conditionStatus(device, string(provisioningv1.ConditionDpuDeviceReady)) != metav1.ConditionTrue {
				t.Fatal("a device that is not installed through Redfish is not Ready")
			}
		})
	}
}

// TestSkipHWProvisioningIfLabeled checks that a labeled device is marked ready without its BMC,
// and that other devices continue untouched.
func TestSkipHWProvisioningIfLabeled(t *testing.T) {
	r := &DPUDeviceReconciler{}

	device := stepsTestDevice()
	_, stop, err := r.skipHWProvisioningIfLabeled(context.Background(), device, &reconcileState{})
	if stop || err != nil || len(device.Status.Conditions) != 0 {
		t.Fatalf("unlabeled device: stop=%v err=%v conditions=%v", stop, err, device.Status.Conditions)
	}

	device = stepsTestDevice()
	_, stop, err = r.skipHWProvisioningIfLabeled(context.Background(), device, &reconcileState{skipHWProvisioning: true})
	if !stop || err != nil {
		t.Fatalf("labeled device: stop=%v err=%v", stop, err)
	}
	for _, conditionType := range []conditions.ConditionType{
		provisioningv1.ConditionDpuDeviceInitialized,
		provisioningv1.ConditionDpuDeviceDiscovered,
		provisioningv1.ConditionDpuDeviceReady,
	} {
		if got := conditionStatus(device, string(conditionType)); got != metav1.ConditionTrue {
			t.Fatalf("%s = %q, want True", conditionType, got)
		}
	}
	if device.Labels[cutil.DPUDeviceBMCIPLabel] != "10.0.0.1" {
		t.Fatalf("labels = %v, want the BMC IP label", device.Labels)
	}
}

// TestRequireBMCIP checks that a device without a BMC IP in status stops reconcile with an error.
func TestRequireBMCIP(t *testing.T) {
	r := &DPUDeviceReconciler{}

	_, stop, err := r.requireBMCIP(context.Background(), stepsTestDevice(), &reconcileState{})
	if stop || err != nil {
		t.Fatalf("device with a BMC IP: stop=%v err=%v", stop, err)
	}

	device := stepsTestDevice()
	device.Status.BMCIP = nil
	_, stop, err = r.requireBMCIP(context.Background(), device, &reconcileState{})
	if !stop || err == nil || !strings.Contains(err.Error(), "BMCIP for DPUDevice dpu-1 is required but not set") {
		t.Fatalf("device without a BMC IP: stop=%v err=%v", stop, err)
	}
	// The failure is reported on Ready only; there is no separate Error condition.
	if cond := conditions.Get(device, legacyErrorCondition); cond != nil {
		t.Fatalf("Error = %q, want no condition", cond.Status)
	}
	ready := conditions.Get(device, provisioningv1.ConditionDpuDeviceReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != string(conditions.ReasonError) ||
		!strings.Contains(ready.Message, "is required but not set") {
		t.Fatalf("Ready = %+v, want False/Error with the missing BMC IP message", ready)
	}
}

// TestCheckCredentialModeSwitch checks that a switch from per-device to shared credentials stops
// reconcile without an error.
func TestCheckCredentialModeSwitch(t *testing.T) {
	r := &DPUDeviceReconciler{}

	device := stepsTestDevice()
	device.Status.BMCCredentialSecretName = ptr.To("dpu-1-bmc")
	device.Spec.BMCCredentialSecretName = ptr.To("dpu-1-bmc")
	_, stop, err := r.checkCredentialModeSwitch(context.Background(), device, &reconcileState{})
	if stop || err != nil {
		t.Fatalf("unchanged per-device secret: stop=%v err=%v", stop, err)
	}

	device.Spec.BMCCredentialSecretName = nil
	_, stop, err = r.checkCredentialModeSwitch(context.Background(), device, &reconcileState{})
	if !stop || err != nil {
		t.Fatalf("switch to shared: stop=%v err=%v", stop, err)
	}
	cond := findCondition(device, string(provisioningv1.ConditionBMCCredentialsReady))
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != provisioningv1.ReasonModeSwitchNotAllowed {
		t.Fatalf("BMCCredentialsReady = %+v", cond)
	}
}

// TestEnsureDiscoveredSkipsDiscoveredDevice checks that a Discovered device is not discovered
// again. The reconciler has no BMC access, so a discovery attempt would fail the test.
func TestEnsureDiscoveredSkipsDiscoveredDevice(t *testing.T) {
	device := stepsTestDevice()
	device.Status.Conditions = []metav1.Condition{{
		Type:   string(provisioningv1.ConditionDpuDeviceDiscovered),
		Status: metav1.ConditionTrue,
		Reason: "Discovered",
	}}
	_, stop, err := (&DPUDeviceReconciler{}).ensureDiscovered(context.Background(), device, &reconcileState{})
	if stop || err != nil {
		t.Fatalf("stop=%v err=%v", stop, err)
	}
}

// TestMarkReady checks that the step sets Ready to True.
func TestMarkReady(t *testing.T) {
	device := stepsTestDevice()
	_, stop, err := (&DPUDeviceReconciler{}).markReady(context.Background(), device, &reconcileState{})
	if stop || err != nil {
		t.Fatalf("stop=%v err=%v", stop, err)
	}
	if got := conditionStatus(device, string(provisioningv1.ConditionDpuDeviceReady)); got != metav1.ConditionTrue {
		t.Fatalf("Ready = %q, want True", got)
	}
}

// TestReconcileServerCertificate checks that a current certificate records the rotation's requeue
// and continues, and that a failed rotation stops reconcile with its result, taking Ready away
// only while the certificate is bound to a previous BMC IP.
func TestReconcileServerCertificate(t *testing.T) {
	t.Run("current certificate", func(t *testing.T) {
		device := stepsTestDevice()
		device.Status.BMCServerCertificate = &provisioningv1.CertificateStatus{
			NotAfter: &metav1.Time{Time: time.Now().Add(365 * 24 * time.Hour)},
		}
		state := &reconcileState{operatorConfig: redfishOperatorConfig()}
		_, stop, err := (&DPUDeviceReconciler{}).reconcileServerCertificate(context.Background(), device, state)
		if stop || err != nil {
			t.Fatalf("stop=%v err=%v", stop, err)
		}
		if state.result.RequeueAfter <= 0 {
			t.Fatalf("state result = %+v, want the renewal requeue", state.result)
		}
	})

	for _, stale := range []bool{false, true} {
		t.Run("failed rotation, certificate address stale="+strconv.FormatBool(stale), func(t *testing.T) {
			device := stepsTestDevice()
			device.Status.Conditions = []metav1.Condition{{
				Type:   string(provisioningv1.ConditionDpuDeviceReady),
				Status: metav1.ConditionTrue,
				Reason: "Ready",
			}}
			state := &reconcileState{
				operatorConfig:      redfishOperatorConfig(),
				bmcCertAddressStale: stale,
			}
			r := &DPUDeviceReconciler{RedfishClients: failingClientProvider{}}
			result, stop, err := r.reconcileServerCertificate(context.Background(), device, state)
			if !stop || err != nil || result.RequeueAfter != serverCertRotationBackoff || state.result != result {
				t.Fatalf("result=%+v stop=%v err=%v state result=%+v", result, stop, err, state.result)
			}
			ready := findCondition(device, string(provisioningv1.ConditionDpuDeviceReady))
			if stale && (ready.Status != metav1.ConditionFalse || ready.Reason != provisioningv1.ReasonBMCServerCertificateRotationFailed) {
				t.Fatalf("Ready = %+v, want False with the rotation failure", ready)
			}
			if !stale && ready.Status != metav1.ConditionTrue {
				t.Fatalf("Ready = %+v, want it unchanged", ready)
			}
		})
	}
}

// TestReconcileCATrust checks that the step merges its requeue into the result of reconcile, and
// stops with its own result on an error.
func TestReconcileCATrust(t *testing.T) {
	t.Run("missing bundle merges the earlier requeue", func(t *testing.T) {
		state := &reconcileState{result: ctrl.Result{RequeueAfter: time.Hour}}
		r := &DPUDeviceReconciler{Client: stepsTestClient(t)}
		_, stop, err := r.reconcileCATrust(context.Background(), stepsTestDevice(), state)
		if stop || err != nil {
			t.Fatalf("stop=%v err=%v", stop, err)
		}
		if state.result.RequeueAfter != 5*time.Second {
			t.Fatalf("state result = %+v, want the bundle's 5s requeue", state.result)
		}
	})

	t.Run("bundle without data stops with an error", func(t *testing.T) {
		bundle := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      operatorv1.DefaultCATrustBundleConfigMapName,
				Namespace: stepsTestNamespace,
			},
		}
		state := &reconcileState{result: ctrl.Result{RequeueAfter: time.Hour}}
		r := &DPUDeviceReconciler{Client: stepsTestClient(t, bundle)}
		result, stop, err := r.reconcileCATrust(context.Background(), stepsTestDevice(), state)
		if !stop || err == nil || result != (ctrl.Result{}) {
			t.Fatalf("result=%+v stop=%v err=%v", result, stop, err)
		}
		if state.result.RequeueAfter != time.Hour {
			t.Fatalf("state result = %+v, want it unchanged", state.result)
		}
	})
}

// TestSyncDynamicFieldsReturnsAccumulatedResult checks that a plain BMC failure stops reconcile
// with the result the earlier steps recorded, together with the error.
func TestSyncDynamicFieldsReturnsAccumulatedResult(t *testing.T) {
	state := &reconcileState{result: ctrl.Result{RequeueAfter: 7 * time.Minute}}
	r := &DPUDeviceReconciler{RedfishClients: failingClientProvider{}}
	result, stop, err := r.syncDynamicFields(context.Background(), stepsTestDevice(), state)
	if !stop || err == nil || result != state.result {
		t.Fatalf("result=%+v stop=%v err=%v, want the recorded result %+v", result, stop, err, state.result)
	}
}
