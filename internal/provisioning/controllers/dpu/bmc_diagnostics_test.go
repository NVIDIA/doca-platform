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

package dpu

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	rfclient "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/state/redfish/client"
	"github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"

	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	diagNamespace = "dpf-operator-system"
	diagDPUName   = "dpu-1"
	diagDPUUID    = "0b6d3c1e-5f0a-4a57-9d6e-3f1f0a4f8c11"
	diagSerial    = "MT2616606M28"
)

// diagEnv is a zero-trust DPU with everything a collection needs, on a fake API server.
type diagEnv struct {
	g Gomega
	c client.Client
	r *DPUReconciler
}

func newDiagEnv(t *testing.T, extra ...client.Object) *diagEnv {
	t.Helper()
	t.Setenv("POD_NAME", "controller")

	scheme := runtime.NewScheme()
	g := NewWithT(t)
	g.Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	g.Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(operatorv1.AddToScheme(scheme)).To(Succeed())

	objects := append([]client.Object{
		&provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{Name: diagDPUName, Namespace: diagNamespace, UID: diagDPUUID},
			Spec:       provisioningv1.DPUSpec{DPUDeviceName: "device-1"},
			Status: provisioningv1.DPUStatus{
				Phase:          provisioningv1.DPUOSInstalling,
				DeploymentMode: provisioningv1.DeploymentModeZeroTrust,
			},
		},
		&provisioningv1.DPUDevice{
			ObjectMeta: metav1.ObjectMeta{Name: "device-1", Namespace: diagNamespace, UID: "device-uid"},
			Spec:       provisioningv1.DPUDeviceSpec{SerialNumber: diagSerial},
			Status:     provisioningv1.DPUDeviceStatus{BMCIP: ptr.To("10.0.0.10"), BMCPort: ptr.To(uint32(443))},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: rfclient.BMCPasswordSecret, Namespace: diagNamespace},
			Data:       map[string][]byte{rfclient.BMCSharedPasswordKey: []byte("x")},
		},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: operatorv1.DefaultCATrustBundleConfigMapName, Namespace: diagNamespace},
			Data:       map[string]string{rfclient.CATrustBundleKey: "pem"},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "controller", Namespace: diagNamespace},
			Spec: corev1.PodSpec{
				NodeName:         "node-1",
				ImagePullSecrets: []corev1.LocalObjectReference{{Name: "regcred"}},
				Containers:       []corev1.Container{{Name: "manager", Image: "dpf-system:test"}},
			},
		},
	}, extra...)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&provisioningv1.DPU{}, &batchv1.Job{}).Build()

	env := &diagEnv{g: g, c: c}
	env.r = &DPUReconciler{
		ctrlCtx: &util.ControllerContext{Client: c, APIReader: c},
	}
	return env
}

// update changes the DPU the way another writer would.
func (e *diagEnv) update(change func(*provisioningv1.DPU)) {
	dpu := e.dpu()
	base := dpu.DeepCopy()
	change(dpu)
	// The object and its status are written separately, as on a real API server.
	status := dpu.Status.DeepCopy()
	e.g.Expect(e.c.Patch(context.Background(), dpu, client.MergeFrom(base))).To(Succeed())
	base = dpu.DeepCopy()
	dpu.Status = *status
	e.g.Expect(e.c.Status().Patch(context.Background(), dpu, client.MergeFrom(base))).To(Succeed())
}

func (e *diagEnv) dpu() *provisioningv1.DPU {
	dpu := &provisioningv1.DPU{}
	e.g.Expect(e.c.Get(context.Background(), types.NamespacedName{Namespace: diagNamespace, Name: diagDPUName}, dpu)).To(Succeed())
	return dpu
}

// reconcile runs the collection step the given number of times, each on a fresh read.
func (e *diagEnv) reconcile(times int) *provisioningv1.DPU {
	for range times {
		e.r.reconcileBMCDiagnostics(context.Background(), e.dpu())
	}
	return e.dpu()
}

func (e *diagEnv) jobs() []batchv1.Job {
	list := &batchv1.JobList{}
	e.g.Expect(e.c.List(context.Background(), list, client.InNamespace(diagNamespace))).To(Succeed())
	return list.Items
}

func (e *diagEnv) finishJob(name string, condition batchv1.JobConditionType) {
	job := &batchv1.Job{}
	e.g.Expect(e.c.Get(context.Background(), types.NamespacedName{Namespace: diagNamespace, Name: name}, job)).To(Succeed())
	job.Status.Conditions = []batchv1.JobCondition{{Type: condition, Status: corev1.ConditionTrue}}
	e.g.Expect(e.c.Status().Update(context.Background(), job)).To(Succeed())
}

func (e *diagEnv) condition(dpu *provisioningv1.DPU) (metav1.ConditionStatus, string) {
	cond := apimeta.FindStatusCondition(dpu.Status.Conditions, provisioningv1.DPUCondBMCDiagnostics.String())
	if cond == nil {
		return "", ""
	}
	return cond.Status, cond.Reason
}

func (e *diagEnv) expectCondition(dpu *provisioningv1.DPU, status metav1.ConditionStatus, reason string) {
	gotStatus, gotReason := e.condition(dpu)
	e.g.ExpectWithOffset(1, fmt.Sprintf("%s/%s", gotStatus, gotReason)).To(Equal(fmt.Sprintf("%s/%s", status, reason)))
}

// inError moves the DPU to the Error phase the way a reconcile does, which records the failure.
func inError(dpu *provisioningv1.DPU) { inErrorWith(nil)(dpu) }

func inErrorWith(config *operatorv1.DPFOperatorConfig) func(*provisioningv1.DPU) {
	return func(dpu *provisioningv1.DPU) {
		next := dpu.Status.DeepCopy()
		next.Phase = provisioningv1.DPUError
		markBMCDiagnosticsFailure(dpu, next, config)
		dpu.Status = *next
	}
}

