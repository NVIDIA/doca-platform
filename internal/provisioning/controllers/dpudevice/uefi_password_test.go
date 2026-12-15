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
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	rfclient "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/mock"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"github.com/fluxcd/pkg/runtime/patch"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The passwords of the UEFI password tests. They meet the BF3 rule (12 to 64 characters) and the
// BF4 rule (15 to 25 ASCII characters).
const (
	uefiTestBMCPassword = "testpassword"
	uefiTestPassword1   = "Dpf-Uefi-Test-1x"
	uefiTestPassword2   = "Dpf-Uefi-Test-2y"
	uefiTestPassword3   = "Dpf-Uefi-Test-3z"
)

// uefiTestVersionName names a mock DPU version in subtest names.
func uefiTestVersionName(version mock.DpuVersion) string {
	if version == mock.BF4 {
		return "BF4"
	}
	return "BF3"
}

// staticClientProvider hands out one BMC client for every device.
type staticClientProvider struct{ client *rfclient.Client }

var _ rfclient.ClientProvider = staticClientProvider{}

// AcquireForDevice returns the provider's client.
func (p staticClientProvider) AcquireForDevice(context.Context, string, *provisioningv1.DPUDevice) (*rfclient.Client, error) {
	return p.client, nil
}

// RetireEndpoint does nothing.
func (staticClientProvider) RetireEndpoint(string) {}

// uefiTest is a mock BMC, a reconciler that talks to it and the device it reconciles.
type uefiTest struct {
	t        *testing.T
	bmc      *mock.RedfishMockServer
	client   *rfclient.Client
	r        *DPUDeviceReconciler
	k8s      client.Client
	device   *provisioningv1.DPUDevice
	recorder *record.FakeRecorder
	// clock is the time the reconciler and the mock BMC read. Only the test moves it.
	clock *uefiTestClock
}

// uefiTestClock is a clock the reconciler and the mock BMC share.
type uefiTestClock struct {
	mu  sync.Mutex
	now time.Time
}

// Now returns the clock's time.
func (c *uefiTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Step moves the clock forward.
func (c *uefiTestClock) Step(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// newUEFITest starts a mock BMC of the given version and a device whose BMC credential Secret is
// the first of secrets.
func newUEFITest(t *testing.T, version mock.DpuVersion, secrets ...*corev1.Secret) *uefiTest {
	t.Helper()
	bmc, err := mock.CreateMockRedfishServer("BF-24.10", uefiTestBMCPassword)
	if err != nil {
		t.Fatalf("starting the mock BMC: %v", err)
	}
	t.Cleanup(bmc.Stop)
	bmc.SetDpuVersion(version)

	bmcClient, _, err := rfclient.VerifyBMCCredential(context.Background(),
		fmt.Sprintf("https://%s:%d", bmc.GetIPAddress(), bmc.GetPort()), uefiTestBMCPassword)
	if err != nil {
		t.Fatalf("connecting to the mock BMC: %v", err)
	}
	t.Cleanup(bmcClient.CloseIdleConnections)

	dpuType := provisioningv1.DPUTypeBlueField3
	if version == mock.BF4 {
		dpuType = provisioningv1.DPUTypeBlueField4
	}
	device := &provisioningv1.DPUDevice{
		ObjectMeta: metav1.ObjectMeta{Name: "dpu-1", Namespace: stepsTestNamespace, Generation: 1},
		Status: provisioningv1.DPUDeviceStatus{
			DPUType:                 dpuType,
			BMCCredentialSecretName: ptr.To(secrets[0].Name),
		},
	}
	objs := make([]client.Object, 0, 1+len(secrets))
	objs = append(objs, device.DeepCopy())
	for _, secret := range secrets {
		objs = append(objs, secret)
	}
	// The step writes a change to the device's status before it sends it, so the device has a status
	// subresource, as in the cluster, and the test starts from the stored copy, which carries a
	// resourceVersion.
	k8s := fake.NewClientBuilder().WithScheme(stepsTestScheme(t)).WithObjects(objs...).
		WithStatusSubresource(&provisioningv1.DPUDevice{}).Build()
	if err := k8s.Get(context.Background(), client.ObjectKeyFromObject(device), device); err != nil {
		t.Fatalf("reading the device: %v", err)
	}
	recorder := record.NewFakeRecorder(100)
	clock := &uefiTestClock{now: time.Date(2026, time.December, 1, 12, 0, 0, 0, time.UTC)}
	bmc.SetUEFIClock(clock.Now)
	u := &uefiTest{t: t, bmc: bmc, client: bmcClient, k8s: k8s, device: device, recorder: recorder, clock: clock}
	u.r = &DPUDeviceReconciler{
		Client:         k8s,
		RedfishClients: staticClientProvider{client: bmcClient},
		Recorder:       recorder,
		now:            clock.Now,
	}
	return u
}

// uefiTestSecret returns a BMC credential Secret. An empty uefiPassword leaves the key out. A
// protected Secret carries DPF's finalizer, as a per-device Secret in use does.
func uefiTestSecret(name, uefiPassword string, protected bool) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: stepsTestNamespace},
		Data:       map[string][]byte{rfclient.BMCSharedPasswordKey: []byte(uefiTestBMCPassword)},
	}
	if uefiPassword != "" {
		secret.Data[rfclient.UEFIPasswordKey] = []byte(uefiPassword)
	}
	if protected {
		secret.Finalizers = []string{provisioningv1.BMCCredentialFinalizer}
	}
	return secret
}

// sync runs the UEFI password step once. Like a reconcile, it starts from the device's current
// resourceVersion; the rest of u.device is the test's view of the status.
func (u *uefiTest) sync() ctrl.Result {
	u.t.Helper()
	stored := &provisioningv1.DPUDevice{}
	if err := u.k8s.Get(context.Background(), client.ObjectKeyFromObject(u.device), stored); err != nil {
		u.t.Fatalf("reading the device: %v", err)
	}
	u.device.ResourceVersion = stored.ResourceVersion
	return u.r.syncUEFIPassword(context.Background(), u.device)
}

// boot reboots the Arm a few minutes after the last staging, and lets a minute pass after it.
func (u *uefiTest) boot() {
	u.clock.Step(5 * time.Minute)
	u.bmc.BootArm()
	u.clock.Step(time.Minute)
}

// rotate points the device's BMC credential at another Secret, as a completed rotation does.
func (u *uefiTest) rotate(secretName string) {
	u.device.Status.BMCCredentialSecretName = ptr.To(secretName)
}

// expectCondition checks the UEFIPasswordReady condition, and that its message mentions every
// text in mentions.
func (u *uefiTest) expectCondition(status metav1.ConditionStatus, reason string, mentions ...string) {
	u.t.Helper()
	cond := findCondition(u.device, string(provisioningv1.ConditionDpuDeviceUEFIPasswordReady))
	if cond == nil {
		u.t.Fatalf("UEFIPasswordReady is not set")
	}
	if cond.Status != status || cond.Reason != reason {
		u.t.Fatalf("UEFIPasswordReady = %s/%s (%q), want %s/%s", cond.Status, cond.Reason, cond.Message, status, reason)
	}
	for _, text := range mentions {
		if !strings.Contains(cond.Message, text) {
			u.t.Fatalf("UEFIPasswordReady message %q does not mention %q", cond.Message, text)
		}
	}
	for _, secret := range []string{uefiTestPassword1, uefiTestPassword2, uefiTestPassword3} {
		if strings.Contains(cond.Message, secret) {
			u.t.Fatalf("UEFIPasswordReady message %q contains a password", cond.Message)
		}
	}
}

// expectRecord checks the UEFI fields of the device's status. An empty name expects the field unset.
func (u *uefiTest) expectRecord(held, staged string) {
	u.t.Helper()
	gotHeld := ptr.Deref(u.device.Status.UEFIPasswordSecretName, "")
	gotStaged := ptr.Deref(u.device.Status.UEFIPasswordStagedSecretName, "")
	if gotHeld != held || gotStaged != staged {
		u.t.Fatalf("UEFI record = held %q, staged %q; want held %q, staged %q", gotHeld, gotStaged, held, staged)
	}
	if (staged != "") != (u.device.Status.UEFIPasswordStagedLastBootTime != nil) {
		u.t.Fatalf("uefiPasswordStagedLastBootTime = %v with staged Secret %q", u.device.Status.UEFIPasswordStagedLastBootTime, staged)
	}
}

// expectStoredBootTime checks whether the device's stored status has the DPU's boot time of a waiting
// change, which a restarted controller reads.
func (u *uefiTest) expectStoredBootTime(want bool) {
	u.t.Helper()
	stored := &provisioningv1.DPUDevice{}
	if err := u.k8s.Get(context.Background(), client.ObjectKeyFromObject(u.device), stored); err != nil {
		u.t.Fatalf("reading the device: %v", err)
	}
	if got := stored.Status.UEFIPasswordStagedLastBootTime != nil; got != want {
		u.t.Fatalf("stored uefiPasswordStagedLastBootTime = %v, want set: %v", stored.Status.UEFIPasswordStagedLastBootTime, want)
	}
}

// restartController replaces the reconciler with a new one and reloads the device from the API server,
// as a controller restart does: nothing DPF kept in memory survives.
func (u *uefiTest) restartController() {
	u.t.Helper()
	u.r = &DPUDeviceReconciler{
		Client:         u.k8s,
		RedfishClients: staticClientProvider{client: u.client},
		Recorder:       u.recorder,
		now:            u.clock.Now,
	}
	if err := u.k8s.Get(context.Background(), client.ObjectKeyFromObject(u.device), u.device); err != nil {
		u.t.Fatalf("reading the device: %v", err)
	}
}

// expectStoredStaged checks the staged Secret in the device's stored status: the step writes it
// before it sends a change, and takes it back when the BMC did not take the change.
func (u *uefiTest) expectStoredStaged(staged string) {
	u.t.Helper()
	stored := &provisioningv1.DPUDevice{}
	if err := u.k8s.Get(context.Background(), client.ObjectKeyFromObject(u.device), stored); err != nil {
		u.t.Fatalf("reading the device: %v", err)
	}
	if got := ptr.Deref(stored.Status.UEFIPasswordStagedSecretName, ""); got != staged {
		u.t.Fatalf("stored uefiPasswordStagedSecretName = %q, want %q", got, staged)
	}
}

// expectStoredRecord checks the UEFI record as the API server has it, which a restarted controller
// would read.
func (u *uefiTest) expectStoredRecord(held, staged string) {
	u.t.Helper()
	stored := &provisioningv1.DPUDevice{}
	if err := u.k8s.Get(context.Background(), client.ObjectKeyFromObject(u.device), stored); err != nil {
		u.t.Fatalf("reading the device: %v", err)
	}
	if got := ptr.Deref(stored.Status.UEFIPasswordSecretName, ""); got != held {
		u.t.Fatalf("stored uefiPasswordSecretName = %q, want %q", got, held)
	}
	if got := ptr.Deref(stored.Status.UEFIPasswordStagedSecretName, ""); got != staged {
		u.t.Fatalf("stored uefiPasswordStagedSecretName = %q, want %q", got, staged)
	}
}

// expectChangeRequests checks how many UEFI password changes the mock BMC received.
func (u *uefiTest) expectChangeRequests(want int) {
	u.t.Helper()
	if got := u.bmc.UEFIPasswordChangeRequests(); got != want {
		u.t.Fatalf("UEFI password changes sent = %d, want %d", got, want)
	}
}

// expectUEFIPassword checks the password the mock UEFI holds.
func (u *uefiTest) expectUEFIPassword(want string) {
	u.t.Helper()
	if got := u.bmc.GetUEFIPassword(); got != want {
		u.t.Fatalf("the UEFI holds %q, want %q", got, want)
	}
}

// expectProtected checks whether a Secret carries DPF's finalizer.
func (u *uefiTest) expectProtected(secretName string, want bool) {
	u.t.Helper()
	secret := &corev1.Secret{}
	if err := u.k8s.Get(context.Background(), types.NamespacedName{Namespace: stepsTestNamespace, Name: secretName}, secret); err != nil {
		u.t.Fatalf("reading Secret %s: %v", secretName, err)
	}
	if got := slices.Contains(secret.Finalizers, provisioningv1.BMCCredentialFinalizer); got != want {
		u.t.Fatalf("Secret %s protected = %v, want %v", secretName, got, want)
	}
}

// events drains the recorded Events.
func (u *uefiTest) events() []string {
	var events []string
	for {
		select {
		case event := <-u.recorder.Events:
			events = append(events, event)
		default:
			return events
		}
	}
}

// expectEvents checks that the Events recorded since the last call have these "type reason" prefixes.
func (u *uefiTest) expectEvents(want ...string) {
	u.t.Helper()
	got := u.events()
	if len(got) != len(want) {
		u.t.Fatalf("events = %q, want prefixes %q", got, want)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			u.t.Fatalf("event %d = %q, want prefix %q", i, got[i], want[i])
		}
	}
}

// applyFirstPassword stages the first Secret's uefiPassword, uefiTestPassword1, boots the Arm and
// records the result, so that the UEFI holds it.
func (u *uefiTest) applyFirstPassword() {
	u.t.Helper()
	u.sync()
	u.boot()
	u.sync()
	u.expectRecord(ptr.Deref(u.device.Status.BMCCredentialSecretName, ""), "")
	u.expectUEFIPassword(uefiTestPassword1)
	u.events()
}

// TestSyncUEFIPasswordWithoutKeyIsSkipped checks that a Secret without uefiPassword, or with an empty one, gives
// Skipped and stages nothing.
func TestSyncUEFIPasswordWithoutKeyIsSkipped(t *testing.T) {
	for _, value := range []string{"", "empty"} {
		t.Run(fmt.Sprintf("value %q", value), func(t *testing.T) {
			secret := uefiTestSecret("dpu-1-bmc-v1", "", true)
			if value == "empty" {
				secret.Data[rfclient.UEFIPasswordKey] = []byte{}
			}
			u := newUEFITest(t, mock.BF3, secret)
			if result := u.sync(); result.RequeueAfter != 0 {
				t.Fatalf("result = %v, want no requeue", result)
			}
			u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordSkipped, "dpu-1-bmc-v1")
			u.expectRecord("", "")
			u.expectUEFIPassword(rfclient.BF3UEFIFactoryPassword)
			if pending, err := u.client.BF3UEFIPasswordPending(context.Background()); err != nil || pending {
				t.Fatalf("BF3UEFIPasswordPending = %v, %v; want nothing staged", pending, err)
			}
			u.expectEvents()
		})
	}
}

// TestSyncUEFIPasswordStagesAndAppliesAtTheNextBoot checks the normal path on BF3 and BF4: DPF stages the
// first password with the factory one as the old password, reports Pending, and records Applied after
// the next boot.
func TestSyncUEFIPasswordStagesAndAppliesAtTheNextBoot(t *testing.T) {
	for _, version := range []mock.DpuVersion{mock.BF3, mock.BF4} {
		t.Run(uefiTestVersionName(version), func(t *testing.T) {
			u := newUEFITest(t, version, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
			factory := ""
			if version == mock.BF3 {
				factory = rfclient.BF3UEFIFactoryPassword
			}

			if result := u.sync(); result.RequeueAfter != uefiPasswordWaitInterval {
				t.Fatalf("result = %v, want a check in %s", result, uefiPasswordWaitInterval)
			}
			u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending), "dpu-1-bmc-v1", "next reboot")
			u.expectRecord("", "dpu-1-bmc-v1")
			u.expectUEFIPassword(factory)
			u.expectEvents("Normal " + eventReasonUEFIPasswordStaged)

			// No boot yet: the change keeps waiting, and nothing is sent again.
			u.sync()
			u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending))
			u.expectRecord("", "dpu-1-bmc-v1")
			u.expectEvents()

			u.boot()
			if result := u.sync(); result.RequeueAfter != 0 {
				t.Fatalf("result = %v, want no requeue", result)
			}
			u.expectUEFIPassword(uefiTestPassword1)
			u.expectRecord("dpu-1-bmc-v1", "")
			u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordApplied, "dpu-1-bmc-v1")
			u.expectEvents("Normal " + provisioningv1.ReasonUEFIPasswordApplied)
			u.expectProtected("dpu-1-bmc-v1", true)
		})
	}
}

// TestSyncUEFIPasswordAppliedOnBF3SaysRefusalsAreInvisible checks that the BF3 Applied message says that a
// refusal at boot cannot be seen.
func TestSyncUEFIPasswordAppliedOnBF3SaysRefusalsAreInvisible(t *testing.T) {
	u := newUEFITest(t, mock.BF3, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
	u.applyFirstPassword()
	u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordApplied, "BlueField-3")
}

// TestSyncUEFIPasswordSteadyStateNeedsNoBMC checks that when the UEFI already holds the target Secret's
// password, DPF reports Applied without reaching the BMC.
func TestSyncUEFIPasswordSteadyStateNeedsNoBMC(t *testing.T) {
	u := newUEFITest(t, mock.BF4, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
	u.device.Status.UEFIPasswordSecretName = ptr.To("dpu-1-bmc-v1")
	u.r.RedfishClients = failingClientProvider{}
	if result := u.sync(); result.RequeueAfter != 0 {
		t.Fatalf("result = %v, want no requeue", result)
	}
	u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordApplied, "dpu-1-bmc-v1")
}