func requested(dpu *provisioningv1.DPU) {
	dpu.Annotations = map[string]string{provisioningv1.AnnotationCollectBMCDiagnostics: "true"}
}

// jobName returns the name of the DPU's stored collection Job.
func (e *diagEnv) jobName() string {
	return e.dpu().Status.BMCDiagnostics.Job
}

func TestBMCDiagnosticsOnFailure(t *testing.T) {
	env := newDiagEnv(t)
	g := env.g
	env.update(inError)

	// Accepted first, with the Job name stored, and no Job yet.
	dpu := env.reconcile(1)
	env.expectCondition(dpu, metav1.ConditionUnknown, "Waiting")
	g.Expect(dpu.Status.BMCDiagnostics.Job).To(MatchRegexp("^bmc-diag-" + diagDPUUID + "-[a-z0-9]{5}$"))
	g.Expect(dpu.Status.BMCDiagnostics).To(Equal(&provisioningv1.BMCDiagnosticsStatus{
		Job: dpu.Status.BMCDiagnostics.Job, Trigger: "failure", FailureCollected: ptr.To(true),
	}))
	g.Expect(env.jobs()).To(BeEmpty())

	dpu = env.reconcile(1)
	env.expectCondition(dpu, metav1.ConditionUnknown, "Pending")
	g.Expect(env.jobs()).To(HaveLen(1))

	// Repeating the step changes nothing while the Job runs.
	dpu = env.reconcile(3)
	env.expectCondition(dpu, metav1.ConditionUnknown, "Pending")
	g.Expect(env.jobs()).To(HaveLen(1))

	env.finishJob(env.jobName(), batchv1.JobComplete)
	dpu = env.reconcile(1)
	env.expectCondition(dpu, metav1.ConditionTrue, "Succeeded")

	// One failure collection per DPU object, also once the Job is gone.
	g.Expect(env.c.Delete(context.Background(), &env.jobs()[0])).To(Succeed())
	dpu = env.reconcile(3)
	env.expectCondition(dpu, metav1.ConditionTrue, "Succeeded")
	g.Expect(env.jobs()).To(BeEmpty())
}

func TestBMCDiagnosticsJob(t *testing.T) {
	env := newDiagEnv(t)
	g := env.g
	env.update(func(dpu *provisioningv1.DPU) {
		inError(dpu)
		dpu.Status.Conditions = []metav1.Condition{{
			Type: provisioningv1.DPUCondOSInstalled.String(), Status: metav1.ConditionFalse, Reason: "InstallationTimeout",
			LastTransitionTime: metav1.NewTime(time.Date(2026, 11, 22, 10, 29, 0, 0, time.UTC)),
		}}
	})
	env.reconcile(2)

	g.Expect(env.jobs()).To(HaveLen(1))
	job := env.jobs()[0]
	g.Expect(job.Name).To(Equal(env.jobName()))
	g.Expect(job.Labels).To(Equal(map[string]string{
		"provisioning.dpu.nvidia.com/bmc-diagnostics": "true",
		"provisioning.dpu.nvidia.com/dpu-serial":      diagSerial,
	}))
	g.Expect(job.Spec.Template.Labels).To(Equal(job.Labels))
	g.Expect(job.Annotations).To(HaveKeyWithValue("provisioning.dpu.nvidia.com/dpu", diagDPUName))
	// Owned by the device, so deleting the failed DPU does not kill the collection.
	g.Expect(job.OwnerReferences).To(HaveLen(1))
	g.Expect(job.OwnerReferences[0].Kind).To(Equal("DPUDevice"))
	g.Expect(job.OwnerReferences[0].Name).To(Equal("device-1"))

	g.Expect(job.Spec.BackoffLimit).To(Equal(ptr.To(int32(0))))
	g.Expect(job.Spec.ActiveDeadlineSeconds).To(Equal(ptr.To(int64(25 * 60))))
	g.Expect(job.Spec.TTLSecondsAfterFinished).To(Equal(ptr.To(int32(24 * 60 * 60))))
	// A pod that Kubernetes removed is replaced; any other failure fails the Job.
	g.Expect(job.Spec.PodFailurePolicy.Rules).To(Equal([]batchv1.PodFailurePolicyRule{{
		Action:          batchv1.PodFailurePolicyActionIgnore,
		OnPodConditions: []batchv1.PodFailurePolicyOnPodConditionsPattern{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}},
	}}))

	pod := job.Spec.Template.Spec
	g.Expect(pod.NodeName).To(Equal("node-1"))
	g.Expect(pod.RestartPolicy).To(Equal(corev1.RestartPolicyNever))
	g.Expect(pod.AutomountServiceAccountToken).To(Equal(ptr.To(false)))
	g.Expect(pod.ImagePullSecrets).To(Equal([]corev1.LocalObjectReference{{Name: "regcred"}}))
	g.Expect(pod.SecurityContext.RunAsUser).To(Equal(ptr.To(int64(65532))))
	g.Expect(pod.SecurityContext.FSGroup).To(Equal(ptr.To(int64(65532))))
	g.Expect(pod.Containers).To(HaveLen(1))
	container := pod.Containers[0]
	g.Expect(container.Image).To(Equal("dpf-system:test"))
	g.Expect(container.SecurityContext.Privileged).To(Equal(ptr.To(false)))
	// One minute before the Job's deadline.
	stopAt := container.Command[slices.Index(container.Command, "--stop-at")+1]
	stopTime, err := time.Parse(time.RFC3339, stopAt)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(stopTime).To(BeTemporally("~", time.Now().Add(24*time.Minute), time.Minute))
	g.Expect(container.Command).To(Equal([]string{
		"/dpfctl", "dump", "bmc",
		"--bmc-address", "10.0.0.10:443",
		"--password-file", "/bmc-credential/password",
		"--ca-cert-file", "/bmc-ca/ca.crt",
		"--archive-dir", "/bmc-diagnostics",
		"--serial", diagSerial,
		"--dpu-uid", diagDPUUID,
		"--print-logs",
		"--stop-at", stopAt,
		"--header", "trigger=failure",
		"--header", "dpu=" + diagDPUName,
		"--header", "dpudevice=device-1",
		"--header", "failed_condition=OSInstalled",
		"--header", "failed_reason=InstallationTimeout",
		"--header", "failed_at=2026-11-22T10:29:00Z",
	}))

	// Only the diagnostics directory of the BFB volume, never its root.
	g.Expect(container.VolumeMounts).To(ContainElement(corev1.VolumeMount{
		Name: "archive", MountPath: "/bmc-diagnostics", SubPath: "bmc-diagnostics",
	}))
	volumes := map[string]corev1.VolumeSource{}
	for _, volume := range pod.Volumes {
		volumes[volume.Name] = volume.VolumeSource
	}
	g.Expect(volumes["archive"].HostPath.Path).To(Equal("/var/lib/nvidia/dpf/bfb"))
	// The controller, on the same node, has created the directory: a missing one fails the pod.
	g.Expect(volumes["archive"].HostPath.Type).To(HaveValue(Equal(corev1.HostPathDirectory)))
	g.Expect(volumes["bmc-credential"].Secret.SecretName).To(Equal(rfclient.BMCPasswordSecret))
	g.Expect(volumes["bmc-ca"].ConfigMap.Name).To(Equal(operatorv1.DefaultCATrustBundleConfigMapName))
}