// TestSyncUEFIPasswordBF4RefusalIsRejected checks that a password the BF4 BMC refuses gives Rejected and leaves
// nothing recorded.
func TestSyncUEFIPasswordBF4RefusalIsRejected(t *testing.T) {
	u := newUEFITest(t, mock.BF4, uefiTestSecret("dpu-1-bmc-v1", "Dpf-Test-1234a", true))
	if result := u.sync(); result.RequeueAfter != uefiPasswordWaitInterval {
		t.Fatalf("result = %v, want a retry in %s", result, uefiPasswordWaitInterval)
	}
	u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordRejected, "dpu-1-bmc-v1", "HTTP 401")
	u.expectRecord("", "")
	u.expectUEFIPassword("")
	u.expectEvents("Warning " + provisioningv1.ReasonUEFIPasswordRejected)

	// The same refusal again records no second Event.
	u.sync()
	u.expectEvents()
}

// TestSyncUEFIPasswordBF4ChangedOutsideDPFIsRejected checks that DPF sends a refused BF4 change only
// once: it does not try again with the new password as the old one, even when the BMC already
// holds it because the UEFI password was changed outside DPF.
func TestSyncUEFIPasswordBF4ChangedOutsideDPFIsRejected(t *testing.T) {
	u := newUEFITest(t, mock.BF4, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
	if err := u.client.ChangeBF4UEFIPassword(context.Background(), "", uefiTestPassword1); err != nil {
		t.Fatalf("changing the UEFI password outside DPF: %v", err)
	}

	u.sync()
	u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordRejected, "dpu-1-bmc-v1")
	u.expectRecord("", "")
	u.expectStoredStaged("")
	u.expectEvents("Warning " + provisioningv1.ReasonUEFIPasswordRejected)
	u.expectChangeRequests(2)
}

// TestSyncUEFIPasswordOutdatedCopySendsNothing checks two reconciles in quick succession, the second
// on a copy of the device read before the first recorded its change, as from a lagging cache. The
// second gets a conflict when it records the change, so it sends nothing that could cancel the
// waiting change.
func TestSyncUEFIPasswordOutdatedCopySendsNothing(t *testing.T) {
	for _, version := range []mock.DpuVersion{mock.BF3, mock.BF4} {
		t.Run(uefiTestVersionName(version), func(t *testing.T) {
			u := newUEFITest(t, version, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
			outdated := u.device.DeepCopy()

			u.sync()
			u.expectRecord("", "dpu-1-bmc-v1")
			u.expectStoredStaged("dpu-1-bmc-v1")
			u.expectEvents("Normal " + eventReasonUEFIPasswordStaged)

			if result := u.r.syncUEFIPassword(context.Background(), outdated); result.RequeueAfter != uefiPasswordConflictRetryInterval {
				t.Fatalf("result on the outdated copy = %v, want a retry in %s", result, uefiPasswordConflictRetryInterval)
			}
			u.expectChangeRequests(1)
			u.expectStoredStaged("dpu-1-bmc-v1")
			u.expectEvents()

			u.boot()
			u.sync()
			u.expectUEFIPassword(uefiTestPassword1)
			u.expectRecord("dpu-1-bmc-v1", "")
		})
	}
}

// TestSyncUEFIPasswordLostAnswerIsAssumedStaged checks that DPF keeps the record of a change whose
// answer was lost, says so in a Warning Event and the condition, and never sends the change again.
func TestSyncUEFIPasswordLostAnswerIsAssumedStaged(t *testing.T) {
	for _, version := range []mock.DpuVersion{mock.BF3, mock.BF4} {
		t.Run(uefiTestVersionName(version), func(t *testing.T) {
			u := newUEFITest(t, version, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
			u.bmc.FailNextUEFIPasswordChange(http.StatusInternalServerError, true)

			if result := u.sync(); result.RequeueAfter != uefiPasswordWaitInterval {
				t.Fatalf("result = %v, want a check in %s", result, uefiPasswordWaitInterval)
			}
			u.expectRecord("", "dpu-1-bmc-v1")
			u.expectStoredStaged("dpu-1-bmc-v1")
			u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending), "dpu-1-bmc-v1", "assumed staged")
			u.expectEvents("Warning " + eventReasonUEFIPasswordOutcomeUnknown)

			// Until the boot nothing is sent again, and the condition keeps saying why.
			u.sync()
			u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending), "assumed staged")
			u.expectChangeRequests(1)
			u.expectEvents()

			u.boot()
			u.sync()
			u.expectUEFIPassword(uefiTestPassword1)
			u.expectRecord("dpu-1-bmc-v1", "")
			u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordApplied, "dpu-1-bmc-v1")
		})
	}
}

// TestSyncUEFIPasswordLostAnswerNotTaken checks a lost answer to a change the BMC did not take. A BF3
// BMC shows that nothing is staged, so DPF stages the change again. A BF4 BMC cannot show it: DPF
// records the change as applied at the next boot, and the next change is rejected, because the
// current password DPF sends is wrong. The user documentation lists this BF4 case.
func TestSyncUEFIPasswordLostAnswerNotTaken(t *testing.T) {
	t.Run("BF3 stages the change again", func(t *testing.T) {
		u := newUEFITest(t, mock.BF3, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
		u.bmc.FailNextUEFIPasswordChange(http.StatusInternalServerError, false)
		u.sync()
		u.expectRecord("", "dpu-1-bmc-v1")
		u.expectEvents("Warning " + eventReasonUEFIPasswordOutcomeUnknown)

		u.sync()
		u.expectChangeRequests(2)
		u.expectRecord("", "dpu-1-bmc-v1")
		u.expectEvents("Normal " + eventReasonUEFIPasswordStaged)

		u.boot()
		u.sync()
		u.expectUEFIPassword(uefiTestPassword1)
		u.expectRecord("dpu-1-bmc-v1", "")
	})

	t.Run("BF4 cannot tell", func(t *testing.T) {
		u := newUEFITest(t, mock.BF4,
			uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true),
			uefiTestSecret("dpu-1-bmc-v2", uefiTestPassword2, true))
		u.bmc.FailNextUEFIPasswordChange(http.StatusInternalServerError, false)
		u.sync()
		u.expectEvents("Warning " + eventReasonUEFIPasswordOutcomeUnknown)

		u.boot()
		u.sync()
		u.expectRecord("dpu-1-bmc-v1", "")
		u.expectUEFIPassword("")

		u.rotate("dpu-1-bmc-v2")
		u.sync()
		u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordRejected, "dpu-1-bmc-v2")
		u.expectRecord("dpu-1-bmc-v1", "")
		u.expectChangeRequests(2)
	})
}

// TestSyncUEFIPasswordNotSentIsRetried checks that a change the BMC did not process is reported, its
// record taken back, and the change sent again at the next check.
func TestSyncUEFIPasswordNotSentIsRetried(t *testing.T) {
	for _, version := range []mock.DpuVersion{mock.BF3, mock.BF4} {
		t.Run(uefiTestVersionName(version), func(t *testing.T) {
			u := newUEFITest(t, version, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
			u.bmc.FailNextUEFIPasswordChange(http.StatusTooManyRequests, false)

			if result := u.sync(); result.RequeueAfter != uefiPasswordWaitInterval {
				t.Fatalf("result = %v, want a retry in %s", result, uefiPasswordWaitInterval)
			}
			u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordChangeFailed, "dpu-1-bmc-v1", "HTTP 429")
			u.expectRecord("", "")
			u.expectStoredStaged("")
			u.expectEvents("Warning " + provisioningv1.ReasonUEFIPasswordChangeFailed)

			u.clock.Step(uefiPasswordWaitInterval)
			u.sync()
			u.expectRecord("", "dpu-1-bmc-v1")
			u.expectEvents("Normal " + eventReasonUEFIPasswordStaged)
			u.expectChangeRequests(2)
		})
	}
}

// TestSyncUEFIPasswordRefusalWaitsBeforeTheNextAttempt checks that a change the BMC refused is sent
// again only after the wait. Each attempt writes the staged fields and puts them back, and both
// writes trigger reconciles at once: those send nothing. A change toward another Secret does not
// wait.
func TestSyncUEFIPasswordRefusalWaitsBeforeTheNextAttempt(t *testing.T) {
	u := newUEFITest(t, mock.BF4,
		uefiTestSecret("dpu-1-bmc-v1", "Dpf-Test-1234a", true),
		uefiTestSecret("dpu-1-bmc-v2", uefiTestPassword2, true))
	u.sync()
	u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordRejected, "dpu-1-bmc-v1")
	u.expectChangeRequests(1)
	u.expectEvents("Warning " + provisioningv1.ReasonUEFIPasswordRejected)

	for range 3 {
		if result := u.sync(); result.RequeueAfter <= 0 || result.RequeueAfter > uefiPasswordWaitInterval {
			t.Fatalf("result = %v, want a wait of at most %s", result, uefiPasswordWaitInterval)
		}
	}
	u.expectChangeRequests(1)
	u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordRejected, "dpu-1-bmc-v1")
	u.expectEvents()

	u.clock.Step(uefiPasswordWaitInterval)
	u.sync()
	u.expectChangeRequests(2)

	u.rotate("dpu-1-bmc-v2")
	u.sync()
	u.expectChangeRequests(3)
	u.expectRecord("", "dpu-1-bmc-v2")
}

// TestSyncUEFIPasswordDeletedDeviceDropsItsWait checks that deleting a device drops the time DPF
// waits before it sends a refused change again, so the wait does not outlive the device.
func TestSyncUEFIPasswordDeletedDeviceDropsItsWait(t *testing.T) {
	u := newUEFITest(t, mock.BF4, uefiTestSecret("dpu-1-bmc-v1", "Dpf-Test-1234a", true))
	u.sync()
	u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordRejected, "dpu-1-bmc-v1")
	if wait := u.r.uefiRetries.wait(u.device.UID, "dpu-1-bmc-v1", u.clock.Now()); wait <= 0 {
		t.Fatalf("wait after a refusal = %s, want more than 0", wait)
	}

	if _, err := u.r.reconcileDelete(context.Background(), u.device); err != nil {
		t.Fatalf("deleting the device: %v", err)
	}
	if n := len(u.r.uefiRetries.next); n != 0 {
		t.Fatalf("%d UEFI password waits left after the device was deleted, want 0", n)
	}
}

// TestSyncUEFIPasswordUnsentRestageKeepsTheWaitingChange checks that when the change of a second
// rotation before the reboot is not sent, the record goes back to the change that still waits. Only
// BF3 sends such a change; BF4 waits for the reboot (TestSyncUEFIPasswordBF4WaitsForTheReboot).
func TestSyncUEFIPasswordUnsentRestageKeepsTheWaitingChange(t *testing.T) {
	for _, version := range []mock.DpuVersion{mock.BF3} {
		t.Run(uefiTestVersionName(version), func(t *testing.T) {
			u := newUEFITest(t, version,
				uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true),
				uefiTestSecret("dpu-1-bmc-v2", uefiTestPassword2, true),
				uefiTestSecret("dpu-1-bmc-v3", uefiTestPassword3, true))
			u.applyFirstPassword()
			u.rotate("dpu-1-bmc-v2")
			u.sync()
			u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")
			bootTime := u.device.Status.UEFIPasswordStagedLastBootTime.DeepCopy()

			u.rotate("dpu-1-bmc-v3")
			u.bmc.FailNextUEFIPasswordChange(http.StatusTooManyRequests, false)
			u.sync()
			u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")
			u.expectStoredStaged("dpu-1-bmc-v2")
			if !u.device.Status.UEFIPasswordStagedLastBootTime.Equal(bootTime) {
				t.Fatalf("uefiPasswordStagedLastBootTime = %v, want the waiting change's %v", u.device.Status.UEFIPasswordStagedLastBootTime, bootTime)
			}
			u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordChangeFailed, "dpu-1-bmc-v3")
			u.expectProtected("dpu-1-bmc-v2", true)

			u.boot()
			u.sync()
			u.expectUEFIPassword(uefiTestPassword2)
		})
	}
}

// TestSyncUEFIPasswordRotationsBeforeTheReboot checks that on BF3 a second rotation before the reboot
// replaces the staged change. BF4 waits for the reboot instead (TestSyncUEFIPasswordBF4WaitsForTheReboot).
func TestSyncUEFIPasswordRotationsBeforeTheReboot(t *testing.T) {
	for _, version := range []mock.DpuVersion{mock.BF3} {
		t.Run(uefiTestVersionName(version), func(t *testing.T) {
			u := newUEFITest(t, version,
				uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true),
				uefiTestSecret("dpu-1-bmc-v2", uefiTestPassword2, true),
				uefiTestSecret("dpu-1-bmc-v3", uefiTestPassword3, true))
			u.applyFirstPassword()

			u.rotate("dpu-1-bmc-v2")
			u.sync()
			u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")
			u.expectUEFIPassword(uefiTestPassword1)

			// A second rotation before the reboot replaces the staged change, with v1, which the UEFI
			// still holds, as the old password.
			u.rotate("dpu-1-bmc-v3")
			u.sync()
			u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v3")
			u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending), "dpu-1-bmc-v3")
			u.expectProtected("dpu-1-bmc-v1", true)
			u.expectProtected("dpu-1-bmc-v2", false)

			u.boot()
			u.sync()
			u.expectUEFIPassword(uefiTestPassword3)
			u.expectRecord("dpu-1-bmc-v3", "")
			u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordApplied, "dpu-1-bmc-v3")
			u.expectProtected("dpu-1-bmc-v1", false)
			u.expectProtected("dpu-1-bmc-v3", true)
		})
	}
}

// TestSyncUEFIPasswordBF4WaitsForTheReboot checks that on BF4 DPF sends no change while another one
// waits for the reboot, because a BF4 BMC that refuses a change while another one waits also cancels
// the waiting one. The reboot applies the waiting change, and DPF then sends the next one.
func TestSyncUEFIPasswordBF4WaitsForTheReboot(t *testing.T) {
	u := newUEFITest(t, mock.BF4,
		uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true),
		uefiTestSecret("dpu-1-bmc-v2", uefiTestPassword2, true),
		uefiTestSecret("dpu-1-bmc-v3", uefiTestPassword3, true))
	u.applyFirstPassword()
	u.rotate("dpu-1-bmc-v2")
	u.sync()
	u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")
	u.expectChangeRequests(2)

	u.rotate("dpu-1-bmc-v3")
	if result := u.sync(); result.RequeueAfter != uefiPasswordWaitInterval {
		t.Fatalf("result = %v, want a wait of %s for the reboot", result, uefiPasswordWaitInterval)
	}
	u.expectChangeRequests(2)
	u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")
	u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending), "dpu-1-bmc-v2", "dpu-1-bmc-v3")
	u.expectProtected("dpu-1-bmc-v1", true)
	u.expectProtected("dpu-1-bmc-v2", true)

	// The reboot applies v2. In the same pass DPF sends v2 to v3, as nothing waits any more, and the
	// API server already has both: a restarted controller reads v2 as held and v3 as staged.
	u.boot()
	u.sync()
	u.expectUEFIPassword(uefiTestPassword2)
	u.expectChangeRequests(3)
	u.expectRecord("dpu-1-bmc-v2", "dpu-1-bmc-v3")
	u.expectStoredRecord("dpu-1-bmc-v2", "dpu-1-bmc-v3")
	u.expectProtected("dpu-1-bmc-v1", false)
	u.expectProtected("dpu-1-bmc-v2", true)

	u.boot()
	u.sync()
	u.expectUEFIPassword(uefiTestPassword3)
	u.expectRecord("dpu-1-bmc-v3", "")
	u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordApplied, "dpu-1-bmc-v3")
	u.expectProtected("dpu-1-bmc-v2", false)
	u.expectProtected("dpu-1-bmc-v3", true)
}

// TestSyncUEFIPasswordBF4InvalidRotationWhileAChangeWaits checks the case the BF4 wait protects: a
// rotation to a password the BMC refuses, while a change waits. DPF sends it only after the reboot
// applied the waiting change, so the refusal cancels nothing and the record stays true.
func TestSyncUEFIPasswordBF4InvalidRotationWhileAChangeWaits(t *testing.T) {
	u := newUEFITest(t, mock.BF4,
		uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true),
		uefiTestSecret("dpu-1-bmc-v2", uefiTestPassword2, true),
		uefiTestSecret("dpu-1-bmc-bad", "Dpf-Test-1234a", true))
	u.applyFirstPassword()
	u.rotate("dpu-1-bmc-v2")
	u.sync()
	u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")

	u.rotate("dpu-1-bmc-bad")
	u.sync()
	u.expectChangeRequests(2)
	u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")

	u.boot()
	u.sync()
	u.expectUEFIPassword(uefiTestPassword2)
	u.expectChangeRequests(3)
	u.expectRecord("dpu-1-bmc-v2", "")
	u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordRejected, "dpu-1-bmc-bad")
	u.expectProtected("dpu-1-bmc-v2", true)

	u.boot()
	u.clock.Step(uefiPasswordWaitInterval)
	u.sync()
	u.expectUEFIPassword(uefiTestPassword2)
	u.expectRecord("dpu-1-bmc-v2", "")
}

// TestSyncUEFIPasswordUnsentChangeIsTakenBackAfterTheContextEnds checks that when the reconcile's
// context ends right after DPF recorded a change, as when the controller stops, the change is not
// sent and its record is still taken back, so that no later boot is counted for it.
func TestSyncUEFIPasswordUnsentChangeIsTakenBackAfterTheContextEnds(t *testing.T) {
	u := newUEFITest(t, mock.BF4, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	statusWrites := 0
	u.r.Client = interceptor.NewClient(u.k8s.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			// As with a real client, a write on an ended context fails.
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := c.SubResource(subResource).Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}
			if statusWrites++; statusWrites == 1 {
				// The controller stops right after DPF recorded the change.
				cancel()
			}
			return nil
		},
	})
	stored := &provisioningv1.DPUDevice{}
	if err := u.k8s.Get(context.Background(), client.ObjectKeyFromObject(u.device), stored); err != nil {
		t.Fatalf("reading the device: %v", err)
	}
	u.device.ResourceVersion = stored.ResourceVersion

	u.r.syncUEFIPassword(ctx, u.device)
	u.expectChangeRequests(0)
	u.expectStoredStaged("")
}