// TestBMCDiagnosticsNamesTheFailedStep checks that the header names the step that failed and not
// Provisioned or Ready, which only report that the DPU failed, also when they turned False last.
func TestBMCDiagnosticsNamesTheFailedStep(t *testing.T) {
	g := NewWithT(t)
	failedAt := time.Date(2026, 11, 22, 10, 29, 0, 0, time.UTC)
	dpu := &provisioningv1.DPU{
		Status: provisioningv1.DPUStatus{
			Phase: provisioningv1.DPUError,
			Conditions: []metav1.Condition{
				{
					Type:               provisioningv1.DPUCondOSInstalled.String(),
					Status:             metav1.ConditionFalse,
					Reason:             "InstallationTimeout",
					LastTransitionTime: metav1.NewTime(failedAt),
				},
				{
					Type:               provisioningv1.DPUCondProvisioned.String(),
					Status:             metav1.ConditionFalse,
					Reason:             "Failure",
					LastTransitionTime: metav1.NewTime(failedAt.Add(time.Second)),
				},
				{
					Type:               provisioningv1.DPUCondReady.String(),
					Status:             metav1.ConditionFalse,
					Reason:             "Failure",
					LastTransitionTime: metav1.NewTime(failedAt.Add(time.Second)),
				},
			},
		},
	}

	failed := newestFailedCondition(dpu)

	g.Expect(failed).NotTo(BeNil())
	g.Expect(failed.Type).To(Equal(provisioningv1.DPUCondOSInstalled.String()))
}

// TestBMCDiagnosticsNamesNoFailedStepBeforeTheDPUFails checks that a collection requested while the
// DPU is provisioning does not report a step that is still in progress as the failure.
func TestBMCDiagnosticsNamesNoFailedStepBeforeTheDPUFails(t *testing.T) {
	env := newDiagEnv(t)
	env.update(func(dpu *provisioningv1.DPU) {
		requested(dpu)
		dpu.Status.Conditions = []metav1.Condition{
			{
				Type:               provisioningv1.DPUCondBFBTransferred.String(),
				Status:             metav1.ConditionFalse,
				Reason:             "TaskProgress",
				LastTransitionTime: metav1.Now(),
			},
		}
	})
	env.reconcile(2)

	env.g.Expect(env.jobs()).To(HaveLen(1))
	command := env.jobs()[0].Spec.Template.Spec.Containers[0].Command
	env.g.Expect(command).To(ContainElement("trigger=request"))
	env.g.Expect(command).NotTo(ContainElement(HavePrefix("failed_")))
}

// TestBMCDiagnosticsNamesTheFailedStepOfADeletedDPU checks that a collection that was accepted for a
// failed DPU still names the failure when the DPU is deleted before the Job is created.
func TestBMCDiagnosticsNamesTheFailedStepOfADeletedDPU(t *testing.T) {
	env := newDiagEnv(t)
	env.update(func(dpu *provisioningv1.DPU) {
		inError(dpu)
		dpu.Status.Conditions = []metav1.Condition{
			{
				Type:               provisioningv1.DPUCondOSInstalled.String(),
				Status:             metav1.ConditionFalse,
				Reason:             "InstallationTimeout",
				LastTransitionTime: metav1.Now(),
			},
		}
	})
	env.expectCondition(env.reconcile(1), metav1.ConditionUnknown, "Waiting")

	env.update(func(dpu *provisioningv1.DPU) { dpu.Status.Phase = provisioningv1.DPUDeleting })
	env.reconcile(1)

	env.g.Expect(env.jobs()).To(HaveLen(1))
	command := env.jobs()[0].Spec.Template.Spec.Containers[0].Command
	env.g.Expect(command).To(ContainElement("trigger=failure"))
	env.g.Expect(command).To(ContainElement("failed_condition=OSInstalled"))
}