// TestSyncUEFIPasswordRefusalWithoutUndoStaysReported checks that when DPF cannot take back its record
// of a change the BMC refused, it records a Warning Event, and the next reconcile keeps reporting the
// refusal instead of a change that waits for the reboot.
func TestSyncUEFIPasswordRefusalWithoutUndoStaysReported(t *testing.T) {
	u := newUEFITest(t, mock.BF4, uefiTestSecret("dpu-1-bmc-v1", "Dpf-Test-1234a", true))
	statusWrites := 0
	u.r.Client = interceptor.NewClient(u.k8s.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subResource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			// The record of the change is written; every status write after it fails, as when the
			// API server cannot be reached.
			if statusWrites++; statusWrites > 1 {
				return errors.New("the API server cannot be reached")
			}
			return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
		},
	})

	u.sync()
	u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordRejected, "dpu-1-bmc-v1")
	u.expectStoredStaged("dpu-1-bmc-v1")
	u.expectEvents("Warning "+eventReasonUEFIPasswordRecordNotRestored, "Warning "+provisioningv1.ReasonUEFIPasswordRejected)

	// The next reconcile finds the record of the refused change, keeps reporting the refusal, and
	// sends nothing.
	u.sync()
	u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordRejected, "dpu-1-bmc-v1")
	u.expectChangeRequests(1)
	u.expectEvents()
}

// TestSyncUEFIPasswordStaleReconcileKeepsTheNewerRecord checks that a reconcile working from a copy of
// the device read before another reconcile recorded the boot and staged the next change leaves that
// newer record alone, through the patch at the end of reconcile too, and sends nothing.
func TestSyncUEFIPasswordStaleReconcileKeepsTheNewerRecord(t *testing.T) {
	u := newUEFITest(t, mock.BF4,
		uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true),
		uefiTestSecret("dpu-1-bmc-v2", uefiTestPassword2, true),
		uefiTestSecret("dpu-1-bmc-v3", uefiTestPassword3, true))
	u.applyFirstPassword()
	u.rotate("dpu-1-bmc-v2")
	u.sync()
	u.expectStoredRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")

	// A lagging reconcile works from the device as the API server has it now: v2 staged, and the
	// BMC credential moved to v2.
	stale := &provisioningv1.DPUDevice{}
	if err := u.k8s.Get(context.Background(), client.ObjectKeyFromObject(u.device), stale); err != nil {
		t.Fatalf("reading the device: %v", err)
	}
	stale.Status.BMCCredentialSecretName = ptr.To("dpu-1-bmc-v2")

	// The DPU reboots, and an up-to-date reconcile records v2 as applied and stages v3.
	u.boot()
	u.rotate("dpu-1-bmc-v3")
	u.sync()
	u.expectStoredRecord("dpu-1-bmc-v2", "dpu-1-bmc-v3")
	u.expectChangeRequests(3)

	// The lagging reconcile runs, followed by the patch at the end of reconcile, as in the controller.
	patcher := patch.NewSerialPatcher(stale, u.k8s)
	u.r.syncUEFIPassword(context.Background(), stale)
	if err := patcher.Patch(context.Background(), stale); err != nil {
		t.Fatalf("patching the device: %v", err)
	}
	u.expectStoredRecord("dpu-1-bmc-v2", "dpu-1-bmc-v3")
	u.expectChangeRequests(3)
}

// TestSyncUEFIPasswordSameValueOnlyMovesTheRecord checks that a rotation to a Secret with the same
// uefiPassword moves the record without a BMC call.
func TestSyncUEFIPasswordSameValueOnlyMovesTheRecord(t *testing.T) {
	u := newUEFITest(t, mock.BF3,
		uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true),
		uefiTestSecret("dpu-1-bmc-v2", uefiTestPassword1, true))
	u.applyFirstPassword()

	u.rotate("dpu-1-bmc-v2")
	if result := u.sync(); result.RequeueAfter != 0 {
		t.Fatalf("result = %v, want no requeue", result)
	}
	u.expectRecord("dpu-1-bmc-v2", "")
	u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordApplied, "dpu-1-bmc-v2")
	if pending, err := u.client.BF3UEFIPasswordPending(context.Background()); err != nil || pending {
		t.Fatalf("BF3UEFIPasswordPending = %v, %v; want nothing staged", pending, err)
	}
	u.expectProtected("dpu-1-bmc-v1", false)
	u.expectEvents()
}

// TestSyncUEFIPasswordNewSecretWithoutKeyKeepsTheRecord checks that a rotation to a Secret without
// uefiPassword gives Skipped, and keeps the held Secret recorded and protected.
func TestSyncUEFIPasswordNewSecretWithoutKeyKeepsTheRecord(t *testing.T) {
	u := newUEFITest(t, mock.BF4,
		uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true),
		uefiTestSecret("dpu-1-bmc-v2", "", true))
	u.applyFirstPassword()

	u.rotate("dpu-1-bmc-v2")
	u.sync()
	u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordSkipped, "dpu-1-bmc-v2")
	u.expectRecord("dpu-1-bmc-v1", "")
	u.expectUEFIPassword(uefiTestPassword1)
	u.expectProtected("dpu-1-bmc-v1", true)
}

// TestSyncUEFIPasswordMissingSecret checks that when the Secret of the held password is gone, the next
// change reports SecretNotFound and keeps the record.
func TestSyncUEFIPasswordMissingSecret(t *testing.T) {
	u := newUEFITest(t, mock.BF3,
		uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true),
		uefiTestSecret("dpu-1-bmc-v2", uefiTestPassword2, true),
		uefiTestSecret("dpu-1-bmc-v3", uefiTestPassword3, true))
	u.applyFirstPassword()
	u.rotate("dpu-1-bmc-v2")
	u.sync()
	u.expectEvents("Normal " + eventReasonUEFIPasswordStaged)

	// The UEFI holds v1's password, which a BF3 needs as the current one for the next change.
	held := &corev1.Secret{}
	if err := u.k8s.Get(context.Background(), types.NamespacedName{Namespace: stepsTestNamespace, Name: "dpu-1-bmc-v1"}, held); err != nil {
		t.Fatalf("reading Secret v1: %v", err)
	}
	release := client.MergeFrom(held.DeepCopy())
	held.Finalizers = nil
	if err := u.k8s.Patch(context.Background(), held, release); err != nil {
		t.Fatalf("releasing Secret v1: %v", err)
	}
	if err := u.k8s.Delete(context.Background(), held); err != nil {
		t.Fatalf("deleting Secret v1: %v", err)
	}

	u.rotate("dpu-1-bmc-v3")
	u.sync()
	u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordSecretNotFound, "dpu-1-bmc-v1")
	u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")
	u.expectEvents("Warning " + provisioningv1.ReasonUEFIPasswordSecretNotFound)
}

// TestSyncUEFIPasswordBF3DroppedChangeIsStagedAgain checks that a BF3 change the BMC dropped, as after a BMC
// factory reset, is staged again once the UEFI has booted, and then applied.
func TestSyncUEFIPasswordBF3DroppedChangeIsStagedAgain(t *testing.T) {
	u := newUEFITest(t, mock.BF3, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
	u.sync()
	u.expectRecord("", "dpu-1-bmc-v1")

	// A BMC factory reset drops the staged change, and the BMC lists no UEFI password attribute
	// until the UEFI has booted once.
	u.bmc.ResetUEFIPasswordState()
	if result := u.sync(); result.RequeueAfter != uefiPasswordSyncInterval {
		t.Fatalf("result = %v, want a retry in %s", result, uefiPasswordSyncInterval)
	}
	u.expectRecord("", "")
	u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending), "booted once")

	u.boot()
	u.sync()
	u.expectRecord("", "dpu-1-bmc-v1")
	u.boot()
	u.sync()
	u.expectRecord("dpu-1-bmc-v1", "")
	u.expectUEFIPassword(uefiTestPassword1)
}

// TestRedfishBootTime checks how DPF stores a boot time the DPU reports: to the second, in UTC, and nil
// for a value that is not a Redfish date-time.
func TestRedfishBootTime(t *testing.T) {
	second := ptr.To(metav1.NewTime(time.Date(2026, time.November, 24, 21, 20, 40, 0, time.UTC)))
	for _, tc := range []struct {
		value string
		want  *metav1.Time
	}{
		{value: "2026-11-24T21:20:40Z", want: second},
		{value: "2026-11-24T21:20:40.315230+00:00", want: second},
		{value: "2026-11-24T23:20:40.9+02:00", want: second},
		{value: ""},
		{value: "not a time"},
	} {
		got := redfishBootTime(tc.value)
		if (got == nil) != (tc.want == nil) || (got != nil && !got.Equal(tc.want)) {
			t.Fatalf("redfishBootTime(%q) = %v, want %v", tc.value, got, tc.want)
		}
	}
}

// TestBootedSince checks when the DPU's boot time shows a boot since DPF sent a change: a time other
// than the one it reported then, or any time when it reported none.
func TestBootedSince(t *testing.T) {
	at := func(hour int) *metav1.Time {
		return ptr.To(metav1.NewTime(time.Date(2026, time.December, 1, hour, 0, 0, 0, time.UTC)))
	}
	for _, tc := range []struct {
		name               string
		bootedAt, bootTime *metav1.Time
		want               bool
	}{
		{name: "the same boot", bootedAt: at(10), bootTime: at(10)},
		{name: "a later boot", bootedAt: at(11), bootTime: at(10), want: true},
		{name: "a boot dated earlier, on a DPU clock set back", bootedAt: at(9), bootTime: at(10), want: true},
		{name: "no boot time now", bootTime: at(10)},
		{name: "a boot time after none at staging", bootedAt: at(10), want: true},
		{name: "no boot time at all"},
	} {
		if got := bootedSince(tc.bootedAt, tc.bootTime); got != tc.want {
			t.Fatalf("%s: bootedSince(%v, %v) = %v, want %v", tc.name, tc.bootedAt, tc.bootTime, got, tc.want)
		}
	}
}

// TestSyncUEFIPasswordBootSeenOnTheDPUClock checks that DPF sees the boot that applies a change on the
// DPU's own clock, whatever its offset from the controller's: a DPU clock hours behind does not hide
// the boot, and one hours ahead does not fake one. The DPU's boot time DPF recorded survives a
// controller restart.
func TestSyncUEFIPasswordBootSeenOnTheDPUClock(t *testing.T) {
	for _, version := range []mock.DpuVersion{mock.BF3, mock.BF4} {
		for _, offset := range []time.Duration{-2 * time.Hour, 2 * time.Hour} {
			t.Run(fmt.Sprintf("%s, DPU clock %v off", uefiTestVersionName(version), offset), func(t *testing.T) {
				u := newUEFITest(t, version, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
				u.bmc.SetUEFIClock(func() time.Time { return u.clock.Now().Add(offset) })
				// The DPU booted before DPF sends anything, so its last boot time is on its own clock.
				u.bmc.BootArm()
				u.clock.Step(time.Minute)

				u.sync()
				u.expectRecord("", "dpu-1-bmc-v1")
				u.expectStoredBootTime(true)

				// No boot yet: the change still waits, also when the DPU's clock is ahead.
				u.clock.Step(5 * time.Minute)
				u.sync()
				u.expectRecord("", "dpu-1-bmc-v1")
				u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending), "dpu-1-bmc-v1")

				u.restartController()
				u.boot()
				u.sync()
				u.expectRecord("dpu-1-bmc-v1", "")
				u.expectStoredBootTime(false)
				u.expectUEFIPassword(uefiTestPassword1)
				u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordApplied, "dpu-1-bmc-v1")
			})
		}
	}
}

// TestSyncUEFIPasswordBF3LostChangeWhileTheDPUClockIsAhead checks that a BF3 change the BMC loses without
// a boot is staged again, not reported as applied, when the DPU's clock is ahead of the controller's: the
// Bios DateTime of the boot before the staging then looks later than the staging.
func TestSyncUEFIPasswordBF3LostChangeWhileTheDPUClockIsAhead(t *testing.T) {
	u := newUEFITest(t, mock.BF3, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
	u.bmc.SetUEFIClock(func() time.Time { return u.clock.Now().Add(2 * time.Hour) })
	u.bmc.BootArm()
	u.clock.Step(time.Minute)
	u.sync()
	u.expectRecord("", "dpu-1-bmc-v1")
	u.expectChangeRequests(1)

	u.bmc.LoseStagedUEFIPassword()
	u.clock.Step(5 * time.Minute)
	u.sync()
	u.expectUEFIPassword(rfclient.BF3UEFIFactoryPassword)
	u.expectRecord("", "dpu-1-bmc-v1")
	u.expectChangeRequests(2)

	u.boot()
	u.sync()
	u.expectRecord("dpu-1-bmc-v1", "")
	u.expectUEFIPassword(uefiTestPassword1)
}

// TestSyncUEFIPasswordBF4FastRebootIsSeen checks that a BF4 reboot right after the staging counts: the
// DPU's boot time moves, and DPF waits out no clock-skew margin.
func TestSyncUEFIPasswordBF4FastRebootIsSeen(t *testing.T) {
	u := newUEFITest(t, mock.BF4, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
	u.sync()
	u.expectRecord("", "dpu-1-bmc-v1")

	u.clock.Step(20 * time.Second)
	u.bmc.BootArm()
	u.sync()
	u.expectRecord("dpu-1-bmc-v1", "")
	u.expectUEFIPassword(uefiTestPassword1)
	u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordApplied, "dpu-1-bmc-v1")
}

// TestSyncUEFIPasswordWithoutBootTimeTheNextBootCounts checks a change recorded when the DPU reported
// no boot time: the boot time the DPU reports after the next boot shows that boot, even on a DPU clock
// hours behind the controller's, and on BF3 DPF still waits while the change is pending. A comparison
// with the controller's clock would miss that boot and send the change again.
func TestSyncUEFIPasswordWithoutBootTimeTheNextBootCounts(t *testing.T) {
	u := newUEFITest(t, mock.BF3, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
	u.bmc.SetUEFIClock(func() time.Time { return u.clock.Now().Add(-2 * time.Hour) })
	u.sync()
	u.expectRecord("", "dpu-1-bmc-v1")

	stored := &provisioningv1.DPUDevice{}
	if err := u.k8s.Get(context.Background(), client.ObjectKeyFromObject(u.device), stored); err != nil {
		t.Fatalf("reading the device: %v", err)
	}
	unknown := client.MergeFrom(stored.DeepCopy())
	stored.Status.UEFIPasswordStagedLastBootTime = nil
	if err := u.k8s.Status().Patch(context.Background(), stored, unknown); err != nil {
		t.Fatalf("removing the boot time: %v", err)
	}
	u.restartController()
	u.expectStoredBootTime(false)

	u.clock.Step(5 * time.Minute)
	u.sync()
	if got := ptr.Deref(u.device.Status.UEFIPasswordStagedSecretName, ""); got != "dpu-1-bmc-v1" {
		t.Fatalf("staged Secret = %q before the boot, want dpu-1-bmc-v1", got)
	}
	u.boot()
	u.sync()
	u.expectRecord("dpu-1-bmc-v1", "")
	u.expectUEFIPassword(uefiTestPassword1)
	if n := u.bmc.UEFIPasswordChangeRequests(); n != 1 {
		t.Fatalf("UEFI password changes sent = %d, want 1", n)
	}
}

// TestSyncUEFIPasswordWithoutKeyNeedsNoBMC checks that a device whose Secret has no uefiPassword, and
// no change waiting, reports Skipped without reaching its BMC, even when the BMC cannot be reached.
func TestSyncUEFIPasswordWithoutKeyNeedsNoBMC(t *testing.T) {
	u := newUEFITest(t, mock.BF4, uefiTestSecret("dpu-1-bmc-v1", "", true))
	u.r.RedfishClients = failingClientProvider{}
	if result := u.sync(); result.RequeueAfter != 0 {
		t.Fatalf("result = %v, want no requeue", result)
	}
	u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordSkipped, "dpu-1-bmc-v1")
	u.expectRecord("", "")
}

// TestInvalidUEFIPassword checks which passwords DPF does not send: any character that is not
// printable ASCII, and only spaces. Spaces inside or around a password are allowed.
func TestInvalidUEFIPassword(t *testing.T) {
	var printable strings.Builder
	for c := byte(' '); c <= '~'; c++ {
		printable.WriteByte(c)
	}
	const notPrintable = "has a character that is not printable ASCII"
	for _, tc := range []struct {
		name, password, want string
	}{
		{name: "letters, digits and symbols", password: "Dpf-Uefi-Test-1x!"},
		{name: "spaces inside", password: "Dpf Uefi Test 1x"},
		{name: "a space at each end", password: " Dpf-Uefi-Test-1x "},
		{name: "every printable ASCII character", password: printable.String()},
		{name: "a line break at the end", password: "Dpf-Uefi-Test-1x\n", want: "ends with a line break"},
		{name: "a Windows line break at the end", password: "Dpf-Uefi-Test-1x\r\n", want: "ends with a line break"},
		{name: "only a line break", password: "\n", want: "ends with a line break"},
		{name: "a line break inside", password: "Dpf-Uefi\nTest-1x", want: notPrintable},
		{name: "a carriage return at the end", password: "Dpf-Uefi-Test-1x\r", want: notPrintable},
		{name: "a tab", password: "Dpf-Uefi\tTest-1x", want: notPrintable},
		{name: "a NUL", password: "Dpf-Uefi-Test-1x\x00", want: notPrintable},
		{name: "DEL", password: "Dpf-Uefi-Test-1x\x7f", want: notPrintable},
		{name: "a letter outside ASCII", password: "Dpf-Uefi-Tést-1x", want: notPrintable},
		{name: "a byte that is not UTF-8", password: "Dpf-Uefi-Test-1\xff", want: notPrintable},
		{name: "only spaces", password: strings.Repeat(" ", 16), want: "has only spaces"},
		{name: "one space", password: " ", want: "has only spaces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := invalidUEFIPassword(tc.password); got != tc.want {
				t.Fatalf("invalidUEFIPassword(%q) = %q, want %q", tc.password, got, tc.want)
			}
		})
	}
}