func TestBMCDiagnosticsJobResults(t *testing.T) {
	t.Run("a failed Job", func(t *testing.T) {
		env := newDiagEnv(t)
		env.update(inError)
		env.reconcile(2)
		env.finishJob(env.jobName(), batchv1.JobFailed)
		env.expectCondition(env.reconcile(1), metav1.ConditionFalse, "Failed")
	})

	t.Run("a Job that no longer exists", func(t *testing.T) {
		env := newDiagEnv(t)
		env.update(inError)
		env.reconcile(2)
		env.g.Expect(env.c.Delete(context.Background(), &env.jobs()[0])).To(Succeed())
		env.expectCondition(env.reconcile(1), metav1.ConditionFalse, "Failed")
	})

	t.Run("a Job the cache does not show yet is still running", func(t *testing.T) {
		env := newDiagEnv(t)
		env.update(inError)
		env.reconcile(2)
		// The cached client is behind; the API server has the Job.
		live := env.c
		env.r.ctrlCtx.Client = interceptor.NewClient(env.c.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*batchv1.Job); ok {
					return live.Get(ctx, client.ObjectKey{Namespace: key.Namespace, Name: "not-there"}, obj)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		env.expectCondition(env.reconcile(1), metav1.ConditionUnknown, "Pending")
	})
}

func TestBMCDiagnosticsNotForHostTrusted(t *testing.T) {
	env := newDiagEnv(t)
	env.update(func(dpu *provisioningv1.DPU) {
		dpu.Status.DeploymentMode = provisioningv1.DeploymentModeHostTrusted
		inError(dpu)
		requested(dpu)
	})

	dpu := env.reconcile(3)
	env.g.Expect(dpu.Status.BMCDiagnostics).To(BeNil())
	env.g.Expect(dpu.Status.Conditions).To(BeEmpty())
	// The annotation is ignored and left in place.
	env.g.Expect(dpu.Annotations).To(HaveKey(provisioningv1.AnnotationCollectBMCDiagnostics))
	env.g.Expect(env.jobs()).To(BeEmpty())
}

func disabledConfig() *operatorv1.DPFOperatorConfig {
	return &operatorv1.DPFOperatorConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "dpfoperatorconfig", Namespace: diagNamespace},
		Spec: operatorv1.DPFOperatorConfigSpec{
			ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{DisableBMCDiagnosticsOnFailure: ptr.To(true)},
		},
	}
}

func TestBMCDiagnosticsDisabled(t *testing.T) {
	t.Run("no failure collection", func(t *testing.T) {
		env := newDiagEnv(t, disabledConfig())
		env.update(inErrorWith(disabledConfig()))
		dpu := env.reconcile(3)
		env.g.Expect(dpu.Status.BMCDiagnostics).To(BeNil())
		env.g.Expect(env.jobs()).To(BeEmpty())
	})

	t.Run("a request is still honored, and counts as the failure collection of a failed DPU", func(t *testing.T) {
		env := newDiagEnv(t, disabledConfig())
		env.update(func(dpu *provisioningv1.DPU) { inErrorWith(disabledConfig())(dpu); requested(dpu) })
		dpu := env.reconcile(2)
		env.expectCondition(dpu, metav1.ConditionUnknown, "Pending")
		env.g.Expect(dpu.Status.BMCDiagnostics.Trigger).To(Equal("request"))
		env.g.Expect(dpu.Status.BMCDiagnostics.FailureCollected).To(HaveValue(BeTrue()))
		env.g.Expect(env.jobs()[0].Spec.Template.Spec.Containers[0].Command).To(ContainElement("trigger=request"))
	})
}

func TestBMCDiagnosticsOnRequest(t *testing.T) {
	env := newDiagEnv(t)
	g := env.g
	// The value is not read: the presence of the annotation is the request.
	env.update(func(dpu *provisioningv1.DPU) {
		dpu.Annotations = map[string]string{provisioningv1.AnnotationCollectBMCDiagnostics: "false"}
	})

	dpu := env.reconcile(1)
	env.expectCondition(dpu, metav1.ConditionUnknown, "Waiting")
	// No failure is recorded for a healthy DPU.
	g.Expect(dpu.Status.BMCDiagnostics).To(Equal(&provisioningv1.BMCDiagnosticsStatus{Job: dpu.Status.BMCDiagnostics.Job, Trigger: "request"}))
	// Still there: it is removed only once the request is stored.
	g.Expect(dpu.Annotations).To(HaveKey(provisioningv1.AnnotationCollectBMCDiagnostics))

	dpu = env.reconcile(1)
	g.Expect(dpu.Annotations).NotTo(HaveKey(provisioningv1.AnnotationCollectBMCDiagnostics))
	env.expectCondition(dpu, metav1.ConditionUnknown, "Pending")
	g.Expect(dpu.Status.Phase).To(Equal(provisioningv1.DPUOSInstalling))

	// A request while the collection runs is answered by it.
	env.update(requested)
	dpu = env.reconcile(2)
	g.Expect(dpu.Annotations).NotTo(HaveKey(provisioningv1.AnnotationCollectBMCDiagnostics))
	g.Expect(env.jobs()).To(HaveLen(1))
	g.Expect(dpu.Status.BMCDiagnostics.Job).To(Equal(env.jobs()[0].Name))

	// A request after the result starts a new collection.
	first := env.jobName()
	env.finishJob(first, batchv1.JobComplete)
	env.expectCondition(env.reconcile(1), metav1.ConditionTrue, "Succeeded")
	env.update(requested)
	dpu = env.reconcile(2)
	env.expectCondition(dpu, metav1.ConditionUnknown, "Pending")
	g.Expect(dpu.Status.BMCDiagnostics.Job).NotTo(Equal(first))
	g.Expect(env.jobs()).To(HaveLen(2))
}

func TestBMCDiagnosticsFailureAfterARequest(t *testing.T) {
	env := newDiagEnv(t)
	g := env.g
	env.update(requested)
	env.reconcile(2)

	// The DPU fails while the requested Job runs: that dump predates the failure.
	env.update(inError)
	dpu := env.reconcile(2)
	g.Expect(dpu.Status.BMCDiagnostics).To(Equal(&provisioningv1.BMCDiagnosticsStatus{Job: dpu.Status.BMCDiagnostics.Job, Trigger: "request", FailureCollected: ptr.To(false)}))
	g.Expect(env.jobs()).To(HaveLen(1))

	env.finishJob(env.jobName(), batchv1.JobComplete)
	dpu = env.reconcile(3)
	env.expectCondition(dpu, metav1.ConditionUnknown, "Pending")
	g.Expect(dpu.Status.BMCDiagnostics.Trigger).To(Equal("failure"))
	g.Expect(dpu.Status.BMCDiagnostics.FailureCollected).To(HaveValue(BeTrue()))
	g.Expect(env.jobs()).To(HaveLen(2))
}

func TestBMCDiagnosticsWaits(t *testing.T) {
	waiting := func(t *testing.T, env *diagEnv, message string) {
		t.Helper()
		env.update(inError)
		dpu := env.reconcile(3)
		env.expectCondition(dpu, metav1.ConditionUnknown, "Waiting")
		cond := apimeta.FindStatusCondition(dpu.Status.Conditions, provisioningv1.DPUCondBMCDiagnostics.String())
		env.g.Expect(cond.Message).To(ContainSubstring(message))
		for _, job := range env.jobs() {
			env.g.Expect(job.Name).NotTo(Equal(env.jobName()))
		}
	}
	del := func(env *diagEnv, obj client.Object) {
		env.g.Expect(env.c.Delete(context.Background(), obj)).To(Succeed())
	}

	t.Run("for the BMC address", func(t *testing.T) {
		env := newDiagEnv(t)
		device := &provisioningv1.DPUDevice{}
		env.g.Expect(env.c.Get(context.Background(), types.NamespacedName{Namespace: diagNamespace, Name: "device-1"}, device)).To(Succeed())
		device.Status.BMCIP = nil
		env.g.Expect(env.c.Update(context.Background(), device)).To(Succeed())
		waiting(t, env, "BMC address")
	})

	t.Run("for the credentials, and continues once they are there", func(t *testing.T) {
		env := newDiagEnv(t)
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: rfclient.BMCPasswordSecret, Namespace: diagNamespace}}
		del(env, secret)
		waiting(t, env, "credentials")

		secret.Data = map[string][]byte{rfclient.BMCSharedPasswordKey: []byte("x")}
		env.g.Expect(env.c.Create(context.Background(), secret)).To(Succeed())
		env.expectCondition(env.reconcile(1), metav1.ConditionUnknown, "Pending")
		env.g.Expect(env.jobs()).To(HaveLen(1))
	})

	t.Run("for the CA certificate", func(t *testing.T) {
		env := newDiagEnv(t)
		del(env, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: operatorv1.DefaultCATrustBundleConfigMapName, Namespace: diagNamespace}})
		waiting(t, env, "certificate")
	})

	t.Run("for a free slot", func(t *testing.T) {
		running := make([]client.Object, 0, maxBMCDiagnosticsJobs)
		for i := range maxBMCDiagnosticsJobs {
			running = append(running, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
				Name: fmt.Sprintf("other-%d", i), Namespace: diagNamespace, Labels: map[string]string{bmcDiagnosticsLabel: "true"},
			}})
		}
		env := newDiagEnv(t, running...)
		env.update(inError)
		dpu := env.reconcile(3)
		env.expectCondition(dpu, metav1.ConditionUnknown, "Waiting")
		env.g.Expect(env.jobs()).To(HaveLen(maxBMCDiagnosticsJobs))

		// A finished Job frees its slot.
		env.finishJob("other-0", batchv1.JobComplete)
		env.expectCondition(env.reconcile(1), metav1.ConditionUnknown, "Pending")
	})

	t.Run("when Kubernetes refuses the Job", func(t *testing.T) {
		env := newDiagEnv(t)
		refusals := 0
		env.r.ctrlCtx.Client = interceptor.NewClient(env.c.(client.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*batchv1.Job); ok {
					refusals++
					return apierrors.NewForbidden(schema.GroupResource{Resource: "jobs"}, obj.GetName(),
						fmt.Errorf("exceeded quota, used: %d", refusals))
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		waiting(t, env, "Kubernetes refused the Job (Forbidden)")
		// The condition holds the kind of refusal only: a text that changes with every attempt
		// would be a write, and so a new attempt, every time.
		dpu := env.reconcile(2)
		cond := apimeta.FindStatusCondition(dpu.Status.Conditions, provisioningv1.DPUCondBMCDiagnostics.String())
		env.g.Expect(cond.Message).NotTo(ContainSubstring("quota"))
	})

	// A Job outlives the DPU it was started for, and a new DPU of the same device must not start a
	// second collection from the same BMC next to it.
	t.Run("for another collection from the same BMC", func(t *testing.T) {
		env := newDiagEnv(t, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name: "of-the-previous-dpu", Namespace: diagNamespace,
			Labels: map[string]string{bmcDiagnosticsLabel: "true", bmcDiagnosticsSerialLabel: diagSerial},
		}})
		waiting(t, env, "of-the-previous-dpu")

		env.finishJob("of-the-previous-dpu", batchv1.JobFailed)
		env.expectCondition(env.reconcile(1), metav1.ConditionUnknown, "Pending")
	})
}