// TestSyncUEFIPasswordInvalidValueIsNotSent checks that DPF does not send a uefiPassword that is not
// printable ASCII, or is only spaces: it reports UEFIPasswordInvalid with the cause and a Warning
// Event, never the password, and needs no BMC for it.
func TestSyncUEFIPasswordInvalidValueIsNotSent(t *testing.T) {
	for _, tc := range []struct {
		name, value, problem string
	}{
		{name: "a line break at the end", value: uefiTestPassword1 + "\n", problem: "ends with a line break"},
		{name: "a Windows line break at the end", value: uefiTestPassword1 + "\r\n", problem: "ends with a line break"},
		{name: "a tab", value: "Dpf-Uefi\tTest-1x", problem: "has a character that is not printable ASCII"},
		{name: "a letter outside ASCII", value: "Dpf-Uefi-Tést-1x", problem: "has a character that is not printable ASCII"},
		{name: "a byte that is not UTF-8", value: "Dpf-Uefi-Test-1\xff", problem: "has a character that is not printable ASCII"},
		{name: "only spaces", value: strings.Repeat(" ", 16), problem: "has only spaces"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUEFITest(t, mock.BF3, uefiTestSecret("dpu-1-bmc-v1", tc.value, true))
			u.r.RedfishClients = failingClientProvider{}
			if result := u.sync(); result.RequeueAfter != uefiPasswordWaitInterval {
				t.Fatalf("result = %v, want a check again in %s", result, uefiPasswordWaitInterval)
			}
			u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordInvalid, `"dpu-1-bmc-v1"`, tc.problem, "printable ASCII")
			u.expectRecord("", "")
			u.expectStoredRecord("", "")
			if cond := findCondition(u.device, string(provisioningv1.ConditionDpuDeviceUEFIPasswordReady)); strings.Contains(cond.Message, tc.value) {
				t.Fatalf("UEFIPasswordReady message %q contains the password", cond.Message)
			}
			events := u.events()
			if len(events) != 1 || !strings.HasPrefix(events[0], "Warning "+provisioningv1.ReasonUEFIPasswordInvalid) {
				t.Fatalf("events = %q, want one Warning %s", events, provisioningv1.ReasonUEFIPasswordInvalid)
			}
			if strings.Contains(events[0], tc.value) {
				t.Fatalf("event %q contains the password", events[0])
			}

			// The condition does not change, so the next reconcile records no Event.
			u.sync()
			u.expectEvents()
		})
	}
}

// TestSyncUEFIPasswordCorrectedValueIsSent checks that once a uefiPassword DPF did not send is
// corrected, in place, DPF sends it, and that a password with spaces inside reaches the UEFI.
func TestSyncUEFIPasswordCorrectedValueIsSent(t *testing.T) {
	for _, version := range []mock.DpuVersion{mock.BF3, mock.BF4} {
		t.Run(uefiTestVersionName(version), func(t *testing.T) {
			u := newUEFITest(t, version, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1+"\n", true))
			u.sync()
			u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordInvalid, `"dpu-1-bmc-v1"`)
			u.expectChangeRequests(0)

			const corrected = "Dpf Uefi Test 1x"
			secret := &corev1.Secret{}
			if err := u.k8s.Get(context.Background(), types.NamespacedName{Namespace: stepsTestNamespace, Name: "dpu-1-bmc-v1"}, secret); err != nil {
				t.Fatalf("reading Secret v1: %v", err)
			}
			correct := client.MergeFrom(secret.DeepCopy())
			secret.Data[rfclient.UEFIPasswordKey] = []byte(corrected)
			if err := u.k8s.Patch(context.Background(), secret, correct); err != nil {
				t.Fatalf("correcting Secret v1: %v", err)
			}

			u.sync()
			u.expectChangeRequests(1)
			u.expectRecord("", "dpu-1-bmc-v1")
			u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending), "dpu-1-bmc-v1")
			u.boot()
			u.sync()
			u.expectRecord("dpu-1-bmc-v1", "")
			u.expectUEFIPassword(corrected)
			u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordApplied, "dpu-1-bmc-v1")
		})
	}
}

// TestSyncUEFIPasswordInvalidRotationSendsNothing checks that a rotation to an invalid uefiPassword
// sends nothing and keeps the UEFI password, also while a change waits for the reboot: the reboot
// still applies the waiting change, and DPF moves on once the device names a valid uefiPassword.
func TestSyncUEFIPasswordInvalidRotationSendsNothing(t *testing.T) {
	for _, version := range []mock.DpuVersion{mock.BF3, mock.BF4} {
		t.Run(uefiTestVersionName(version), func(t *testing.T) {
			u := newUEFITest(t, version,
				uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true),
				uefiTestSecret("dpu-1-bmc-v2", uefiTestPassword2, true),
				uefiTestSecret("dpu-1-bmc-bad", uefiTestPassword3+"\n", true),
				uefiTestSecret("dpu-1-bmc-v3", uefiTestPassword3, true))
			u.applyFirstPassword()
			sent := u.bmc.UEFIPasswordChangeRequests()

			u.rotate("dpu-1-bmc-bad")
			if result := u.sync(); result.RequeueAfter != uefiPasswordWaitInterval {
				t.Fatalf("result = %v, want a check again in %s", result, uefiPasswordWaitInterval)
			}
			u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordInvalid, `"dpu-1-bmc-bad"`, "ends with a line break")
			u.expectChangeRequests(sent)
			u.expectRecord("dpu-1-bmc-v1", "")
			u.expectUEFIPassword(uefiTestPassword1)
			u.expectEvents("Warning " + provisioningv1.ReasonUEFIPasswordInvalid)

			// While a change waits for the reboot, the condition says so.
			u.rotate("dpu-1-bmc-v2")
			u.sync()
			u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")
			sent = u.bmc.UEFIPasswordChangeRequests()
			u.events()
			u.rotate("dpu-1-bmc-bad")
			if result := u.sync(); result.RequeueAfter != uefiPasswordWaitInterval {
				t.Fatalf("result = %v, want a check again in %s", result, uefiPasswordWaitInterval)
			}
			u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordInvalid,
				`"dpu-1-bmc-bad"`, `the change staged from Secret "dpu-1-bmc-v2" still waits for the DPU's next reboot`)
			u.expectChangeRequests(sent)
			u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")
			u.expectProtected("dpu-1-bmc-v1", true)
			u.expectProtected("dpu-1-bmc-v2", true)

			// The reboot applies the waiting change; the invalid one is still not sent.
			u.boot()
			u.sync()
			u.expectUEFIPassword(uefiTestPassword2)
			u.expectRecord("dpu-1-bmc-v2", "")
			u.expectChangeRequests(sent)
			u.expectCondition(metav1.ConditionFalse, provisioningv1.ReasonUEFIPasswordInvalid, `"dpu-1-bmc-bad"`)
			if cond := findCondition(u.device, string(provisioningv1.ConditionDpuDeviceUEFIPasswordReady)); strings.Contains(cond.Message, "still waits") {
				t.Fatalf("UEFIPasswordReady message %q still names a waiting change", cond.Message)
			}
			u.expectProtected("dpu-1-bmc-v1", false)
			u.expectProtected("dpu-1-bmc-v2", true)

			u.rotate("dpu-1-bmc-v3")
			u.sync()
			u.expectRecord("dpu-1-bmc-v2", "dpu-1-bmc-v3")
			u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending), "dpu-1-bmc-v3")
		})
	}
}