func TestBMCDiagnosticsDedicatedPVC(t *testing.T) {
	config := &operatorv1.DPFOperatorConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "dpfoperatorconfig", Namespace: diagNamespace},
		Spec: operatorv1.DPFOperatorConfigSpec{
			ProvisioningController: &operatorv1.ProvisioningControllerConfiguration{BMCDiagnosticsPVCName: ptr.To("diag-pvc")},
		},
	}
	pvc := func(phase corev1.PersistentVolumeClaimPhase) *corev1.PersistentVolumeClaim {
		return &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "diag-pvc", Namespace: diagNamespace},
			Status:     corev1.PersistentVolumeClaimStatus{Phase: phase},
		}
	}

	t.Run("waits for a missing PVC", func(t *testing.T) {
		env := newDiagEnv(t, config.DeepCopy())
		env.update(inError)
		dpu := env.reconcile(3)
		env.expectCondition(dpu, metav1.ConditionUnknown, "Waiting")
		cond := apimeta.FindStatusCondition(dpu.Status.Conditions, provisioningv1.DPUCondBMCDiagnostics.String())
		env.g.Expect(cond.Message).To(ContainSubstring("diag-pvc"))
	})

	t.Run("waits for a PVC that is not bound", func(t *testing.T) {
		env := newDiagEnv(t, config.DeepCopy(), pvc(corev1.ClaimPending))
		env.update(inError)
		env.expectCondition(env.reconcile(3), metav1.ConditionUnknown, "Waiting")
		env.g.Expect(env.jobs()).To(BeEmpty())
	})

	t.Run("stores the archives on a bound PVC", func(t *testing.T) {
		env := newDiagEnv(t, config.DeepCopy(), pvc(corev1.ClaimBound))
		// The claim is read from the API server: a cached read would watch every claim in the cluster.
		env.r.ctrlCtx.Client = interceptor.NewClient(env.c.(client.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
					return fmt.Errorf("the claim must not be read through the cache")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		env.update(inError)
		env.reconcile(2)
		env.g.Expect(env.jobs()).To(HaveLen(1))
		pod := env.jobs()[0].Spec.Template.Spec
		env.g.Expect(pod.Containers[0].VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "archive", MountPath: "/bmc-diagnostics"}))
		env.g.Expect(pod.Containers[0].Command).To(ContainElements("--archive-min-free", "200Mi"))
		for _, volume := range pod.Volumes {
			if volume.Name == "archive" {
				env.g.Expect(volume.PersistentVolumeClaim.ClaimName).To(Equal("diag-pvc"))
			}
		}
	})
}

func TestBMCDiagnosticsSerialThatIsNotALabelValue(t *testing.T) {
	env := newDiagEnv(t)
	device := &provisioningv1.DPUDevice{}
	env.g.Expect(env.c.Get(context.Background(), types.NamespacedName{Namespace: diagNamespace, Name: "device-1"}, device)).To(Succeed())
	device.Spec.SerialNumber = "../etc"
	env.g.Expect(env.c.Update(context.Background(), device)).To(Succeed())
	env.update(inError)
	env.reconcile(2)

	env.g.Expect(env.jobs()).To(HaveLen(1))
	job := env.jobs()[0]
	env.g.Expect(job.Labels).To(HaveKeyWithValue("provisioning.dpu.nvidia.com/dpu-serial", "device-uid"))
	env.g.Expect(job.Spec.Template.Spec.Containers[0].Command).To(ContainElements("--serial", "device-uid"))
}

func TestBMCDiagnosticsSerialDiscoveredFromTheBMC(t *testing.T) {
	env := newDiagEnv(t)
	device := &provisioningv1.DPUDevice{}
	env.g.Expect(env.c.Get(context.Background(), types.NamespacedName{Namespace: diagNamespace, Name: "device-1"}, device)).To(Succeed())
	patch := client.MergeFrom(device.DeepCopy())
	device.Spec.SerialNumber = ""
	device.Status.SerialNumber = ptr.To(diagSerial)
	env.g.Expect(env.c.Patch(context.Background(), device, patch)).To(Succeed())
	env.update(inError)
	env.reconcile(2)

	env.g.Expect(env.jobs()).To(HaveLen(1))
	env.g.Expect(env.jobs()[0].Labels).To(HaveKeyWithValue("provisioning.dpu.nvidia.com/dpu-serial", diagSerial))
}

func TestBMCDiagnosticsRefusesAStepTakenOnAStaleRead(t *testing.T) {
	env := newDiagEnv(t)
	env.update(inError)
	stale := env.dpu()
	env.reconcile(1)
	accepted := env.jobName()

	// A second reconcile that still sees the DPU without its collection must not accept again.
	env.r.reconcileBMCDiagnostics(context.Background(), stale)
	env.g.Expect(env.jobName()).To(Equal(accepted))
}

// A DPU CRD older than the controller drops status.bmcDiagnostics. The collection then fails for
// having no Job name, and must not be started again and again.
func TestBMCDiagnosticsDoesNotRestartWhenItsStateIsDropped(t *testing.T) {
	env := newDiagEnv(t)
	env.update(func(dpu *provisioningv1.DPU) {
		dpu.Status.Phase = provisioningv1.DPUError
		apimeta.SetStatusCondition(&dpu.Status.Conditions, metav1.Condition{
			Type: provisioningv1.DPUCondBMCDiagnostics.String(), Status: metav1.ConditionFalse, Reason: bmcDiagnosticsReasonFailed,
		})
	})

	dpu := env.reconcile(3)

	env.expectCondition(dpu, metav1.ConditionFalse, "Failed")
	env.g.Expect(env.jobs()).To(BeEmpty())
}

func TestBMCDiagnosticsJobWakesItsDPUAndTheWaitingOnes(t *testing.T) {
	waitingDPU := func(name string) *provisioningv1.DPU {
		return &provisioningv1.DPU{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: diagNamespace},
			Status: provisioningv1.DPUStatus{Conditions: []metav1.Condition{{
				Type: provisioningv1.DPUCondBMCDiagnostics.String(), Status: metav1.ConditionUnknown, Reason: bmcDiagnosticsReasonWaiting,
			}}},
		}
	}
	names := func(requests []reconcile.Request) []string {
		names := make([]string, 0, len(requests))
		for _, request := range requests {
			names = append(names, request.Name)
		}
		return names
	}
	objects := make([]client.Object, 0, maxBMCDiagnosticsJobs+1)
	objects = append(objects, waitingDPU("waiting-a"), waitingDPU("waiting-b"))
	// All slots but one are taken.
	for i := range maxBMCDiagnosticsJobs - 1 {
		objects = append(objects, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("other-%d", i), Namespace: diagNamespace, Labels: map[string]string{bmcDiagnosticsLabel: "true"},
		}})
	}
	env := newDiagEnv(t, objects...)
	finished := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "finished", Namespace: diagNamespace,
		Labels:      map[string]string{bmcDiagnosticsLabel: "true"},
		Annotations: map[string]string{bmcDiagnosticsDPUAnnotation: diagDPUName},
	}}

	// Every waiting DPU is woken, whatever it waits for: one that waits for something else must not
	// keep the slot from the others.
	env.g.Expect(names(env.r.bmcDiagnosticsJobToDPUs(context.Background(), finished))).
		To(ConsistOf(diagDPUName, "waiting-a", "waiting-b"))

	// With no free slot only the Job's own DPU is woken.
	env.g.Expect(env.c.Create(context.Background(), &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name: "takes-the-last-slot", Namespace: diagNamespace, Labels: map[string]string{bmcDiagnosticsLabel: "true"},
	}})).To(Succeed())
	env.g.Expect(names(env.r.bmcDiagnosticsJobToDPUs(context.Background(), finished))).To(Equal([]string{diagDPUName}))

	// Any other Job is not ours.
	env.g.Expect(env.r.isBMCDiagnosticsJob(&batchv1.Job{})).To(BeFalse())
	env.g.Expect(env.r.isBMCDiagnosticsJob(finished)).To(BeTrue())
}

// A controller that is upgraded finds DPUs that failed long ago. Their BMC evidence is gone, so
// they are not collected from by themselves: only a failure this controller records is.
func TestBMCDiagnosticsOnlyForARecordedFailure(t *testing.T) {
	t.Run("a DPU that was already in Error starts nothing", func(t *testing.T) {
		env := newDiagEnv(t)
		env.update(func(dpu *provisioningv1.DPU) { dpu.Status.Phase = provisioningv1.DPUError })
		dpu := env.reconcile(3)
		env.g.Expect(dpu.Status.BMCDiagnostics).To(BeNil())
		env.g.Expect(env.jobs()).To(BeEmpty())

		// A request is still honored.
		env.update(requested)
		env.expectCondition(env.reconcile(2), metav1.ConditionUnknown, "Pending")
	})

	mark := func(change func(dpu *provisioningv1.DPU, next *provisioningv1.DPUStatus), config *operatorv1.DPFOperatorConfig) *provisioningv1.BMCDiagnosticsStatus {
		dpu := &provisioningv1.DPU{Status: provisioningv1.DPUStatus{
			Phase: provisioningv1.DPUOSInstalling, DeploymentMode: provisioningv1.DeploymentModeZeroTrust,
		}}
		next := dpu.Status.DeepCopy()
		next.Phase = provisioningv1.DPUError
		if change != nil {
			change(dpu, next)
		}
		markBMCDiagnosticsFailure(dpu, next, config)
		return next.BMCDiagnostics
	}
	pending := &provisioningv1.BMCDiagnosticsStatus{FailureCollected: ptr.To(false)}

	t.Run("entering Error records the failure", func(t *testing.T) {
		NewWithT(t).Expect(mark(nil, nil)).To(Equal(pending))
	})
	t.Run("not while the collection is disabled", func(t *testing.T) {
		NewWithT(t).Expect(mark(nil, disabledConfig())).To(BeNil())
	})
	t.Run("not when the DPU stays in Error", func(t *testing.T) {
		NewWithT(t).Expect(mark(func(dpu *provisioningv1.DPU, _ *provisioningv1.DPUStatus) { dpu.Status.Phase = provisioningv1.DPUError }, nil)).To(BeNil())
	})
	t.Run("not when it enters another phase", func(t *testing.T) {
		NewWithT(t).Expect(mark(func(_ *provisioningv1.DPU, next *provisioningv1.DPUStatus) { next.Phase = provisioningv1.DPURebooting }, nil)).To(BeNil())
	})
	t.Run("not for a host-trusted DPU", func(t *testing.T) {
		NewWithT(t).Expect(mark(func(_ *provisioningv1.DPU, next *provisioningv1.DPUStatus) {
			next.DeploymentMode = provisioningv1.DeploymentModeHostTrusted
		}, nil)).To(BeNil())
	})
	t.Run("an earlier collection keeps its Job and gets the failure recorded", func(t *testing.T) {
		earlier := &provisioningv1.BMCDiagnosticsStatus{Job: "j", Trigger: "request"}
		NewWithT(t).Expect(mark(func(_ *provisioningv1.DPU, next *provisioningv1.DPUStatus) { next.BMCDiagnostics = earlier }, nil)).
			To(Equal(&provisioningv1.BMCDiagnosticsStatus{Job: "j", Trigger: "request", FailureCollected: ptr.To(false)}))
		NewWithT(t).Expect(earlier.FailureCollected).To(BeNil(), "the status the DPU still holds must not change")
	})
	t.Run("a failure that already has its collection stays collected", func(t *testing.T) {
		collected := &provisioningv1.BMCDiagnosticsStatus{Job: "j", Trigger: "failure", FailureCollected: ptr.To(true)}
		NewWithT(t).Expect(mark(func(_ *provisioningv1.DPU, next *provisioningv1.DPUStatus) { next.BMCDiagnostics = collected }, nil)).To(Equal(collected))
	})

	// A request on a healthy DPU must not read as a failure that waits for its collection.
	t.Run("a DPU that fails while disabled, after a request, starts nothing", func(t *testing.T) {
		env := newDiagEnv(t)
		env.update(requested)
		dpu := env.reconcile(2)
		env.g.Expect(dpu.Status.BMCDiagnostics.FailureCollected).To(BeNil())
		env.finishJob(dpu.Status.BMCDiagnostics.Job, batchv1.JobComplete)
		env.reconcile(1)

		env.update(inErrorWith(disabledConfig()))
		dpu = env.reconcile(3)
		env.expectCondition(dpu, metav1.ConditionTrue, "Succeeded")
		env.g.Expect(env.jobs()).To(HaveLen(1))
	})
}