// TestSyncUEFIPasswordBF3DroppedChangeKeepsItsRecordUntilReleased checks that when DPF cannot release
// the Secret of a dropped BF3 change, it keeps the change recorded and retries, so the Secret is not
// left protected with nothing naming it.
func TestSyncUEFIPasswordBF3DroppedChangeKeepsItsRecordUntilReleased(t *testing.T) {
	u := newUEFITest(t, mock.BF3,
		uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true),
		uefiTestSecret("dpu-1-bmc-v2", uefiTestPassword2, true),
		uefiTestSecret("dpu-1-bmc-v3", "", true))
	u.applyFirstPassword()
	u.rotate("dpu-1-bmc-v2")
	u.sync()
	u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")
	// The BMC credential moves on to a Secret without uefiPassword, so only the staged change still
	// names v2.
	u.rotate("dpu-1-bmc-v3")
	u.sync()
	u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")

	failRelease := true
	u.r.Client = interceptor.NewClient(u.k8s.(client.WithWatch), interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, isSecret := obj.(*corev1.Secret); isSecret && failRelease && obj.GetName() == "dpu-1-bmc-v2" {
				return errors.New("the API server is not reachable")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	// A BMC factory reset drops the staged change.
	u.bmc.ResetUEFIPasswordState()
	if result := u.sync(); result.RequeueAfter != uefiPasswordBMCRetryInterval {
		t.Fatalf("result = %v, want a retry in %s", result, uefiPasswordBMCRetryInterval)
	}
	u.expectRecord("dpu-1-bmc-v1", "dpu-1-bmc-v2")
	u.expectProtected("dpu-1-bmc-v2", true)

	failRelease = false
	u.sync()
	u.expectRecord("dpu-1-bmc-v1", "")
	u.expectProtected("dpu-1-bmc-v2", false)
}

// TestSyncUEFIPasswordBF4NeedsAUEFIBootFirst checks that a BF4 BMC that needs a UEFI boot first gives Pending
// and a retry, and that DPF stages the change after that boot.
func TestSyncUEFIPasswordBF4NeedsAUEFIBootFirst(t *testing.T) {
	u := newUEFITest(t, mock.BF4, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
	u.bmc.ResetUEFIPasswordState()
	if result := u.sync(); result.RequeueAfter != uefiPasswordSyncInterval {
		t.Fatalf("result = %v, want a retry in %s", result, uefiPasswordSyncInterval)
	}
	u.expectRecord("", "")
	u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending), "booted once")

	u.boot()
	u.sync()
	u.expectRecord("", "dpu-1-bmc-v1")
}

// TestSyncUEFIPasswordCMXIsSkipped checks that a BlueField-4 CMX reports Skipped without reaching its BMC.
func TestSyncUEFIPasswordCMXIsSkipped(t *testing.T) {
	u := newUEFITest(t, mock.BF4, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
	u.device.Status.DPUType = provisioningv1.DPUTypeBlueField4CMX
	u.r.RedfishClients = failingClientProvider{}
	u.sync()
	u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordSkipped, "CMX")
	u.expectRecord("", "")
}

// TestNonRedfishAndSkippedDevicesReportUEFIPasswordSkipped checks that the non-Redfish and
// skip-hw-provisioning branches of reconcile report Skipped.
func TestNonRedfishAndSkippedDevicesReportUEFIPasswordSkipped(t *testing.T) {
	device := stepsTestDevice()
	reconcileNonRedfish(device)
	if cond := findCondition(device, string(provisioningv1.ConditionDpuDeviceUEFIPasswordReady)); cond == nil ||
		cond.Status != metav1.ConditionTrue || cond.Reason != provisioningv1.ReasonUEFIPasswordSkipped {
		t.Fatalf("non-Redfish UEFIPasswordReady = %v, want True/%s", cond, provisioningv1.ReasonUEFIPasswordSkipped)
	}

	device = stepsTestDevice()
	r := &DPUDeviceReconciler{}
	if _, stop, err := r.skipHWProvisioningIfLabeled(context.Background(), device, &reconcileState{skipHWProvisioning: true}); !stop || err != nil {
		t.Fatalf("skipHWProvisioningIfLabeled = stop %v, %v; want stop", stop, err)
	}
	if cond := findCondition(device, string(provisioningv1.ConditionDpuDeviceUEFIPasswordReady)); cond == nil ||
		cond.Status != metav1.ConditionTrue || cond.Reason != provisioningv1.ReasonUEFIPasswordSkipped {
		t.Fatalf("skip-hw-provisioning UEFIPasswordReady = %v, want True/%s", cond, provisioningv1.ReasonUEFIPasswordSkipped)
	}
}

// TestUEFIPasswordIsSetOnlyInAZeroTrustDeployment checks that the UEFI password step stages the change
// in a zero-trust deployment and in one without deploymentMode (the device is installed through
// Redfish), and reports UEFIPasswordSkipped without a BMC call in a host-trusted deployment.
func TestUEFIPasswordIsSetOnlyInAZeroTrustDeployment(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        operatorv1.DeploymentMode
		wantSkipped bool
	}{
		{name: "zero-trust", mode: operatorv1.DeploymentModeZeroTrust},
		{name: "no deploymentMode", mode: ""},
		{name: "host-trusted", mode: operatorv1.DeploymentModeHostTrusted, wantSkipped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := newUEFITest(t, mock.BF4, uefiTestSecret("dpu-1-bmc-v1", uefiTestPassword1, true))
			state := &reconcileState{operatorConfig: &operatorv1.DPFOperatorConfig{
				Spec: operatorv1.DPFOperatorConfigSpec{DeploymentMode: tc.mode},
			}}
			if _, stop, err := u.r.reconcileUEFIPassword(context.Background(), u.device, state); stop || err != nil {
				t.Fatalf("reconcileUEFIPassword = stop %v, %v; want neither", stop, err)
			}
			if tc.wantSkipped {
				u.expectCondition(metav1.ConditionTrue, provisioningv1.ReasonUEFIPasswordSkipped, "zero-trust")
				u.expectChangeRequests(0)
				return
			}
			u.expectCondition(metav1.ConditionUnknown, string(conditions.ReasonPending), "dpu-1-bmc-v1")
			u.expectChangeRequests(1)
		})
	}
}

// TestCredentialFinalizersFollowTheUEFIPasswordRecord checks that the BMC credential finalizer stays on the
// Secrets the UEFI fields name: through a rotation, until deletion, and while another device uses them.
func TestCredentialFinalizersFollowTheUEFIPasswordRecord(t *testing.T) {
	newDevice := func(name string) *provisioningv1.DPUDevice {
		return &provisioningv1.DPUDevice{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: stepsTestNamespace}}
	}
	protected := func(t *testing.T, k8s client.Client, name string) bool {
		t.Helper()
		secret := &corev1.Secret{}
		if err := k8s.Get(context.Background(), types.NamespacedName{Namespace: stepsTestNamespace, Name: name}, secret); err != nil {
			t.Fatalf("reading Secret %s: %v", name, err)
		}
		return slices.Contains(secret.Finalizers, provisioningv1.BMCCredentialFinalizer)
	}

	t.Run("a rotation keeps the Secret the UEFI password came from", func(t *testing.T) {
		device := newDevice("dpu-1")
		device.Status.UEFIPasswordSecretName = ptr.To("v1")
		k8s := stepsTestClient(t, device.DeepCopy(),
			uefiTestSecret("v1", uefiTestPassword1, true), uefiTestSecret("v2", uefiTestPassword2, false))
		r := &DPUDeviceReconciler{Client: k8s}
		if err := r.moveCredentialFinalizer(context.Background(), device, "v1", "v2"); err != nil {
			t.Fatalf("moveCredentialFinalizer: %v", err)
		}
		if !protected(t, k8s, "v1") || !protected(t, k8s, "v2") {
			t.Fatalf("v1 protected %v, v2 protected %v; want both", protected(t, k8s, "v1"), protected(t, k8s, "v2"))
		}
	})

	t.Run("deletion releases the UEFI password Secrets", func(t *testing.T) {
		device := newDevice("dpu-1")
		device.Status.BMCCredentialSecretName = ptr.To("v3")
		device.Status.UEFIPasswordSecretName = ptr.To("v1")
		device.Status.UEFIPasswordStagedSecretName = ptr.To("v2")
		k8s := stepsTestClient(t, device.DeepCopy(),
			uefiTestSecret("v1", uefiTestPassword1, true), uefiTestSecret("v2", uefiTestPassword2, true),
			uefiTestSecret("v3", uefiTestPassword3, true))
		r := &DPUDeviceReconciler{Client: k8s}
		if err := r.cleanupCredentialFinalizer(context.Background(), device); err != nil {
			t.Fatalf("cleanupCredentialFinalizer: %v", err)
		}
		for _, name := range []string{"v1", "v2", "v3"} {
			if protected(t, k8s, name) {
				t.Fatalf("Secret %s is still protected after the device's deletion", name)
			}
		}
	})

	t.Run("another device's UEFI record keeps a Secret in use", func(t *testing.T) {
		other := newDevice("dpu-2")
		other.Status.UEFIPasswordStagedSecretName = ptr.To("v1")
		k8s := stepsTestClient(t, other, uefiTestSecret("v1", uefiTestPassword1, true))
		r := &DPUDeviceReconciler{Client: k8s}
		inUse, err := r.isCredentialSecretInUseByOtherDevice(context.Background(), newDevice("dpu-1"), "v1")
		if err != nil || !inUse {
			t.Fatalf("isCredentialSecretInUseByOtherDevice = %v, %v; want in use", inUse, err)
		}
	})
}