func TestBMCDiagnosticsCredentialSecret(t *testing.T) {
	jobSecret := func(t *testing.T, spec, status *string) string {
		env := newDiagEnv(t,
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "from-spec", Namespace: diagNamespace}, Data: map[string][]byte{rfclient.BMCSharedPasswordKey: []byte("x")}},
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "from-status", Namespace: diagNamespace}, Data: map[string][]byte{rfclient.BMCSharedPasswordKey: []byte("x")}},
		)
		device := &provisioningv1.DPUDevice{}
		env.g.Expect(env.c.Get(context.Background(), types.NamespacedName{Namespace: diagNamespace, Name: "device-1"}, device)).To(Succeed())
		device.Spec.BMCCredentialSecretName = spec
		device.Status.BMCCredentialSecretName = status
		env.g.Expect(env.c.Update(context.Background(), device)).To(Succeed())
		env.update(inError)
		env.reconcile(2)
		env.g.Expect(env.jobs()).To(HaveLen(1))
		for _, volume := range env.jobs()[0].Spec.Template.Spec.Volumes {
			if volume.Name == "bmc-credential" {
				return volume.Secret.SecretName
			}
		}
		return ""
	}

	t.Run("the one the BMC last accepted", func(t *testing.T) {
		NewWithT(t).Expect(jobSecret(t, ptr.To("from-spec"), ptr.To("from-status"))).To(Equal("from-status"))
	})
	// A BMC that never accepted a login has no recorded Secret, and that is a reason to be in Error.
	t.Run("the configured one when none was accepted yet", func(t *testing.T) {
		NewWithT(t).Expect(jobSecret(t, ptr.To("from-spec"), nil)).To(Equal("from-spec"))
	})
	t.Run("the shared one otherwise", func(t *testing.T) {
		NewWithT(t).Expect(jobSecret(t, nil, nil)).To(Equal(rfclient.BMCPasswordSecret))
	})
}

func TestBMCDiagnosticsFindsTheControllerInItsOwnNamespace(t *testing.T) {
	env := newDiagEnv(t, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "controller", Namespace: "controller-namespace"},
		Spec:       corev1.PodSpec{NodeName: "node-2", Containers: []corev1.Container{{Name: "manager", Image: "dpf-system:other"}}},
	})
	t.Setenv("POD_NAMESPACE", "controller-namespace")
	env.update(inError)
	env.reconcile(2)
	env.g.Expect(env.jobs()).To(HaveLen(1))
	env.g.Expect(env.jobs()[0].Spec.Template.Spec.NodeName).To(Equal("node-2"))
}

func TestBMCDiagnosticsUsesTheControllersCATrustBundle(t *testing.T) {
	previous := rfclient.CATrustBundleConfigMapName()
	rfclient.SetCATrustBundleConfigMapName("other-bundle")
	t.Cleanup(func() { rfclient.SetCATrustBundleConfigMapName(previous) })
	env := newDiagEnv(t, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "other-bundle", Namespace: diagNamespace},
		Data:       map[string]string{rfclient.CATrustBundleKey: "pem"},
	})
	env.update(inError)
	env.reconcile(2)
	env.g.Expect(env.jobs()).To(HaveLen(1))
	for _, volume := range env.jobs()[0].Spec.Template.Spec.Volumes {
		if volume.Name == "bmc-ca" {
			env.g.Expect(volume.ConfigMap.Name).To(Equal("other-bundle"))
		}
	}
}

// With many DPUs waiting, each is woken whenever a slot frees. The slot is checked on cached reads
// before anything is read from the API server, and its message never changes.
func TestBMCDiagnosticsChecksTheSlotFirst(t *testing.T) {
	running := make([]client.Object, 0, maxBMCDiagnosticsJobs+1)
	for i := range maxBMCDiagnosticsJobs + 1 {
		running = append(running, &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("other-%d", i), Namespace: diagNamespace, Labels: map[string]string{bmcDiagnosticsLabel: "true"},
		}})
	}
	env := newDiagEnv(t, running...)
	env.g.Expect(env.c.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: rfclient.BMCPasswordSecret, Namespace: diagNamespace}})).To(Succeed())
	env.update(inError)
	message := func() string {
		return apimeta.FindStatusCondition(env.reconcile(2).Status.Conditions, provisioningv1.DPUCondBMCDiagnostics.String()).Message
	}
	over := message()
	env.g.Expect(over).To(ContainSubstring("limit"))
	env.finishJob("other-0", batchv1.JobComplete)
	env.g.Expect(message()).To(Equal(over))
}

// Kubernetes creates a missing directory as root, and then the Job cannot write to it. The
// controller creates it itself before the first Job that uses the BFB volume.
func TestBMCDiagnosticsCreatesTheArchiveDirectoryOnTheBFBVolume(t *testing.T) {
	previous := bfbregistry.BFBRoot
	bfbregistry.BFBRoot = t.TempDir()
	t.Cleanup(func() { bfbregistry.BFBRoot = previous })
	env := newDiagEnv(t)
	env.update(inError)
	env.reconcile(2)
	env.g.Expect(filepath.Join(bfbregistry.BFBRoot, bfbregistry.BMCDiagnosticsDir)).To(BeADirectory())
}
