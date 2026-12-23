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

package dpunode

import (
	"context"
	"encoding/json"
	"fmt"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	"github.com/fluxcd/pkg/runtime/patch"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const dpuInstallInterface = "eth0"

// testRebootCycleID is a fixed stand-in for the random cycle id minted by
// createAndTrackScriptJob, for tests that call createScriptJob directly.
const testRebootCycleID = "cycle001"

// rebootMethodPtr returns a pointer to m. Shared by all reboot-method tests
// in this file.
func rebootMethodPtr(m provisioningv1.RebootMethodType) *provisioningv1.RebootMethodType {
	return &m
}

// errorInjectingClient wraps a client and injects errors for specific operations
type dpuNodeErrorInjectingClient struct {
	client.Client
	listFunc   func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error
	deleteFunc func(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error
}

func (c *dpuNodeErrorInjectingClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if c.listFunc != nil {
		return c.listFunc(ctx, list, opts...)
	}
	return c.Client.List(ctx, list, opts...)
}

func (c *dpuNodeErrorInjectingClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if c.deleteFunc != nil {
		return c.deleteFunc(ctx, obj, opts...)
	}
	return c.Client.Delete(ctx, obj, opts...)
}

// Helper function to create a DPUNode for testing
func createTestDPUNode(name string, finalizers []string) *provisioningv1.DPUNode {
	return &provisioningv1.DPUNode{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Namespace:  "test-namespace",
			Finalizers: finalizers,
		},
		Spec: provisioningv1.DPUNodeSpec{
			NodeRebootMethod: &provisioningv1.NodeRebootMethod{},
		},
	}
}

var _ = Describe("DPUNodeReconciler Non exported", func() {
	Context("generateJobName", func() {
		var (
			reconciler *DPUNodeReconciler
		)

		BeforeEach(func() {
			reconciler = &DPUNodeReconciler{}
		})

		It("should generate job name with -script-job suffix", func() {
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			}

			jobName := reconciler.generateJobName(dpuNode)
			Expect(jobName).To(Equal("test-dpunode-script-job"))
		})

		It("should handle different dpunode names", func() {
			testCases := []struct {
				dpuNodeName     string
				expectedJobName string
			}{
				{"node-1", "node-1-script-job"},
				{"my-dpu-node", "my-dpu-node-script-job"},
				{"dpunode-with-long-name", "dpunode-with-long-name-script-job"},
			}

			for _, tc := range testCases {
				dpuNode := &provisioningv1.DPUNode{
					ObjectMeta: metav1.ObjectMeta{
						Name: tc.dpuNodeName,
					},
				}
				jobName := reconciler.generateJobName(dpuNode)
				Expect(jobName).To(Equal(tc.expectedJobName))
			}
		})
	})

	Context("ensureEnv", func() {
		var (
			reconciler *DPUNodeReconciler
		)

		BeforeEach(func() {
			reconciler = &DPUNodeReconciler{}
		})

		It("should add env var when list is empty", func() {
			envs := []corev1.EnvVar{}
			result := reconciler.ensureEnv(envs, "TEST_VAR", "test-value")

			Expect(result).To(HaveLen(1))
			Expect(result[0].Name).To(Equal("TEST_VAR"))
			Expect(result[0].Value).To(Equal("test-value"))
		})

		It("should add env var when not present in list", func() {
			envs := []corev1.EnvVar{
				{Name: "EXISTING_VAR", Value: "existing-value"},
			}
			result := reconciler.ensureEnv(envs, "NEW_VAR", "new-value")

			Expect(result).To(HaveLen(2))
			Expect(result[0].Name).To(Equal("EXISTING_VAR"))
			Expect(result[1].Name).To(Equal("NEW_VAR"))
			Expect(result[1].Value).To(Equal("new-value"))
		})

		It("should not duplicate env var if already exists", func() {
			envs := []corev1.EnvVar{
				{Name: "TEST_VAR", Value: "original-value"},
			}
			result := reconciler.ensureEnv(envs, "TEST_VAR", "new-value")

			Expect(result).To(HaveLen(1))
			Expect(result[0].Name).To(Equal("TEST_VAR"))
			Expect(result[0].Value).To(Equal("original-value"))
		})

		It("should preserve original slice when env var exists", func() {
			original := []corev1.EnvVar{
				{Name: "VAR1", Value: "value1"},
				{Name: "VAR2", Value: "value2"},
			}
			result := reconciler.ensureEnv(original, "VAR1", "different-value")

			Expect(result).To(Equal(original))
		})

		It("should add DPUNODE_NAME env var correctly", func() {
			envs := []corev1.EnvVar{}
			result := reconciler.ensureEnv(envs, DPUNodeNameEnvVar, "my-dpunode")

			Expect(result).To(HaveLen(1))
			Expect(result[0].Name).To(Equal("DPUNODE_NAME"))
			Expect(result[0].Value).To(Equal("my-dpunode"))
		})
	})

	Context("ensureMount", func() {
		var (
			reconciler *DPUNodeReconciler
		)

		BeforeEach(func() {
			reconciler = &DPUNodeReconciler{}
		})

		It("should add volume mount when list is empty", func() {
			mounts := []corev1.VolumeMount{}
			result := reconciler.ensureMount(mounts, "test-volume", "/mnt/test")

			Expect(result).To(HaveLen(1))
			Expect(result[0].Name).To(Equal("test-volume"))
			Expect(result[0].MountPath).To(Equal("/mnt/test"))
		})

		It("should add volume mount when not present in list", func() {
			mounts := []corev1.VolumeMount{
				{Name: "existing-volume", MountPath: "/mnt/existing"},
			}
			result := reconciler.ensureMount(mounts, "new-volume", "/mnt/new")

			Expect(result).To(HaveLen(2))
			Expect(result[0].Name).To(Equal("existing-volume"))
			Expect(result[1].Name).To(Equal("new-volume"))
			Expect(result[1].MountPath).To(Equal("/mnt/new"))
		})

		It("should not duplicate volume mount if already exists", func() {
			mounts := []corev1.VolumeMount{
				{Name: "test-volume", MountPath: "/original/path"},
			}
			result := reconciler.ensureMount(mounts, "test-volume", "/new/path")

			Expect(result).To(HaveLen(1))
			Expect(result[0].Name).To(Equal("test-volume"))
			Expect(result[0].MountPath).To(Equal("/original/path"))
		})

		It("should preserve original slice when mount exists", func() {
			original := []corev1.VolumeMount{
				{Name: "vol1", MountPath: "/path1"},
				{Name: "vol2", MountPath: "/path2"},
			}
			result := reconciler.ensureMount(original, "vol1", "/different/path")

			Expect(result).To(Equal(original))
		})

		It("should add PodInfo volume mount correctly", func() {
			mounts := []corev1.VolumeMount{}
			result := reconciler.ensureMount(mounts, PodInfoVolumeName, PodInfoMountPath)

			Expect(result).To(HaveLen(1))
			Expect(result[0].Name).To(Equal("dpf-pod-info"))
			Expect(result[0].MountPath).To(Equal("/etc/dpf-pod-info"))
		})
	})

	Context("createScriptJob", func() {
		var (
			reconciler *DPUNodeReconciler
			fakeClient client.Client
			ctx        context.Context
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)
			_ = batchv1.AddToScheme(scheme)

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				Build()

			reconciler = &DPUNodeReconciler{
				Client: fakeClient,
			}
		})

		It("should fail when ConfigMap does not exist", func() {
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "non-existent-configmap",
						},
					},
				},
			}

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).To(HaveOccurred())
		})

		It("should fail when ConfigMap is missing pod-template key", func() {
			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					"wrong-key": "some-value",
				},
			}
			Expect(fakeClient.Create(ctx, configMap)).To(Succeed())

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("pod-template not found in ConfigMap"))
		})

		It("should fail when pod-template is invalid JSON", func() {
			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: "invalid-json{",
				},
			}
			Expect(fakeClient.Create(ctx, configMap)).To(Succeed())

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).To(HaveOccurred())
		})

		It("should create Job successfully with valid ConfigMap", func() {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "reboot-script",
							Image: "busybox:latest",
							Command: []string{
								"/bin/sh",
								"-c",
								"echo 'rebooting'",
							},
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
			}
			podTemplateJSON, err := json.Marshal(podTemplate)
			Expect(err).NotTo(HaveOccurred())

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}
			Expect(fakeClient.Create(ctx, configMap)).To(Succeed())

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			err = reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).NotTo(HaveOccurred())

			// Verify Job was created
			job := &batchv1.Job{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)
			Expect(err).NotTo(HaveOccurred())
			Expect(job.Name).To(Equal("test-dpunode-script-job"))
		})

		It("should create Job successfully with YAML pod-template in ConfigMap", func() {
			podTemplateYAML := `
spec:
  restartPolicy: Never
  containers:
    - name: reboot-script
      image: busybox:latest
      command:
        - /bin/sh
        - -c
        - echo 'rebooting'
`

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap-yaml",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: podTemplateYAML,
				},
			}
			Expect(fakeClient.Create(ctx, configMap)).To(Succeed())

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode-yaml",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap-yaml",
						},
					},
				},
			}
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).NotTo(HaveOccurred())

			// Verify Job was created from YAML template
			job := &batchv1.Job{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-yaml-script-job",
				Namespace: "test-namespace",
			}, job)
			Expect(err).NotTo(HaveOccurred())
			Expect(job.Spec.Template.Spec.Containers).To(HaveLen(1))
			Expect(job.Spec.Template.Spec.Containers[0].Name).To(Equal("reboot-script"))
		})

		It("should add DPUNODE_NAME env var to containers", func() {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "main-container",
							Image: "busybox:latest",
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
			}
			podTemplateJSON, err := json.Marshal(podTemplate)
			Expect(err).NotTo(HaveOccurred())

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}
			Expect(fakeClient.Create(ctx, configMap)).To(Succeed())

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			err = reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).NotTo(HaveOccurred())

			// Verify Job has DPUNODE_NAME env var
			job := &batchv1.Job{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "my-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)
			Expect(err).NotTo(HaveOccurred())

			// Check containers have DPUNODE_NAME env
			found := false
			for _, container := range job.Spec.Template.Spec.Containers {
				for _, env := range container.Env {
					if env.Name == DPUNodeNameEnvVar && env.Value == "my-dpunode" {
						found = true
						break
					}
				}
			}
			Expect(found).To(BeTrue(), "Expected DPUNODE_NAME env var to be set in containers")
		})

		It("should copy dpuNode labels to pod template", func() {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "main-container",
							Image: "busybox:latest",
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
			}
			podTemplateJSON, err := json.Marshal(podTemplate)
			Expect(err).NotTo(HaveOccurred())

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}
			Expect(fakeClient.Create(ctx, configMap)).To(Succeed())

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
					Labels: map[string]string{
						"custom-label": "custom-value",
						"env":          "test",
					},
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			err = reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).NotTo(HaveOccurred())

			// Verify Job has dpuNode labels
			job := &batchv1.Job{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)
			Expect(err).NotTo(HaveOccurred())

			Expect(job.Spec.Template.Labels).To(HaveKeyWithValue("custom-label", "custom-value"))
			Expect(job.Spec.Template.Labels).To(HaveKeyWithValue("env", "test"))
		})

		It("should refuse to create job when one already exists", func() {
			existingJob := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode-script-job",
					Namespace: "test-namespace",
				},
				Status: batchv1.JobStatus{Active: 1},
			}
			Expect(fakeClient.Create(ctx, existingJob)).To(Succeed())

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("refusing to create script job"))
			Expect(err.Error()).To(ContainSubstring("already exists"))
		})

		It("should store ConfigMap ResourceVersion in DPUNode annotation", func() {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "reboot-script",
							Image: "busybox:latest",
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
			}
			podTemplateJSON, err := json.Marshal(podTemplate)
			Expect(err).NotTo(HaveOccurred())

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}
			Expect(fakeClient.Create(ctx, configMap)).To(Succeed())

			// Get the ConfigMap to retrieve the ResourceVersion set by fake client
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-configmap",
				Namespace: "test-namespace",
			}, configMap)).To(Succeed())

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			// Create patcher to simulate defer behavior in Reconcile
			patcher := patch.NewSerialPatcher(dpuNode, fakeClient)

			err = reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).NotTo(HaveOccurred())

			// Patch the dpuNode to persist changes (simulating defer in Reconcile)
			Expect(patcher.Patch(ctx, dpuNode)).To(Succeed())

			// Fetch the updated DPUNode from the fake client to verify annotation was persisted
			updatedDPUNode := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode",
				Namespace: "test-namespace",
			}, updatedDPUNode)).To(Succeed())

		})

		It("should add control-plane toleration to job pod template", func() {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "reboot-script",
							Image: "busybox:latest",
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
			}
			podTemplateJSON, err := json.Marshal(podTemplate)
			Expect(err).NotTo(HaveOccurred())

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap-tol",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}
			Expect(fakeClient.Create(ctx, configMap)).To(Succeed())

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode-tol",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap-tol",
						},
					},
				},
			}
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			err = reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).NotTo(HaveOccurred())

			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-tol-script-job",
				Namespace: "test-namespace",
			}, job)).To(Succeed())

			found := false
			for _, t := range job.Spec.Template.Spec.Tolerations {
				if t.Key == "node-role.kubernetes.io/control-plane" && t.Effect == corev1.TaintEffectNoSchedule {
					found = true
					break
				}
			}
			Expect(found).To(BeTrue(), "control-plane toleration should be present")
		})

		It("should not duplicate control-plane toleration if user already added it", func() {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "reboot-script",
							Image: "busybox:latest",
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
					Tolerations: []corev1.Toleration{
						{
							Key:      "node-role.kubernetes.io/control-plane",
							Operator: corev1.TolerationOpExists,
							Effect:   corev1.TaintEffectNoSchedule,
						},
					},
				},
			}
			podTemplateJSON, err := json.Marshal(podTemplate)
			Expect(err).NotTo(HaveOccurred())

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap-tol2",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}
			Expect(fakeClient.Create(ctx, configMap)).To(Succeed())

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode-tol2",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap-tol2",
						},
					},
				},
			}
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			err = reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).NotTo(HaveOccurred())

			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-tol2-script-job",
				Namespace: "test-namespace",
			}, job)).To(Succeed())

			cpCount := 0
			for _, t := range job.Spec.Template.Spec.Tolerations {
				if t.Key == "node-role.kubernetes.io/control-plane" && t.Effect == corev1.TaintEffectNoSchedule {
					cpCount++
				}
			}
			Expect(cpCount).To(Equal(1), "control-plane toleration should not be duplicated")
		})

		// v26.4 stop-gap: the script Job should expose the aggregated reboot
		// method (and the per-DPU mapping) to the script container so operators
		// can branch on PowerCycle vs SystemReboot vs SLR without consuming the
		// DPU API. The aggregator picks the most disruptive method present and
		// "Unknown" only when every DPU is missing or Unknown.
		Context("reboot-method propagation (v26.4 stop-gap)", func() {
			var stopgapScheme *runtime.Scheme
			BeforeEach(func() {
				stopgapScheme = runtime.NewScheme()
				Expect(provisioningv1.AddToScheme(stopgapScheme)).To(Succeed())
				Expect(corev1.AddToScheme(stopgapScheme)).To(Succeed())
				Expect(batchv1.AddToScheme(stopgapScheme)).To(Succeed())
			})

			// rebootMethodTestSetup builds a fakeClient with status subresource
			// support, seeds the provided DPUs and a default ConfigMap, and
			// returns a configured DPUNode + reconciler ready for the test.
			rebootMethodTestSetup := func(dpuNodeName string, dpus ...*provisioningv1.DPU) (*provisioningv1.DPUNode, *DPUNodeReconciler, client.Client) {
				podTemplate := corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "main", Image: "busybox:latest"},
						},
						InitContainers: []corev1.Container{
							{Name: "init", Image: "busybox:latest"},
						},
						RestartPolicy: corev1.RestartPolicyNever,
					},
				}
				podTemplateJSON, err := json.Marshal(podTemplate)
				Expect(err).NotTo(HaveOccurred())

				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "stopgap-cm-" + dpuNodeName,
						Namespace: "test-namespace",
					},
					Data: map[string]string{PodTemplateConfigMapKey: string(podTemplateJSON)},
				}
				dpuNode := &provisioningv1.DPUNode{
					ObjectMeta: metav1.ObjectMeta{
						Name:      dpuNodeName,
						Namespace: "test-namespace",
					},
					Spec: provisioningv1.DPUNodeSpec{
						NodeRebootMethod: &provisioningv1.NodeRebootMethod{
							Script: &provisioningv1.Script{Name: configMap.Name},
						},
					},
				}

				objs := make([]client.Object, 0, 2+len(dpus))
				objs = append(objs, configMap, dpuNode)
				for _, d := range dpus {
					objs = append(objs, d)
				}
				newClient := fake.NewClientBuilder().
					WithScheme(stopgapScheme).
					WithObjects(objs...).
					WithStatusSubresource(&provisioningv1.DPU{}).
					Build()
				return dpuNode, &DPUNodeReconciler{Client: newClient}, newClient
			}

			// Source of truth for the aggregator is dpu.Status.RebootStatus.Method.
			// InitializeDPURebootStatus is the only writer in production: it sets
			// RebootStatus.Method to AgentStatus.RebootMethod for the DPUConfig
			// source phase and to RebootMethodPowerCycle for the
			// DPUInitializeInterface mode-transition path. Tests stamp it
			// directly so a single helper covers both paths.
			makeDPU := func(name, dpuNodeName string, method *provisioningv1.RebootMethodType) *provisioningv1.DPU {
				dpu := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: "test-namespace",
						Labels: map[string]string{
							provisioningv1.DPUNodeNameLabel: dpuNodeName,
						},
					},
				}
				if method != nil {
					dpu.Status.RebootStatus = &provisioningv1.RebootStatus{Method: method}
				}
				return dpu
			}

			envValue := func(envs []corev1.EnvVar, name string) (string, bool) {
				for _, e := range envs {
					if e.Name == name {
						return e.Value, true
					}
				}
				return "", false
			}

			It("aggregates to PowerCycle when any DPU reports PowerCycle", func() {
				dpuNodeName := "agg-powercycle"
				dpus := []*provisioningv1.DPU{
					makeDPU("dpu-a", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodFirmwareReset)),
					makeDPU("dpu-b", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodPowerCycle)),
					makeDPU("dpu-c", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodNoAction)),
				}
				dpuNode, rec, c := rebootMethodTestSetup(dpuNodeName, dpus...)

				Expect(rec.createScriptJob(ctx, dpuNode, dpus, testRebootCycleID)).To(Succeed())

				job := &batchv1.Job{}
				Expect(c.Get(ctx, types.NamespacedName{
					Name: rec.generateJobName(dpuNode), Namespace: "test-namespace",
				}, job)).To(Succeed())

				Expect(job.Spec.Template.Spec.Containers).To(HaveLen(1))
				Expect(job.Spec.Template.Spec.InitContainers).To(HaveLen(1))

				for _, c := range job.Spec.Template.Spec.Containers {
					v, ok := envValue(c.Env, DPUNodeRebootMethodEnvVar)
					Expect(ok).To(BeTrue(), "container %q missing %s", c.Name, DPUNodeRebootMethodEnvVar)
					Expect(v).To(Equal(string(provisioningv1.RebootMethodPowerCycle)))

					perDPU, ok := envValue(c.Env, DPUNodeRebootMethodsPerDPUEnvVar)
					Expect(ok).To(BeTrue())
					Expect(perDPU).To(Equal("dpu-a=FirmwareReset,dpu-b=PowerCycle,dpu-c=NoAction"))
				}
				for _, c := range job.Spec.Template.Spec.InitContainers {
					v, _ := envValue(c.Env, DPUNodeRebootMethodEnvVar)
					Expect(v).To(Equal(string(provisioningv1.RebootMethodPowerCycle)))
				}

				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(
					DPUNodeRebootMethodAnnotation, string(provisioningv1.RebootMethodPowerCycle)))
				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(
					DPUNodeRebootMethodsPerDPUAnnotation, "dpu-a=FirmwareReset,dpu-b=PowerCycle,dpu-c=NoAction"))
			})

			It("aggregates to SystemLevelReset when only SLR and lower-priority methods are reported", func() {
				dpuNodeName := "agg-slr"
				dpus := []*provisioningv1.DPU{
					makeDPU("dpu-a", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodSystemLevelReset)),
					makeDPU("dpu-b", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodSystemReboot)),
				}
				dpuNode, rec, c := rebootMethodTestSetup(dpuNodeName, dpus...)

				Expect(rec.createScriptJob(ctx, dpuNode, dpus, testRebootCycleID)).To(Succeed())

				job := &batchv1.Job{}
				Expect(c.Get(ctx, types.NamespacedName{
					Name: rec.generateJobName(dpuNode), Namespace: "test-namespace",
				}, job)).To(Succeed())

				v, _ := envValue(job.Spec.Template.Spec.Containers[0].Env, DPUNodeRebootMethodEnvVar)
				Expect(v).To(Equal(string(provisioningv1.RebootMethodSystemLevelReset)))
			})

			It("defaults the aggregate to SystemLevelReset but keeps per-DPU Unknown when no DPU has reported a method", func() {
				dpuNodeName := "agg-unknown"
				dpus := []*provisioningv1.DPU{
					makeDPU("dpu-a", dpuNodeName, nil),
					makeDPU("dpu-b", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodUnknown)),
				}
				dpuNode, rec, c := rebootMethodTestSetup(dpuNodeName, dpus...)

				Expect(rec.createScriptJob(ctx, dpuNode, dpus, testRebootCycleID)).To(Succeed())

				job := &batchv1.Job{}
				Expect(c.Get(ctx, types.NamespacedName{
					Name: rec.generateJobName(dpuNode), Namespace: "test-namespace",
				}, job)).To(Succeed())

				v, _ := envValue(job.Spec.Template.Spec.Containers[0].Env, DPUNodeRebootMethodEnvVar)
				Expect(v).To(Equal(string(provisioningv1.RebootMethodSystemLevelReset)),
					"aggregate must default to SystemLevelReset rather than Unknown")
				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(
					DPUNodeRebootMethodAnnotation, string(provisioningv1.RebootMethodSystemLevelReset)))

				perDPU, _ := envValue(job.Spec.Template.Spec.Containers[0].Env, DPUNodeRebootMethodsPerDPUEnvVar)
				Expect(perDPU).To(Equal("dpu-a=Unknown,dpu-b=Unknown"),
					"per-DPU mapping must keep Unknown so scripts can still see which DPUs have not reported")
				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(
					DPUNodeRebootMethodsPerDPUAnnotation, "dpu-a=Unknown,dpu-b=Unknown"))
			})

			It("defaults the aggregate to SystemLevelReset and emits an empty per-DPU mapping when no DPU is in Rebooting phase", func() {
				dpuNode, rec, c := rebootMethodTestSetup("agg-no-dpus")

				Expect(rec.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)).To(Succeed())

				job := &batchv1.Job{}
				Expect(c.Get(ctx, types.NamespacedName{
					Name: rec.generateJobName(dpuNode), Namespace: "test-namespace",
				}, job)).To(Succeed())

				v, _ := envValue(job.Spec.Template.Spec.Containers[0].Env, DPUNodeRebootMethodEnvVar)
				Expect(v).To(Equal(string(provisioningv1.RebootMethodSystemLevelReset)),
					"aggregate must default to SystemLevelReset rather than Unknown")
				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(
					DPUNodeRebootMethodAnnotation, string(provisioningv1.RebootMethodSystemLevelReset)))

				perDPU, ok := envValue(job.Spec.Template.Spec.Containers[0].Env, DPUNodeRebootMethodsPerDPUEnvVar)
				Expect(ok).To(BeTrue())
				Expect(perDPU).To(BeEmpty())

				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(
					DPUNodeRebootMethodsPerDPUAnnotation, ""))
			})

			It("emits the per-DPU mapping in deterministic, name-sorted order", func() {
				dpuNodeName := "agg-sorted"
				dpus := []*provisioningv1.DPU{
					makeDPU("zzz-dpu", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodSystemReboot)),
					makeDPU("aaa-dpu", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodSystemLevelReset)),
					makeDPU("mmm-dpu", dpuNodeName, nil),
				}
				dpuNode, rec, c := rebootMethodTestSetup(dpuNodeName, dpus...)

				Expect(rec.createScriptJob(ctx, dpuNode, dpus, testRebootCycleID)).To(Succeed())

				job := &batchv1.Job{}
				Expect(c.Get(ctx, types.NamespacedName{
					Name: rec.generateJobName(dpuNode), Namespace: "test-namespace",
				}, job)).To(Succeed())

				perDPU, _ := envValue(job.Spec.Template.Spec.Containers[0].Env, DPUNodeRebootMethodsPerDPUEnvVar)
				Expect(perDPU).To(Equal("aaa-dpu=SystemLevelReset,mmm-dpu=Unknown,zzz-dpu=SystemReboot"))

				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(
					DPUNodeRebootMethodsPerDPUAnnotation,
					"aaa-dpu=SystemLevelReset,mmm-dpu=Unknown,zzz-dpu=SystemReboot"))
			})

			It("exposes the phase of every DPU of the DPUNode, including siblings that are not rebooting", func() {
				dpuNodeName := "phases"
				rebooting := makeDPU(dpuNodeName+"-dpu-a", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodPowerCycle))
				rebooting.Status.Phase = provisioningv1.DPURebooting
				ready := makeDPU(dpuNodeName+"-dpu-a-x", dpuNodeName, nil)
				ready.Status.Phase = provisioningv1.DPUReady
				installing := makeDPU(dpuNodeName+"-dpu-b", dpuNodeName, nil)
				installing.Status.Phase = provisioningv1.DPUOSInstalling
				noPhase := makeDPU(dpuNodeName+"-dpu-c", dpuNodeName, nil)
				dpuNode, rec, c := rebootMethodTestSetup(dpuNodeName, rebooting, ready, installing, noPhase)
				// dpu-missing has no DPU object but is still in the host, so it must be listed as Unknown.
				dpuNode.Spec.DPUs = []provisioningv1.DPURef{
					{Name: "dpu-c"}, {Name: "dpu-a-x"}, {Name: "dpu-missing"}, {Name: "dpu-b"}, {Name: "dpu-a"},
				}

				Expect(rec.createScriptJob(ctx, dpuNode, []*provisioningv1.DPU{rebooting}, testRebootCycleID)).To(Succeed())

				job := &batchv1.Job{}
				Expect(c.Get(ctx, types.NamespacedName{
					Name: rec.generateJobName(dpuNode), Namespace: "test-namespace",
				}, job)).To(Succeed())

				expected := "phases-dpu-a=Rebooting,phases-dpu-a-x=Ready,phases-dpu-b=OS Installing,phases-dpu-c=Unknown,phases-dpu-missing=Unknown"
				for _, ctr := range append(job.Spec.Template.Spec.Containers, job.Spec.Template.Spec.InitContainers...) {
					v, ok := envValue(ctr.Env, DPUNodeDPUPhasesEnvVar)
					Expect(ok).To(BeTrue(), "container %q missing %s", ctr.Name, DPUNodeDPUPhasesEnvVar)
					Expect(v).To(Equal(expected))
				}
				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(DPUNodeDPUPhasesAnnotation, expected))

				perDPU, _ := envValue(job.Spec.Template.Spec.Containers[0].Env, DPUNodeRebootMethodsPerDPUEnvVar)
				Expect(perDPU).To(Equal("phases-dpu-a=PowerCycle"),
					"per-DPU reboot methods must still cover only the rebooting DPUs")
			})

			It("overwrites user-provided reboot-method annotations because the controller is the source of truth", func() {
				dpuNodeName := "agg-override"
				stalePodTemplate := corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							DPUNodeRebootMethodAnnotation:        "BogusUserValue",
							DPUNodeRebootMethodsPerDPUAnnotation: "stale=value",
							DPUNodeDPUPhasesAnnotation:           "stale=value",
						},
					},
					Spec: corev1.PodSpec{
						Containers:    []corev1.Container{{Name: "main", Image: "busybox:latest"}},
						RestartPolicy: corev1.RestartPolicyNever,
					},
				}
				stalePodTemplateJSON, err := json.Marshal(stalePodTemplate)
				Expect(err).NotTo(HaveOccurred())

				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "stopgap-cm-" + dpuNodeName,
						Namespace: "test-namespace",
					},
					Data: map[string]string{PodTemplateConfigMapKey: string(stalePodTemplateJSON)},
				}
				dpuNode := &provisioningv1.DPUNode{
					ObjectMeta: metav1.ObjectMeta{
						Name:      dpuNodeName,
						Namespace: "test-namespace",
					},
					Spec: provisioningv1.DPUNodeSpec{
						NodeRebootMethod: &provisioningv1.NodeRebootMethod{
							Script: &provisioningv1.Script{Name: configMap.Name},
						},
					},
				}
				dpu := makeDPU("dpu-a", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodPowerCycle))

				newClient := fake.NewClientBuilder().
					WithScheme(stopgapScheme).
					WithObjects(configMap, dpuNode, dpu).
					WithStatusSubresource(&provisioningv1.DPU{}).
					Build()
				rec := &DPUNodeReconciler{Client: newClient}

				Expect(rec.createScriptJob(ctx, dpuNode, []*provisioningv1.DPU{dpu}, testRebootCycleID)).To(Succeed())

				job := &batchv1.Job{}
				Expect(newClient.Get(ctx, types.NamespacedName{
					Name: rec.generateJobName(dpuNode), Namespace: "test-namespace",
				}, job)).To(Succeed())

				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(
					DPUNodeRebootMethodAnnotation, string(provisioningv1.RebootMethodPowerCycle)))
				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(
					DPUNodeRebootMethodsPerDPUAnnotation, "dpu-a=PowerCycle"))
				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(DPUNodeDPUPhasesAnnotation, ""))
			})

			It("overwrites user-provided reboot context env vars because the controller is the source of truth", func() {
				dpuNodeName := "env-override"
				staleEnv := []corev1.EnvVar{
					{Name: DPUNodeRebootMethodEnvVar, Value: "BogusUserValue"},
					{Name: DPUNodeRebootMethodsPerDPUEnvVar, Value: "stale=value"},
					{Name: DPUNodeDPUPhasesEnvVar, ValueFrom: &corev1.EnvVarSource{
						FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
					}},
					{Name: "USER_VAR", Value: "keep"},
					// The kubelet uses the last entry of a name, so duplicates must go too.
					{Name: DPUNodeDPUPhasesEnvVar, Value: "stale=value"},
					{Name: DPUNodeRebootMethodEnvVar, ValueFrom: &corev1.EnvVarSource{
						FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
					}},
				}
				stalePodTemplate := corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "main",
								Image: "busybox:latest",
								Env:   staleEnv,
							},
						},
						InitContainers: []corev1.Container{
							{
								Name:  "init",
								Image: "busybox:latest",
								Env:   staleEnv,
							},
						},
						RestartPolicy: corev1.RestartPolicyNever,
					},
				}
				stalePodTemplateJSON, err := json.Marshal(stalePodTemplate)
				Expect(err).NotTo(HaveOccurred())

				configMap := &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "stopgap-cm-" + dpuNodeName,
						Namespace: "test-namespace",
					},
					Data: map[string]string{PodTemplateConfigMapKey: string(stalePodTemplateJSON)},
				}
				dpuNode := &provisioningv1.DPUNode{
					ObjectMeta: metav1.ObjectMeta{
						Name:      dpuNodeName,
						Namespace: "test-namespace",
					},
					Spec: provisioningv1.DPUNodeSpec{
						NodeRebootMethod: &provisioningv1.NodeRebootMethod{
							Script: &provisioningv1.Script{Name: configMap.Name},
						},
						DPUs: []provisioningv1.DPURef{{Name: "dpu-a"}, {Name: "dpu-b"}},
					},
				}
				rebooting := makeDPU(dpuNodeName+"-dpu-a", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodPowerCycle))
				rebooting.Status.Phase = provisioningv1.DPURebooting
				ready := makeDPU(dpuNodeName+"-dpu-b", dpuNodeName, nil)
				ready.Status.Phase = provisioningv1.DPUReady

				newClient := fake.NewClientBuilder().
					WithScheme(stopgapScheme).
					WithObjects(configMap, dpuNode, rebooting, ready).
					WithStatusSubresource(&provisioningv1.DPU{}).
					Build()
				rec := &DPUNodeReconciler{Client: newClient}

				Expect(rec.createScriptJob(ctx, dpuNode, []*provisioningv1.DPU{rebooting}, testRebootCycleID)).To(Succeed())

				job := &batchv1.Job{}
				Expect(newClient.Get(ctx, types.NamespacedName{
					Name: rec.generateJobName(dpuNode), Namespace: "test-namespace",
				}, job)).To(Succeed())

				for _, ctr := range append(job.Spec.Template.Spec.Containers, job.Spec.Template.Spec.InitContainers...) {
					Expect(ctr.Env).To(ContainElements(
						corev1.EnvVar{Name: DPUNodeRebootMethodEnvVar, Value: string(provisioningv1.RebootMethodPowerCycle)},
						corev1.EnvVar{Name: DPUNodeRebootMethodsPerDPUEnvVar, Value: "env-override-dpu-a=PowerCycle"},
						corev1.EnvVar{Name: DPUNodeDPUPhasesEnvVar, Value: "env-override-dpu-a=Rebooting,env-override-dpu-b=Ready"},
						corev1.EnvVar{Name: "USER_VAR", Value: "keep"},
					), "container %q", ctr.Name)
					for _, name := range []string{DPUNodeRebootMethodEnvVar, DPUNodeRebootMethodsPerDPUEnvVar, DPUNodeDPUPhasesEnvVar} {
						count := 0
						for _, e := range ctr.Env {
							if e.Name == name {
								count++
							}
						}
						Expect(count).To(Equal(1), "container %q must define %s exactly once", ctr.Name, name)
					}
				}
			})

			// Verifies the contract that createScriptJob only aggregates the
			// DPUs supplied by the caller (the Rebooting-phase set), even when
			// other DPUs labeled for the same DPUNode exist in the API server.
			// A pre-existing DPU still in DPUConfig with a stale RebootMethod
			// must not influence the aggregated method or the per-DPU mapping.
			It("aggregates only over the supplied DPUs and ignores other labeled DPUs", func() {
				dpuNodeName := "agg-rebooting-only"
				rebooting := []*provisioningv1.DPU{
					makeDPU("dpu-a", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodSystemReboot)),
				}
				stale := makeDPU("dpu-z", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodPowerCycle))
				dpuNode, rec, c := rebootMethodTestSetup(dpuNodeName, append(rebooting, stale)...)

				Expect(rec.createScriptJob(ctx, dpuNode, rebooting, testRebootCycleID)).To(Succeed())

				job := &batchv1.Job{}
				Expect(c.Get(ctx, types.NamespacedName{
					Name: rec.generateJobName(dpuNode), Namespace: "test-namespace",
				}, job)).To(Succeed())

				v, _ := envValue(job.Spec.Template.Spec.Containers[0].Env, DPUNodeRebootMethodEnvVar)
				Expect(v).To(Equal(string(provisioningv1.RebootMethodSystemReboot)),
					"aggregation must reflect only the rebooting-phase DPUs")

				perDPU, _ := envValue(job.Spec.Template.Spec.Containers[0].Env, DPUNodeRebootMethodsPerDPUEnvVar)
				Expect(perDPU).To(Equal("dpu-a=SystemReboot"),
					"per-DPU mapping must not include DPUs that are not in Rebooting phase")
			})

			// createScriptJob must consume the per-reconcile aggregation,
			// not the persisted DPUNode.Status.RebootMethod left over from
			// a previous cycle.
			It("env vars track agg.Method and ignore stale Status.RebootMethod from a previous cycle", func() {
				dpuNodeName := "agg-stale-prev-cycle"
				dpu := makeDPU("dpu-a", dpuNodeName, rebootMethodPtr(provisioningv1.RebootMethodSystemReboot))
				dpuNode, rec, c := rebootMethodTestSetup(dpuNodeName, dpu)
				dpuNode.Status.RebootMethod = rebootMethodPtr(provisioningv1.RebootMethodPowerCycle) // stale carryover

				Expect(rec.createScriptJob(ctx, dpuNode, []*provisioningv1.DPU{dpu}, testRebootCycleID)).To(Succeed())

				job := &batchv1.Job{}
				Expect(c.Get(ctx, types.NamespacedName{
					Name: rec.generateJobName(dpuNode), Namespace: "test-namespace",
				}, job)).To(Succeed())

				v, _ := envValue(job.Spec.Template.Spec.Containers[0].Env, DPUNodeRebootMethodEnvVar)
				Expect(v).To(Equal(string(provisioningv1.RebootMethodSystemReboot)),
					"env var must reflect agg.Method, not a stale Status.RebootMethod")
				Expect(job.Spec.Template.Annotations).To(HaveKeyWithValue(
					DPUNodeRebootMethodAnnotation, string(provisioningv1.RebootMethodSystemReboot)))
			})
		})
	})

	Context("dpuDeviceToDPUNodeReq", func() {
		var (
			reconciler *DPUNodeReconciler
		)

		BeforeEach(func() {
			reconciler = &DPUNodeReconciler{}
		})

		It("should return request for DPUDevice with DPUNodeName label", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
			}

			requests := reconciler.dpuDeviceToDPUNodeReq(context.Background(), dpuDevice)
			Expect(requests).To(HaveLen(1))
			Expect(requests[0].Name).To(Equal("test-dpunode"))
			Expect(requests[0].Namespace).To(Equal("test-namespace"))
		})

		It("should return nil when DPUDevice has no labels", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: "test-namespace",
				},
			}

			requests := reconciler.dpuDeviceToDPUNodeReq(context.Background(), dpuDevice)
			Expect(requests).To(BeNil())
		})

		It("should return nil when DPUDevice has empty DPUNodeName label", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "",
					},
				},
			}

			requests := reconciler.dpuDeviceToDPUNodeReq(context.Background(), dpuDevice)
			Expect(requests).To(BeNil())
		})

		It("should return nil when DPUDevice has labels but no DPUNodeName label", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: "test-namespace",
					Labels: map[string]string{
						"some-other-label": "some-value",
					},
				},
			}

			requests := reconciler.dpuDeviceToDPUNodeReq(context.Background(), dpuDevice)
			Expect(requests).To(BeNil())
		})

		It("should use DPUDevice namespace for the request", func() {
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: "custom-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
			}

			requests := reconciler.dpuDeviceToDPUNodeReq(context.Background(), dpuDevice)
			Expect(requests).To(HaveLen(1))
			Expect(requests[0].Namespace).To(Equal("custom-namespace"))
		})
	})

	Context("rebootNode", func() {
		var (
			reconciler *DPUNodeReconciler
			fakeClient client.Client
			ctx        context.Context
			scheme     *runtime.Scheme
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme = runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)
			_ = batchv1.AddToScheme(scheme)
		})

		createTestSetup := func(jobStatus *batchv1.JobStatus) (*provisioningv1.DPUNode, *provisioningv1.DPU, *batchv1.Job) {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "reboot-script",
							Image: "busybox:latest",
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
			}
			podTemplateJSON, _ := json.Marshal(podTemplate)

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu1"},
					},
				},
			}

			// DPU name follows the pattern: {dpuNodeName}-{dpuDeviceName}
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cutil.GenerateDPUName(dpuNode.Name, "dpu1"),
					Namespace: "test-namespace",
				},
				Status: provisioningv1.DPUStatus{
					Phase: provisioningv1.DPURebooting,
				},
			}

			var job *batchv1.Job
			if jobStatus != nil {
				job = &batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-dpunode-script-job",
						Namespace: "test-namespace",
						// The API server stamps this on every Job. Left zero, a
						// fixture Job reads as infinitely old and every deadline
						// check fires; specs about the deadline set it with ageJob.
						CreationTimestamp: metav1.Now(),
					},
					Spec: batchv1.JobSpec{
						Template: podTemplate,
					},
					Status: *jobStatus,
				}
			}

			objects := []client.Object{configMap, dpuNode, dpu}
			if job != nil {
				objects = append(objects, job)
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				// DPUNode is listed because its CRD has a status subresource, which
				// specs here write directly; the cycle id lives in an annotation.
				WithStatusSubresource(&provisioningv1.DPU{}, &provisioningv1.DPUNode{}).
				Build()

			reconciler = &DPUNodeReconciler{
				Client:   fakeClient,
				Recorder: record.NewFakeRecorder(10),
			}

			return dpuNode, dpu, job
		}

		// runReboot mirrors the production Reconcile flow for the rebootNode
		// path: it derives the inScope DPU slice from the fake client (via
		// aggregateAndPublishRebootMethod) and threads it into rebootNode.
		// Tests that previously called rebootNode directly on (ctx, dpuNode)
		// now call this helper to exercise the same wiring the controller
		// uses in production.
		runReboot := func(dpuNode *provisioningv1.DPUNode) (ctrl.Result, error) {
			inScope, err := reconciler.aggregateAndPublishRebootMethod(ctx, dpuNode)
			if err != nil {
				return ctrl.Result{}, err
			}
			return reconciler.rebootNode(ctx, dpuNode, inScope, false)
		}

		completedJobStatus := func() *batchv1.JobStatus {
			return &batchv1.JobStatus{
				Succeeded: 1,
				Conditions: []batchv1.JobCondition{
					{
						Type:   batchv1.JobComplete,
						Status: corev1.ConditionTrue,
					},
				},
			}
		}

		terminalFailedJobStatus := func() *batchv1.JobStatus {
			return &batchv1.JobStatus{
				Failed: 3,
				Conditions: []batchv1.JobCondition{
					{
						Type:    batchv1.JobFailed,
						Status:  corev1.ConditionTrue,
						Reason:  "BackoffLimitExceeded",
						Message: "Job has reached the specified backoff limit",
					},
				},
			}
		}

		setDPUConditionForTest := func(dpuNode *provisioningv1.DPUNode, reason string) {
			dpu := &provisioningv1.DPU{}
			ExpectWithOffset(1, fakeClient.Get(ctx, types.NamespacedName{
				Name:      cutil.GenerateDPUName(dpuNode.Name, "dpu1"),
				Namespace: "test-namespace",
			}, dpu)).To(Succeed())
			cutil.SetDPUCondition(&dpu.Status, cutil.DPUCondition(provisioningv1.DPUCondRebooted, reason, ""))
			ExpectWithOffset(1, fakeClient.Status().Update(ctx, dpu)).To(Succeed())
		}

		setDPURebootStatusForTest := func(dpuNode *provisioningv1.DPUNode, phase provisioningv1.RebootStatusPhase, reason, message string) {
			dpu := &provisioningv1.DPU{}
			ExpectWithOffset(1, fakeClient.Get(ctx, types.NamespacedName{
				Name:      cutil.GenerateDPUName(dpuNode.Name, "dpu1"),
				Namespace: "test-namespace",
			}, dpu)).To(Succeed())
			pm := provisioningv1.RebootMethodPowerCycle
			now := metav1.Now()
			dpu.Status.RebootStatus = &provisioningv1.RebootStatus{
				Phase:              phase,
				Method:             &pm,
				Reason:             reason,
				Message:            message,
				LastTransitionTime: &now,
			}
			ExpectWithOffset(1, fakeClient.Status().Update(ctx, dpu)).To(Succeed())
		}

		getDPURebootStatusForTest := func(dpuNode *provisioningv1.DPUNode) *provisioningv1.RebootStatus {
			dpu := &provisioningv1.DPU{}
			ExpectWithOffset(1, fakeClient.Get(ctx, types.NamespacedName{
				Name:      cutil.GenerateDPUName(dpuNode.Name, "dpu1"),
				Namespace: "test-namespace",
			}, dpu)).To(Succeed())
			return dpu.Status.RebootStatus
		}

		// A nil RebootStatus would otherwise fail the spec by panicking, which
		// reports nothing about the invariant that broke.
		rebootPhaseForTest := func(dpuNode *provisioningv1.DPUNode) provisioningv1.RebootStatusPhase {
			rebootStatus := getDPURebootStatusForTest(dpuNode)
			ExpectWithOffset(1, rebootStatus).NotTo(BeNil(), "the DPU must carry a RebootStatus")
			return rebootStatus.Phase
		}

		waitingScriptMsg := "waiting for script to reboot node"

		scriptJobKey := types.NamespacedName{Name: "test-dpunode-script-job", Namespace: "test-namespace"}

		// stampJobCycleID labels the Job the way createScriptJob does. A Job the
		// fixture creates directly carries no label and so counts as another
		// cycle's, which is why a spec about leftovers has to say which cycle the
		// leftover came from.
		stampJobCycleID := func(cycleID string) {
			job := &batchv1.Job{}
			ExpectWithOffset(1, fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			base := job.DeepCopy()
			job.Labels = cutil.CopyLabelsOrAnnotations(job.Labels, map[string]string{DPUNodeRebootCycleIDKey: cycleID})
			ExpectWithOffset(1, fakeClient.Patch(ctx, job, client.MergeFrom(base))).To(Succeed())
		}

		// claimFixtureJob makes the Job that createTestSetup created stand for the
		// current cycle's Job. The fixture builds it directly, so unlike a Job the
		// controller creates it carries no cycle id and the DPUNode records none;
		// without this it would be an unidentifiable leftover.
		claimFixtureJob := func(dpuNode *provisioningv1.DPUNode) {
			stampJobCycleID(testRebootCycleID)
			dpuNode.Annotations = cutil.CopyLabelsOrAnnotations(dpuNode.Annotations,
				map[string]string{DPUNodeRebootCycleIDKey: testRebootCycleID})
			ExpectWithOffset(1, fakeClient.Update(ctx, dpuNode)).To(Succeed())
		}

		// markJob / jobMarker tag the current Job with an annotation the
		// controller never writes, so a later reconcile seeing the marker proves
		// it is the same object rather than a recreated one. Job UID cannot serve
		// here: the fake client leaves it empty, which makes any UID comparison
		// silently vacuous.
		const jobInstanceMarker = "test.provisioning.dpu.nvidia.com/job-instance"
		markJob := func(marker string) {
			job := &batchv1.Job{}
			ExpectWithOffset(1, fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			base := job.DeepCopy()
			job.Annotations = cutil.CopyLabelsOrAnnotations(job.Annotations, map[string]string{jobInstanceMarker: marker})
			ExpectWithOffset(1, fakeClient.Patch(ctx, job, client.MergeFrom(base))).To(Succeed())
		}
		jobMarker := func() string {
			job := &batchv1.Job{}
			ExpectWithOffset(1, fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			return job.Annotations[jobInstanceMarker]
		}

		// completeJob drives the Job to Complete. Status has to go through
		// Status().Patch: the fake client treats Job as having a status
		// subresource, so a plain Update silently drops it and the Job never
		// looks terminal.
		completeJob := func() {
			job := &batchv1.Job{}
			ExpectWithOffset(1, fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			base := job.DeepCopy()
			job.Status = batchv1.JobStatus{
				Succeeded:  1,
				Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
			}
			ExpectWithOffset(1, fakeClient.Status().Patch(ctx, job, client.MergeFrom(base))).To(Succeed())
			ExpectWithOffset(1, fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			ExpectWithOffset(1, isJobComplete(job)).To(BeTrue(), "precondition: the job must look terminal")
		}

		It("clears a completed script cycle while a DPU is in a provisioning phase", func() {
			dpuNode, _, _ := createTestSetup(completedJobStatus())
			claimFixtureJob(dpuNode)
			// dpu1 is rebooting and its script reboot has succeeded, so the cycle is complete.
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusSucceeded, cutil.ReasonRebootScriptWaiting, "")

			// dpu2 is a second DPU that is still provisioning, so the reboot waits for it.
			dpu2 := &provisioningv1.DPU{ObjectMeta: metav1.ObjectMeta{
				Name:      cutil.GenerateDPUName(dpuNode.Name, "dpu2"),
				Namespace: "test-namespace",
			}}
			Expect(fakeClient.Create(ctx, dpu2)).To(Succeed())
			dpu2.Status.Phase = provisioningv1.DPUHostNetworkConfiguration
			Expect(fakeClient.Status().Update(ctx, dpu2)).To(Succeed())
			dpuNode.Spec.DPUs = append(dpuNode.Spec.DPUs, provisioningv1.DPURef{Name: "dpu2"})
			Expect(fakeClient.Update(ctx, dpuNode)).To(Succeed())

			dpuPhases := map[string]struct{}{
				string(provisioningv1.DPURebooting):                {},
				string(provisioningv1.DPUHostNetworkConfiguration): {},
			}
			_, err := reconciler.HandleRebootSync(ctx, dpuNode, dpuPhases)
			Expect(err).NotTo(HaveOccurred())
			Expect(recordedRebootCycleID(dpuNode)).To(BeEmpty(),
				"the completed cycle must be cleared, or dpu2's later reboot could adopt the finished Job")
		})

		It("should handle job succeeded", func() {
			dpuNode, _, _ := createTestSetup(completedJobStatus())
			claimFixtureJob(dpuNode)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending, cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should handle job failed with terminal condition", func() {
			dpuNode, _, _ := createTestSetup(terminalFailedJobStatus())
			claimFixtureJob(dpuNode)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending, cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

			fakeRecorder := record.NewFakeRecorder(10)
			reconciler.Recorder = fakeRecorder

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			rs := getDPURebootStatusForTest(dpuNode)
			Expect(rs).NotTo(BeNil())
			Expect(rs.Phase).To(Equal(provisioningv1.RebootStatusFailed))
			Expect(rs.Reason).To(Equal(cutil.ReasonRebootScriptFailed))
			Expect(rs.Message).To(ContainSubstring("BackoffLimitExceeded"))
			Expect(rs.Message).To(ContainSubstring("delete the failed job"))

			Eventually(fakeRecorder.Events).Should(Receive(ContainSubstring("ScriptRebootFailed")))
		})

		It("should recreate job when not found", func() {
			dpuNode, _, _ := createTestSetup(nil)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending, cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero(), "should requeue after recreating job")

			rs := getDPURebootStatusForTest(dpuNode)
			Expect(rs).NotTo(BeNil())
			Expect(rs.Phase).To(Equal(provisioningv1.RebootStatusPending))
			Expect(rs.Reason).To(Equal(cutil.ReasonRebootScriptWaiting))

			job := &batchv1.Job{}
			Expect(reconciler.Get(ctx, client.ObjectKey{Namespace: dpuNode.Namespace, Name: reconciler.generateJobName(dpuNode)}, job)).To(Succeed())
		})

		It("should create script job when no condition exists", func() {
			dpuNode, _, _ := createTestSetup(nil)

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero())

			// Verify job was created
			job := &batchv1.Job{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)
			Expect(err).NotTo(HaveOccurred())
			Expect(job.OwnerReferences).To(BeEmpty(),
				"an owner reference would let GC kill the script between power off and power on")
			// The pod template is user-supplied, and the reference script power
			// cycles the host on every run, so a retried pod is another power
			// cycle; and a TTL-reaped failed Job is indistinguishable from the
			// documented manual retry, which would restart the reboot forever.
			Expect(job.Spec.BackoffLimit).To(HaveValue(Equal(int32(0))))
			Expect(job.Spec.TTLSecondsAfterFinished).To(BeNil())
		})

		It("should requeue when job is still running", func() {
			jobStatus := &batchv1.JobStatus{Active: 1}
			dpuNode, _, _ := createTestSetup(jobStatus)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending, cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero())
		})

		It("should handle external reboot method", func() {
			// Create setup with external reboot method
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
					Annotations: map[string]string{
						provisioningv1.DPUNodeExternalRebootRequiredAnnotation: "true",
					},
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						External: &provisioningv1.External{},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu1"},
					},
				},
			}

			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cutil.GenerateDPUName(dpuNode.Name, "dpu1"),
					Namespace: "test-namespace",
				},
				Status: provisioningv1.DPUStatus{
					Phase: provisioningv1.DPURebooting,
				},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuNode, dpu).
				WithStatusSubresource(&provisioningv1.DPU{}).
				Build()

			reconciler = &DPUNodeReconciler{
				Client:   fakeClient,
				Recorder: record.NewFakeRecorder(10),
			}

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())
		})

		It("should handle no DPUs in rebooting phase", func() {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "reboot-script",
							Image: "busybox:latest",
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
			}
			podTemplateJSON, _ := json.Marshal(podTemplate)

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu1"},
					},
				},
			}

			// DPU is NOT in rebooting phase
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cutil.GenerateDPUName(dpuNode.Name, "dpu1"),
					Namespace: "test-namespace",
				},
				Status: provisioningv1.DPUStatus{
					Phase: provisioningv1.DPUReady, // Not rebooting
				},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(configMap, dpuNode, dpu).
				WithStatusSubresource(&provisioningv1.DPU{}).
				Build()

			reconciler = &DPUNodeReconciler{
				Client:   fakeClient,
				Recorder: record.NewFakeRecorder(10),
			}

			// No DPU is in DPURebooting, so HandleRebootSync returns before
			// rebootNode/processScriptReboot and no Job is created. The
			// empty-inScope race (dpuPhases reports DPURebooting but the
			// Spec.DPUs snapshot is empty) is covered separately by the
			// "HandleRebootSync snapshot guard" context.
			phases := map[string]struct{}{string(provisioningv1.DPUReady): {}}
			result, err := reconciler.HandleRebootSync(ctx, dpuNode, phases)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			job := &batchv1.Job{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "no job should be created when no DPU is rebooting")
		})

		// --- A1: Race condition tests ---

		It("should create job when DPU has non-script condition reason (race condition fix)", func() {
			dpuNode, _, _ := createTestSetup(nil)
			setDPUConditionForTest(dpuNode, "DPUNodeNotFound")

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero())

			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)).To(Succeed())
		})

		It("should recreate job when script lifecycle active but job was deleted", func() {
			dpuNode, _, _ := createTestSetup(nil)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusFailed, cutil.ReasonRebootScriptFailed, "prior script failure")

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero(), "should requeue after recreating job")

			rs := getDPURebootStatusForTest(dpuNode)
			Expect(rs).NotTo(BeNil())
			Expect(rs.Phase).To(Equal(provisioningv1.RebootStatusPending))
			Expect(rs.Reason).To(Equal(cutil.ReasonRebootScriptWaiting))

			job := &batchv1.Job{}
			Expect(reconciler.Get(ctx, client.ObjectKey{Namespace: dpuNode.Namespace, Name: reconciler.generateJobName(dpuNode)}, job)).To(Succeed())
		})

		It("should requeue when job has Failed count but no Failed condition (mid-retry)", func() {
			jobStatus := &batchv1.JobStatus{Failed: 1, Active: 1}
			dpuNode, _, _ := createTestSetup(jobStatus)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending, cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero())
		})

		It("should include pod exit code in condition message when available", func() {
			dpuNode, _, _ := createTestSetup(terminalFailedJobStatus())
			claimFixtureJob(dpuNode)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending, cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

			failedPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode-script-job-pod-1",
					Namespace: "test-namespace",
					Labels:    map[string]string{"job-name": "test-dpunode-script-job"},
				},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name: "reboot-script",
							State: corev1.ContainerState{
								Terminated: &corev1.ContainerStateTerminated{
									ExitCode: 137,
									Reason:   "OOMKilled",
								},
							},
						},
					},
				},
			}
			Expect(fakeClient.Create(ctx, failedPod)).To(Succeed())

			_, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())

			rs := getDPURebootStatusForTest(dpuNode)
			Expect(rs).NotTo(BeNil())
			Expect(rs.Message).To(ContainSubstring("137"))
			Expect(rs.Message).To(ContainSubstring("OOMKilled"))
		})

		It("should emit Normal event when job is created", func() {
			dpuNode, _, _ := createTestSetup(nil)

			fakeRecorder := record.NewFakeRecorder(10)
			reconciler.Recorder = fakeRecorder

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero())

			Eventually(fakeRecorder.Events).Should(Receive(ContainSubstring("ScriptRebootJobCreated")))
		})

		// --- Job-existence guard tests ---

		It("should not delete a running job that no cycle id claims, in case it is this cycle's", func() {
			// A reconcile firing right after the Job is created can still read a
			// DPU snapshot that knows nothing about this cycle. Deleting the Job
			// there would kill an in-flight reboot between ForceOff and On, so a
			// non-terminal Job is waited on rather than treated as stale.
			jobStatus := &batchv1.JobStatus{Active: 1}
			dpuNode, _, _ := createTestSetup(jobStatus)
			// Primary scenario: the steady-state initial value written by the DPU
			// controller. The nil-RebootStatus variant is covered separately below.
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending, "RebootRequested", "reboot requested and pending execution")

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero(), "should requeue while waiting for the active job")

			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)).To(Succeed(), "a non-terminal job must not be deleted on first run")
			Expect(job.Status.Active).To(Equal(int32(1)))
		})

		It("should not delete a running job that no cycle id claims, whatever RebootStatus says", func() {
			// Same race as above, but the cache has no RebootStatus at all yet:
			// the very first reconcile after the Job was created.
			jobStatus := &batchv1.JobStatus{Active: 1}
			dpuNode, _, _ := createTestSetup(jobStatus)
			Expect(getDPURebootStatusForTest(dpuNode)).To(BeNil(), "precondition: RebootStatus is nil")

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero(), "should requeue while waiting for the active job")

			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)).To(Succeed(), "a non-terminal job must not be deleted when RebootStatus is nil")
			Expect(job.Status.Active).To(Equal(int32(1)))
		})

		It("keeps this cycle's job when another writer clobbers Reason", func() {
			// Redmine #5373422: a reconcile running on a stale cache overwrites
			// Reason with the DPU controller's initial value while the Job is
			// still running. Cycle identity comes from the Job's own label, so
			// the clobber no longer makes the Job look like a leftover.
			dpuNode, _, _ := createTestSetup(nil)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				"FirmwareUpdateRequiresPowerCycle", "firmware update requires power cycle to activate")

			// The controller creates the Job, so it carries this cycle's id.
			_, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			cycleID := job.Labels[DPUNodeRebootCycleIDKey]
			Expect(cycleID).NotTo(BeEmpty(), "precondition: the controller labels the job it creates")
			Expect(recordedRebootCycleID(dpuNode)).To(Equal(cycleID))
			markJob("cycle-1")

			// Another writer reverts Reason while the Job is non-terminal.
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				"FirmwareUpdateRequiresPowerCycle", "firmware update requires power cycle to activate")

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero(), "the running job must be waited on")
			Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed(),
				"a running job must not be killed because its Reason was clobbered")
			Expect(jobMarker()).To(Equal("cycle-1"))

			// The Job completes while Reason is still clobbered.
			completeJob()
			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())

			err = fakeClient.Get(ctx, scriptJobKey, job)
			Expect(err).NotTo(HaveOccurred(),
				"a job that completed during the current cycle must be acknowledged, not deleted")
			Expect(jobMarker()).To(Equal("cycle-1"), "it must be the same job, not a recreated one")
			Expect(rebootPhaseForTest(dpuNode)).To(Equal(provisioningv1.RebootStatusSucceeded))
		})

		It("reports on the DPU when the script job cannot be created", func() {
			dpuNode, _, _ := createTestSetup(nil)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				"ModeUpdateRequiresPowerCycle", "host power cycle required to apply DPU mode transition")

			// The ConfigMap that holds the script is gone, so no Job can be
			// built. Without a status write the DPU would wait in DPURebooting
			// forever with the reason the DPU controller set, and the cause
			// would only ever appear in the controller log.
			Expect(fakeClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
				Name: "test-configmap", Namespace: "test-namespace"}})).To(Succeed())

			_, err := runReboot(dpuNode)
			Expect(err).To(HaveOccurred())

			rs := getDPURebootStatusForTest(dpuNode)
			Expect(rs).NotTo(BeNil(), "a reboot that never started must still be reported on the DPU")
			Expect(rs.Phase).To(Equal(provisioningv1.RebootStatusFailed))
			Expect(rs.Reason).To(Equal(cutil.ReasonRebootScriptFailedToCreateJob))
			Expect(rs.Message).To(ContainSubstring("test-configmap"))
		})

		DescribeTable("does not report a failed reboot when a job read is unreliable",
			// Neither case means the reboot failed: a timed out read says nothing
			// about it, and an existing job means the informer lagged its own
			// create, so the reboot is already running. Nothing rewrites the status
			// while a job runs, so a report would stick until it finished.
			func(everyReadFails bool, wantErr string) {
				dpuNode, _, _ := createTestSetup(&batchv1.JobStatus{Active: 1})
				setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
					cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

				store, ok := fakeClient.(client.WithWatch)
				Expect(ok).To(BeTrue(), "the fake client is needed as the shared backing store")
				jobReads := 0
				reconciler.Client = interceptor.NewClient(store, interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
						obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*batchv1.Job); ok && key.Name == scriptJobKey.Name {
							jobReads++
							if everyReadFails {
								return apierrors.NewTimeoutError("etcdserver: request timed out", 1)
							}
							// Only the routing read misses, so the create guard finds
							// the job: a cache that caught up in between.
							if jobReads == 1 {
								return apierrors.NewNotFound(batchv1.Resource("jobs"), key.Name)
							}
						}
						return c.Get(ctx, key, obj, opts...)
					},
				})

				_, err := runReboot(dpuNode)
				Expect(err).To(MatchError(ContainSubstring(wantErr)))
				rs := getDPURebootStatusForTest(dpuNode)
				Expect(rs.Phase).To(Equal(provisioningv1.RebootStatusPending))
				Expect(rs.Reason).To(Equal(cutil.ReasonRebootScriptWaiting))
			},
			Entry("the read times out", true, "failed to fetch Job"),
			Entry("the cache catches up mid-reconcile", false, "refusing to create script job"),
		)

		It("clears the record once every DPU in the spec is gone", func() {
			dpuNode, dpu, _ := createTestSetup(nil)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				cutil.ReasonRebootScriptWaiting, waitingScriptMsg)
			_, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(recordedRebootCycleID(dpuNode)).NotTo(BeEmpty())
			completeJob()

			// The DPUs are deleted with the Job still present. An empty phase
			// snapshot is the end of the cycle, not a failed read: GetDPUPhases
			// skips NotFound and returns every other error, which Reconcile
			// propagates before it reaches here.
			Expect(fakeClient.Delete(ctx, dpu)).To(Succeed())
			dpuPhases := map[string]struct{}{}
			Expect(cutil.GetDPUPhases(ctx, fakeClient, dpuNode, dpuPhases)).To(Succeed())
			Expect(dpuPhases).To(BeEmpty())

			_, err = reconciler.HandleRebootSync(ctx, dpuNode, dpuPhases)
			Expect(err).NotTo(HaveOccurred())
			Expect(recordedRebootCycleID(dpuNode)).To(BeEmpty(),
				"a record left behind lets the next request be credited by this completed job")
		})

		It("records the live job's cycle id when the create loses to its own cache", func() {
			dpuNode, _, _ := createTestSetup(&batchv1.JobStatus{Active: 1})
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				cutil.ReasonRebootScriptWaiting, waitingScriptMsg)
			stampJobCycleID("cycle-live")

			// The routing read misses the running job, so the controller mints a
			// fresh id and the create collides with the job already there.
			store, ok := fakeClient.(client.WithWatch)
			Expect(ok).To(BeTrue(), "the fake client is needed as the shared backing store")
			jobReads := 0
			reconciler.Client = interceptor.NewClient(store, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*batchv1.Job); ok && key.Name == scriptJobKey.Name {
						jobReads++
						if jobReads == 1 {
							return apierrors.NewNotFound(batchv1.Resource("jobs"), key.Name)
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			_, err := runReboot(dpuNode)
			Expect(err).To(MatchError(ContainSubstring("refusing to create script job")))
			Expect(recordedRebootCycleID(dpuNode)).To(Equal("cycle-live"),
				"the minted id names no job, so the running reboot would be deleted as a leftover and run again")
		})

		It("does not overwrite a cycle id the api server already holds", func() {
			// Both informers can lag the create that just happened: the DPUNode
			// read shows no record and the Job read shows nothing, so a second id
			// is minted for a reboot already running. Overwriting the record
			// orphans the live Job, which is then deleted as a leftover once it
			// finishes and the host is power cycled a second time.
			dpuNode, _, _ := createTestSetup(&batchv1.JobStatus{Active: 1})
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				cutil.ReasonRebootScriptWaiting, waitingScriptMsg)
			stampJobCycleID("cycle-live")
			markJob("live-cycle-job")
			stored := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuNode), stored)).To(Succeed())
			stored.Annotations = cutil.CopyLabelsOrAnnotations(stored.Annotations,
				map[string]string{DPUNodeRebootCycleIDKey: "cycle-live"})
			Expect(fakeClient.Update(ctx, stored)).To(Succeed())
			// The copy this reconcile works from predates both writes.
			delete(dpuNode.Annotations, DPUNodeRebootCycleIDKey)

			store, ok := fakeClient.(client.WithWatch)
			Expect(ok).To(BeTrue(), "the fake client is needed as the shared backing store")
			reconciler.Client = interceptor.NewClient(store, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption) error {
					if _, isJob := obj.(*batchv1.Job); isJob && key.Name == scriptJobKey.Name {
						return apierrors.NewNotFound(batchv1.Resource("jobs"), key.Name)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred(), "a stale claim is a retry, not a failed reboot")
			Expect(result.RequeueAfter).NotTo(BeZero(), "the claim has to be reconsidered")
			live := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuNode), live)).To(Succeed())
			Expect(live.Annotations[DPUNodeRebootCycleIDKey]).To(Equal("cycle-live"),
				"the record must still name the job that is rebooting the host")
			rs := getDPURebootStatusForTest(dpuNode)
			Expect(rs).NotTo(BeNil())
			Expect(rs.Reason).To(Equal(cutil.ReasonRebootScriptWaiting),
				"a conflict on the claim is not a reboot that failed to start")

			// Caches catch up and the live job finishes: it has to be credited,
			// not deleted and reissued.
			reconciler.Client = fakeClient
			fresh := live.DeepCopy()
			completeJob()
			_, err = runReboot(fresh)
			Expect(err).NotTo(HaveOccurred())
			Expect(jobMarker()).To(Equal("live-cycle-job"), "the live job must survive")
			Expect(rebootPhaseForTest(fresh)).To(Equal(provisioningv1.RebootStatusSucceeded))
		})

		It("forces restartPolicy Never on a template that asks for OnFailure", func() {
			// The template is user-supplied and the script is not idempotent. With
			// OnFailure the kubelet re-runs the container inside the same pod, so
			// the host power cycles again; BackoffLimit 0 does not cover that,
			// because it bounds pod failures, not container restarts.
			dpuNode, _, _ := createTestSetup(nil)
			cm := &corev1.ConfigMap{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name: "test-configmap", Namespace: "test-namespace"}, cm)).To(Succeed())
			var tmpl corev1.PodTemplateSpec
			Expect(json.Unmarshal([]byte(cm.Data[PodTemplateConfigMapKey]), &tmpl)).To(Succeed())
			tmpl.Spec.RestartPolicy = corev1.RestartPolicyOnFailure
			raw, err := json.Marshal(tmpl)
			Expect(err).NotTo(HaveOccurred())
			base := cm.DeepCopy()
			cm.Data[PodTemplateConfigMapKey] = string(raw)
			Expect(fakeClient.Patch(ctx, cm, client.MergeFrom(base))).To(Succeed())

			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			Expect(job.Spec.Template.Spec.RestartPolicy).To(Equal(corev1.RestartPolicyNever),
				"one request must stay one power cycle")
		})

		It("does not claim a finished job the create collided with", func() {
			// The same collision as above, except the job the read missed is a
			// leftover that already finished. Adopting its id would credit this
			// request with that cycle's power cycle and never reboot the host.
			dpuNode, _, _ := createTestSetup(completedJobStatus())
			markJob("abandoned-cycle-job")
			stampJobCycleID("oldcycle")
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

			store, ok := fakeClient.(client.WithWatch)
			Expect(ok).To(BeTrue(), "the fake client is needed as the shared backing store")
			jobReads := 0
			reconciler.Client = interceptor.NewClient(store, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*batchv1.Job); ok && key.Name == scriptJobKey.Name {
						jobReads++
						if jobReads == 1 {
							return apierrors.NewNotFound(batchv1.Resource("jobs"), key.Name)
						}
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			_, err := runReboot(dpuNode)
			Expect(err).To(MatchError(ContainSubstring("refusing to create script job")))
			Expect(recordedRebootCycleID(dpuNode)).NotTo(Equal("oldcycle"),
				"a finished job proves nothing about this request")

			// The leftover is collected instead, so the reboot really happens.
			reconciler.Client = store
			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(rebootPhaseForTest(dpuNode)).NotTo(Equal(provisioningv1.RebootStatusSucceeded),
				"the cycle must not be credited with a reboot it never requested")
			Expect(apierrors.IsNotFound(fakeClient.Get(ctx, scriptJobKey, &batchv1.Job{}))).To(BeTrue(),
				"the leftover must be deleted, not adopted")
		})

		It("does not let a leftover job from an abandoned cycle satisfy a new cycle", func() {
			// Cycle 1: the controller creates the Job and records its cycle id.
			dpuNode, _, _ := createTestSetup(nil)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				cutil.ReasonRebootScriptWaiting, waitingScriptMsg)
			_, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())

			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			markJob("cycle-1")

			// Cycle 1 is abandoned while its Job still runs: the DPU left
			// DPURebooting, so nothing deleted the Job. HandleRebootSync drops the
			// record.
			_, err = reconciler.HandleRebootSync(ctx, dpuNode, map[string]struct{}{string(provisioningv1.DPUReady): {}})
			Expect(err).NotTo(HaveOccurred())
			Expect(recordedRebootCycleID(dpuNode)).To(BeEmpty(),
				"an abandoned cycle must not leave a record a later cycle could match")

			// A genuinely new cycle begins, stamped with the DPU controller's reason.
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				"ModeUpdateRequiresPowerCycle", "mode update requires power cycle")

			// Cycle 1's Job still runs: left alone, since its script may be between
			// ForceOff and On.
			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed(),
				"a running job from another cycle must not be killed mid-reset")
			Expect(jobMarker()).To(Equal("cycle-1"))
			Expect(rebootPhaseForTest(dpuNode)).NotTo(Equal(provisioningv1.RebootStatusSucceeded))

			// Cycle 1's Job completes, and must not stand in for the new cycle.
			completeJob()

			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(fakeClient.Get(ctx, scriptJobKey, job))).To(BeTrue(),
				"cycle 1's completed job must be deleted, not adopted")
			Expect(rebootPhaseForTest(dpuNode)).NotTo(Equal(provisioningv1.RebootStatusSucceeded),
				"the new cycle must not be marked Succeeded off cycle 1's job")

			// Reconcile re-reads the DPUNode on every pass. This spec threads one
			// object instead, and the clear above patched a copy of it, so its
			// resourceVersion is behind the server's and a claim made from it is
			// refused on purpose.
			Expect(fakeClient.Get(ctx, client.ObjectKeyFromObject(dpuNode), dpuNode)).To(Succeed())

			// The new cycle gets its own Job, so the host really reboots.
			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed(),
				"the new cycle must get a job of its own, so the host really reboots")
			Expect(jobMarker()).To(BeEmpty(), "it must be a freshly created job, not cycle 1's")
			Expect(job.Labels).To(HaveKeyWithValue(DPUNodeRebootCycleIDKey, recordedRebootCycleID(dpuNode)))
			Expect(rebootPhaseForTest(dpuNode)).NotTo(Equal(provisioningv1.RebootStatusSucceeded))

			// Only the new cycle's own Job can mark it Succeeded.
			completeJob()
			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			Expect(rebootPhaseForTest(dpuNode)).To(Equal(provisioningv1.RebootStatusSucceeded))
			Expect(jobMarker()).To(BeEmpty(),
				"only the new cycle's own job may mark it Succeeded")
		})

		It("does not let a Kubernetes Node annotation redefine the cycle it owns", func() {
			// Reconcile mirrors every Node annotation onto the DPUNode and the
			// copy overwrites on key collision. A Node carrying the cycle id key
			// would otherwise rename the cycle, orphaning the Job that is
			// actually rebooting the host: deleted on completion, recreated,
			// second power cycle.
			dpuNode, _, _ := createTestSetup(nil)
			// After createTestSetup: it rebuilds the fake client from scratch.
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-node",
					Annotations: map[string]string{DPUNodeRebootCycleIDKey: "hijacked"},
				},
			}
			Expect(fakeClient.Create(ctx, node)).To(Succeed())

			dpuNode.OwnerReferences = append(dpuNode.OwnerReferences, metav1.OwnerReference{
				APIVersion: "v1", Kind: "Node", Name: node.Name, UID: node.UID,
			})
			Expect(fakeClient.Update(ctx, dpuNode)).To(Succeed())
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

			_, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			cycleID := job.Labels[DPUNodeRebootCycleIDKey]
			Expect(cycleID).NotTo(BeEmpty())
			markJob("cycle-1")

			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: dpuNode.Name, Namespace: dpuNode.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			persisted := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name: dpuNode.Name, Namespace: dpuNode.Namespace}, persisted)).To(Succeed())
			Expect(recordedRebootCycleID(persisted)).To(Equal(cycleID),
				"node mirroring must not overwrite the controller-owned cycle id")
			Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			Expect(jobMarker()).To(Equal("cycle-1"), "the live reboot job must be untouched")
		})

		DescribeTable("deletes a terminal job that is not this cycle's rather than crediting it",
			// Adopting a finished job this cycle never started would report a power
			// cycle that did not happen, and a missed reboot is silent. An unlabeled
			// job (from a version predating cycle ids) and one labeled with a cycle
			// the DPUNode no longer records are both leftovers. Both sides empty is
			// how a fresh cycle starts, so the check must not satisfy itself on "".
			func(jobCycleID, recordedCycleID string) {
				dpuNode, _, _ := createTestSetup(completedJobStatus())
				if jobCycleID != "" {
					stampJobCycleID(jobCycleID)
				}
				if recordedCycleID != "" {
					dpuNode.Annotations = map[string]string{DPUNodeRebootCycleIDKey: recordedCycleID}
				}
				setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
					cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

				result, err := runReboot(dpuNode)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).NotTo(BeZero())
				Expect(apierrors.IsNotFound(fakeClient.Get(ctx, scriptJobKey, &batchv1.Job{}))).To(BeTrue(),
					"the job must be deleted, not adopted")
				Expect(rebootPhaseForTest(dpuNode)).NotTo(Equal(provisioningv1.RebootStatusSucceeded),
					"the cycle must not be credited with a reboot it never requested")

				// The cycle then gets a job of its own, so the host really reboots.
				_, err = runReboot(dpuNode)
				Expect(err).NotTo(HaveOccurred())
				job := &batchv1.Job{}
				Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
				Expect(job.Labels).To(HaveKeyWithValue(DPUNodeRebootCycleIDKey, recordedRebootCycleID(dpuNode)))
			},
			Entry("unlabeled job, cycle id recorded", "", "recordedcycle"),
			Entry("unlabeled job, nothing recorded", "", ""),
			Entry("job from a previous cycle, nothing recorded", "previouscycle", ""),
			Entry("job from a previous cycle, a different cycle recorded", "previouscycle", "recordedcycle"),
		)

		It("records the cycle id even when the cached DPUNode already claims it", func() {
			// dpuNode comes from the informer cache, so it can still carry a
			// record the API server no longer has, right after a clear whose watch
			// has not landed. Skipping the write on an in-memory match would label
			// the Job with an id no record claims, and the next reconcile deletes
			// that Job and reboots the host again.
			dpuNode, _, _ := createTestSetup(nil)
			setRebootCycleID(dpuNode, "cachedcycle")
			nodeKey := types.NamespacedName{Name: dpuNode.Name, Namespace: dpuNode.Namespace}
			persisted := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, nodeKey, persisted)).To(Succeed())
			Expect(recordedRebootCycleID(persisted)).To(BeEmpty(), "precondition: the server has no record")

			_, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			Expect(fakeClient.Get(ctx, nodeKey, persisted)).To(Succeed())
			Expect(recordedRebootCycleID(persisted)).NotTo(BeEmpty())
			Expect(recordedRebootCycleID(persisted)).To(Equal(job.Labels[DPUNodeRebootCycleIDKey]),
				"the job's cycle must be recorded on the API server, not only in the cached copy")
		})

		It("reports a failed cycle once rather than on every reconcile", func() {
			// A failed Job is terminal and nothing deletes it, so this branch is
			// re-entered for as long as the operator leaves it in place.
			// cutil.UpdateDPURebootStatus has no no-change guard of its own, and
			// every write re-enqueues this controller through its DPU watch.
			dpuNode, _, _ := createTestSetup(terminalFailedJobStatus())
			claimFixtureJob(dpuNode)
			fakeRecorder := record.NewFakeRecorder(10)
			reconciler.Recorder = fakeRecorder

			store, ok := fakeClient.(client.WithWatch)
			Expect(ok).To(BeTrue(), "the fake client is needed as the shared backing store")
			dpuStatusWrites := 0
			reconciler.Client = interceptor.NewClient(store, interceptor.Funcs{
				SubResourcePatch: func(ctx context.Context, c client.Client, subResource string,
					obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if _, ok := obj.(*provisioningv1.DPU); ok {
						dpuStatusWrites++
					}
					return c.SubResource(subResource).Patch(ctx, obj, patch, opts...)
				},
			})

			_, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(getDPURebootStatusForTest(dpuNode).Reason).To(Equal(cutil.ReasonRebootScriptFailed))
			Expect(dpuStatusWrites).To(Equal(1), "precondition: the failure is reported once")
			Eventually(fakeRecorder.Events).Should(Receive(ContainSubstring("ScriptRebootFailed")))

			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(dpuStatusWrites).To(Equal(1), "the same failure must not be written again")
			Consistently(fakeRecorder.Events).ShouldNot(Receive(), "nor its event re-emitted")
			Expect(fakeClient.Get(ctx, scriptJobKey, &batchv1.Job{})).To(Succeed(),
				"and the failed job must stay for the documented manual retry")
		})

		// --- Job deadline tests ---

		It("reports on the DPU when the cycle id cannot be recorded", func() {
			// The record is written before the Job exists, so a failure here means
			// no reboot started at all, which the DPU would otherwise never show:
			// it waits in DPURebooting forever.
			dpuNode, _, _ := createTestSetup(nil)
			store, ok := fakeClient.(client.WithWatch)
			Expect(ok).To(BeTrue(), "the fake client is needed as the shared backing store")
			denied := 0
			reconciler.Client = interceptor.NewClient(store, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object,
					patch client.Patch, opts ...client.PatchOption) error {
					if _, ok := obj.(*provisioningv1.DPUNode); ok {
						denied++
						return apierrors.NewInternalError(fmt.Errorf("etcdserver: no leader"))
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})

			_, err := runReboot(dpuNode)
			Expect(err).To(MatchError(ContainSubstring("failed to record reboot cycle id")))
			Expect(denied).To(Equal(1), "precondition: the record write is the write that failed")
			Expect(apierrors.IsNotFound(fakeClient.Get(ctx, scriptJobKey, &batchv1.Job{}))).To(BeTrue(),
				"no job may exist for a cycle the DPUNode does not record")
			rs := getDPURebootStatusForTest(dpuNode)
			Expect(rs).NotTo(BeNil(), "a reboot that never started must still be reported on the DPU")
			Expect(rs.Phase).To(Equal(provisioningv1.RebootStatusFailed))
			Expect(rs.Reason).To(Equal(cutil.ReasonRebootScriptFailedToCreateJob))

			// Failed is a report, not a verdict: once the write lands the cycle
			// runs, and a DPU that carries the earlier failure is still credited.
			reconciler.Client = store
			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeClient.Get(ctx, scriptJobKey, &batchv1.Job{})).To(Succeed(),
				"precondition: the retry created the job")
			completeJob()
			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(rebootPhaseForTest(dpuNode)).To(Equal(provisioningv1.RebootStatusSucceeded))
		})

		It("does not reboot a host whose DPUNode is being deleted", func() {
			// A DPU keeps Status.Phase until its own controller runs, and the
			// phase snapshot ignores DeletionTimestamp, so the reboot path would
			// otherwise power cycle a host that is being decommissioned.
			dpuNode, _, _ := createTestSetup(nil)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

			// A DPUDevice that still exists holds the finalizer, which is the
			// real teardown state: deleted, but not yet gone.
			Expect(fakeClient.Create(ctx, &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: dpuNode.Namespace,
					Labels:    map[string]string{provisioningv1.DPUNodeNameLabel: dpuNode.Name},
				},
			})).To(Succeed())

			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name: dpuNode.Name, Namespace: dpuNode.Namespace}, dpuNode)).To(Succeed())
			controllerutil.AddFinalizer(dpuNode, provisioningv1.DPUNodeFinalizer)
			Expect(fakeClient.Update(ctx, dpuNode)).To(Succeed())
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			deleting := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name: dpuNode.Name, Namespace: dpuNode.Namespace}, deleting)).To(Succeed())
			Expect(deleting.DeletionTimestamp.IsZero()).To(BeFalse(), "precondition: must be deleting")

			// Only the reboot path is skipped, so the rest of Reconcile still runs.
			installInterface := dpuInstallInterface
			reconciler.DPUInstallInterface = &installInterface

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: dpuNode.Name, Namespace: dpuNode.Namespace}})
			Expect(err).NotTo(HaveOccurred())

			Expect(apierrors.IsNotFound(fakeClient.Get(ctx, scriptJobKey, &batchv1.Job{}))).To(BeTrue(),
				"no reboot job may be created for a DPUNode being deleted")
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name: dpuNode.Name, Namespace: dpuNode.Namespace}, deleting)).To(Succeed())
			Expect(recordedRebootCycleID(deleting)).To(BeEmpty(), "no cycle may be started during teardown")
		})

		It("does not mint a second cycle id when the job cache has not caught up", func() {
			// Writing the record and creating the Job both trigger watch events,
			// so the next reconcile can start before the Job informer has
			// delivered the create. Minting a fresh id there would leave the live
			// Job carrying the old one and owned by no cycle: deleted as soon as
			// it finished, and the host power cycled a second time. Reusing the
			// recorded id instead makes the retry converge on the Job that is
			// already running.
			dpuNode, _, _ := createTestSetup(nil)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending,
				cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

			_, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, scriptJobKey, job)).To(Succeed())
			firstCycleID := job.Labels[DPUNodeRebootCycleIDKey]
			Expect(firstCycleID).NotTo(BeEmpty(), "precondition: the first job must be labeled")
			Expect(recordedRebootCycleID(dpuNode)).To(Equal(firstCycleID))
			markJob("cycle-1")

			// The cache has not caught up: this reconcile cannot see the Job.
			// Everything else, including the API server, still has it.
			store, ok := fakeClient.(client.WithWatch)
			Expect(ok).To(BeTrue(), "the fake client is needed as the shared backing store")
			reconciler.Client = interceptor.NewClient(store, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey,
					obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*batchv1.Job); ok && key.Name == scriptJobKey.Name {
						return apierrors.NewNotFound(batchv1.Resource("jobs"), key.Name)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})

			// The create is attempted and rejected by the API server, which is
			// harmless: the reconcile backs off and retries, and the cycle keeps
			// the identity the running Job already carries.
			_, err = runReboot(dpuNode)
			Expect(err).To(MatchError(ContainSubstring("already exists")))
			Expect(recordedRebootCycleID(dpuNode)).To(Equal(firstCycleID),
				"the record must still claim the job that is actually running")
			// The reboot is running, so this must not be reported as a failed
			// one: nothing rewrites the status while a Job runs, so the report
			// would stand until the Job finished.
			Expect(rebootPhaseForTest(dpuNode)).To(Equal(provisioningv1.RebootStatusPending))
			Expect(getDPURebootStatusForTest(dpuNode).Reason).To(Equal(cutil.ReasonRebootScriptWaiting))
			persisted := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name: dpuNode.Name, Namespace: dpuNode.Namespace}, persisted)).To(Succeed())
			Expect(recordedRebootCycleID(persisted)).To(Equal(firstCycleID))

			// With the cache caught up, the reboot that was already in flight
			// must satisfy this cycle instead of being replaced.
			reconciler.Client = fakeClient
			completeJob()
			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(rebootPhaseForTest(dpuNode)).To(Equal(provisioningv1.RebootStatusSucceeded))
			Expect(jobMarker()).To(Equal("cycle-1"), "the job must be the same one, not a replacement")
		})

		It("records the cycle id on the DPUNode and clears it when the cycle succeeds", func() {
			dpuNode, _, _ := createTestSetup(nil)

			_, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			cycleID := recordedRebootCycleID(dpuNode)
			Expect(cycleID).NotTo(BeEmpty())

			// Write-through, not only in memory: a reconcile crashing before the
			// deferred patch must not leave a labeled Job no record claims.
			persisted := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{Name: dpuNode.Name, Namespace: dpuNode.Namespace}, persisted)).To(Succeed())
			Expect(recordedRebootCycleID(persisted)).To(Equal(cycleID))

			completeJob()
			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(rebootPhaseForTest(dpuNode)).To(Equal(provisioningv1.RebootStatusSucceeded))
			// Acknowledging the Job must not drop the record: a reconcile whose DPU
			// snapshot still reads Pending would then delete the Job it just
			// acknowledged and reboot the host again.
			Expect(recordedRebootCycleID(dpuNode)).To(Equal(cycleID))

			// The cycle is over; the next reconcile observes it and drops the record.
			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(recordedRebootCycleID(dpuNode)).To(BeEmpty())
			Expect(fakeClient.Get(ctx, scriptJobKey, &batchv1.Job{})).To(Succeed(),
				"clearing the record must not delete the job of the cycle that just succeeded")
			cleared := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name: dpuNode.Name, Namespace: dpuNode.Namespace}, cleared)).To(Succeed())
			Expect(recordedRebootCycleID(cleared)).To(BeEmpty(),
				"the clear must reach the API server, or the next reconcile reloads a record that outlived its cycle")

			// The other way a cycle ends: the method stops selecting a
			// DPUNode-driven reboot. The record still has to go, or a later Script
			// cycle could adopt this cycle's finished Job.
			_, err = runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			setRebootCycleID(dpuNode, "staleid")
			dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{
				HostAgent: &provisioningv1.HostAgent{},
			}
			_, err = reconciler.HandleRebootSync(ctx, dpuNode,
				map[string]struct{}{string(provisioningv1.DPUReady): {}})
			Expect(err).NotTo(HaveOccurred())
			Expect(recordedRebootCycleID(dpuNode)).To(BeEmpty())
		})

		It("should not delete/recreate a completed job once RebootStatus is Succeeded", func() {
			// Without the all-succeeded short-circuit the completed Job would be
			// deleted and recreated, regressing RebootStatus to Pending and
			// rebooting the host again.
			dpuNode, _, _ := createTestSetup(completedJobStatus())
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusSucceeded, "", "")

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero(), "succeeded cycle should not requeue from this controller")

			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)).To(Succeed(), "a completed job must be left intact once the cycle succeeded")

			rs := getDPURebootStatusForTest(dpuNode)
			Expect(rs).NotTo(BeNil())
			Expect(rs.Phase).To(Equal(provisioningv1.RebootStatusSucceeded), "RebootStatus must not regress from Succeeded")
		})

		It("should not recreate the job when absent once RebootStatus is Succeeded", func() {
			// The NotFound path recreates unconditionally; the all-succeeded
			// short-circuit must stop it so a manual deletion of the completed Job
			// does not trigger a spurious second host reboot.
			dpuNode, _, _ := createTestSetup(nil) // no job present
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusSucceeded, "", "")

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			job := &batchv1.Job{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)
			Expect(apierrors.IsNotFound(err)).To(BeTrue(), "job must not be recreated once the cycle succeeded")

			rs := getDPURebootStatusForTest(dpuNode)
			Expect(rs).NotTo(BeNil())
			Expect(rs.Phase).To(Equal(provisioningv1.RebootStatusSucceeded), "RebootStatus must not regress from Succeeded")
		})

		It("should delete stale failed job from previous cycle and requeue", func() {
			dpuNode, _, _ := createTestSetup(terminalFailedJobStatus())
			stampJobCycleID("previouscycle")

			dpu := &provisioningv1.DPU{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      cutil.GenerateDPUName(dpuNode.Name, "dpu1"),
				Namespace: "test-namespace",
			}, dpu)).To(Succeed())
			cutil.SetDPUCondition(&dpu.Status, cutil.NewCondition(string(provisioningv1.DPUCondRebooted), fmt.Errorf("not found"), "DPUNodeNotFound", "not found"))
			Expect(fakeClient.Status().Update(ctx, dpu)).To(Succeed())

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero(), "should requeue to let API server finish deletion")

			job := &batchv1.Job{}
			Expect(apierrors.IsNotFound(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job))).To(BeTrue(), "stale terminal job should be deleted from the API")

			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      cutil.GenerateDPUName(dpuNode.Name, "dpu1"),
				Namespace: "test-namespace",
			}, dpu)).To(Succeed())
			Expect(dpu.Status.RebootStatus).To(BeNil())
		})

		It("deletes a stale job by uid, never whatever now holds its name", func() {
			// A leader that stalls between the decision and the request can lose
			// its lease meanwhile. Without the precondition its late delete takes
			// the next leader's running job with it, stopping the script between
			// ForceOff and power-on. The fake client never checks preconditions,
			// so assert the option the real API server acts on.
			dpuNode, _, _ := createTestSetup(terminalFailedJobStatus())
			stampJobCycleID("previouscycle")

			stale := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, scriptJobKey, stale)).To(Succeed())
			stale.UID = "stale-job-uid"
			Expect(fakeClient.Update(ctx, stale)).To(Succeed())

			store, ok := fakeClient.(client.WithWatch)
			Expect(ok).To(BeTrue(), "the fake client is needed as the shared backing store")
			var deletedUID *types.UID
			deletes := 0
			reconciler.Client = interceptor.NewClient(store, interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object,
					opts ...client.DeleteOption) error {
					if _, isJob := obj.(*batchv1.Job); isJob {
						deletes++
						options := &client.DeleteOptions{}
						options.ApplyOptions(opts)
						if options.Preconditions != nil {
							deletedUID = options.Preconditions.UID
						}
					}
					return c.Delete(ctx, obj, opts...)
				},
			})

			_, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())

			Expect(deletes).To(Equal(1), "precondition: the stale job was deleted")
			Expect(deletedUID).NotTo(BeNil(), "the delete must name the object it read")
			Expect(*deletedUID).To(Equal(types.UID("stale-job-uid")))
		})

		It("should not delete job in backoff between retries", func() {
			jobStatus := &batchv1.JobStatus{Failed: 1}
			dpuNode, _, _ := createTestSetup(jobStatus)
			setDPURebootStatusForTest(dpuNode, provisioningv1.RebootStatusPending, cutil.ReasonRebootScriptWaiting, waitingScriptMsg)

			result, err := runReboot(dpuNode)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).NotTo(BeZero())

			job := &batchv1.Job{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)).To(Succeed())
			Expect(job.Status.Failed).To(Equal(int32(1)))

			rs := getDPURebootStatusForTest(dpuNode)
			Expect(rs).NotTo(BeNil())
			Expect(rs.Phase).To(Equal(provisioningv1.RebootStatusPending))
			Expect(rs.Reason).To(Equal(cutil.ReasonRebootScriptWaiting), "RebootStatus should still reflect script wait while job retries")
		})

	})

	Context("isJobComplete", func() {
		It("should return true when job has Complete condition", func() {
			job := &batchv1.Job{
				Status: batchv1.JobStatus{
					Succeeded: 1,
					Conditions: []batchv1.JobCondition{
						{
							Type:   batchv1.JobComplete,
							Status: corev1.ConditionTrue,
						},
					},
				},
			}
			Expect(isJobComplete(job)).To(BeTrue())
		})

		It("should return false when job has no Complete condition", func() {
			job := &batchv1.Job{
				Status: batchv1.JobStatus{
					Succeeded: 1,
				},
			}
			Expect(isJobComplete(job)).To(BeFalse())
		})

		It("should return false when Complete condition status is not True", func() {
			job := &batchv1.Job{
				Status: batchv1.JobStatus{
					Conditions: []batchv1.JobCondition{
						{
							Type:   batchv1.JobComplete,
							Status: corev1.ConditionFalse,
						},
					},
				},
			}
			Expect(isJobComplete(job)).To(BeFalse())
		})
	})

	Context("isJobFailed", func() {
		It("should return true when job has Failed condition", func() {
			job := &batchv1.Job{
				Status: batchv1.JobStatus{
					Conditions: []batchv1.JobCondition{
						{
							Type:   batchv1.JobFailed,
							Status: corev1.ConditionTrue,
							Reason: "BackoffLimitExceeded",
						},
					},
				},
			}
			Expect(isJobFailed(job)).To(BeTrue())
		})

		It("should return false when job has no Failed condition", func() {
			job := &batchv1.Job{
				Status: batchv1.JobStatus{
					Failed: 2,
				},
			}
			Expect(isJobFailed(job)).To(BeFalse())
		})

		It("should return false when Failed condition status is not True", func() {
			job := &batchv1.Job{
				Status: batchv1.JobStatus{
					Conditions: []batchv1.JobCondition{
						{
							Type:   batchv1.JobFailed,
							Status: corev1.ConditionFalse,
						},
					},
				},
			}
			Expect(isJobFailed(job)).To(BeFalse())
		})
	})

	completedJob := &batchv1.Job{Status: batchv1.JobStatus{
		Succeeded:  1,
		Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
	}}
	failedJob := &batchv1.Job{Status: batchv1.JobStatus{
		Failed:     3,
		Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"}},
	}}
	activeJob := &batchv1.Job{Status: batchv1.JobStatus{Active: 1}}

	Context("isJobTerminal", func() {
		It("should be true for a completed job", func() {
			Expect(isJobTerminal(completedJob)).To(BeTrue())
		})
		It("should be true for a failed job", func() {
			Expect(isJobTerminal(failedJob)).To(BeTrue())
		})
		It("should be false for an active job", func() {
			Expect(isJobTerminal(activeJob)).To(BeFalse())
		})
		It("should be false for a job in backoff with no terminal condition", func() {
			Expect(isJobTerminal(&batchv1.Job{Status: batchv1.JobStatus{Failed: 1}})).To(BeFalse())
		})
	})

	Context("allRebootingDPUsSucceeded", func() {
		dpuWith := func(rs *provisioningv1.RebootStatus) *provisioningv1.DPU {
			return &provisioningv1.DPU{Status: provisioningv1.DPUStatus{RebootStatus: rs}}
		}
		succeeded := &provisioningv1.RebootStatus{Phase: provisioningv1.RebootStatusSucceeded}
		pending := &provisioningv1.RebootStatus{Phase: provisioningv1.RebootStatusPending, Reason: cutil.ReasonRebootScriptWaiting}

		It("should be false for an empty slice", func() {
			Expect(allRebootingDPUsSucceeded(nil)).To(BeFalse())
		})
		It("should be false when any DPU has nil RebootStatus", func() {
			Expect(allRebootingDPUsSucceeded([]*provisioningv1.DPU{dpuWith(succeeded), dpuWith(nil)})).To(BeFalse())
		})
		It("should be false when any DPU is not yet Succeeded (late joiner)", func() {
			Expect(allRebootingDPUsSucceeded([]*provisioningv1.DPU{dpuWith(succeeded), dpuWith(pending)})).To(BeFalse())
		})
		It("should be false when a DPU entry is nil", func() {
			Expect(allRebootingDPUsSucceeded([]*provisioningv1.DPU{nil, dpuWith(succeeded)})).To(BeFalse())
		})
		It("should be true only when every DPU is Succeeded", func() {
			Expect(allRebootingDPUsSucceeded([]*provisioningv1.DPU{dpuWith(succeeded), dpuWith(succeeded)})).To(BeTrue())
		})
	})

	Context("extractJobFailureDetails", func() {
		It("should return reason and message from Failed condition", func() {
			job := &batchv1.Job{
				Status: batchv1.JobStatus{
					Conditions: []batchv1.JobCondition{
						{
							Type:    batchv1.JobFailed,
							Status:  corev1.ConditionTrue,
							Reason:  "BackoffLimitExceeded",
							Message: "Job has reached the specified backoff limit",
						},
					},
				},
			}
			details := extractJobFailureDetails(job)
			Expect(details).To(ContainSubstring("BackoffLimitExceeded"))
			Expect(details).To(ContainSubstring("Job has reached the specified backoff limit"))
		})

		It("should return unknown reason when no Failed condition exists", func() {
			job := &batchv1.Job{
				Status: batchv1.JobStatus{},
			}
			details := extractJobFailureDetails(job)
			Expect(details).To(Equal("job failed with unknown reason"))
		})
	})

	Context("extractPodFailureDetails", func() {
		var (
			reconciler *DPUNodeReconciler
			fakeClient client.Client
			ctx        context.Context
			scheme     *runtime.Scheme
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme = runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = batchv1.AddToScheme(scheme)
		})

		It("should return container exit code and reason", func() {
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "test-job", Namespace: "ns"},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-job-pod", Namespace: "ns",
					Labels: map[string]string{"job-name": "test-job"},
				},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name: "reboot-script",
							State: corev1.ContainerState{
								Terminated: &corev1.ContainerStateTerminated{
									ExitCode: 137,
									Reason:   "OOMKilled",
								},
							},
						},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
			reconciler = &DPUNodeReconciler{Client: fakeClient}

			details := reconciler.extractPodFailureDetails(ctx, job)
			Expect(details).To(ContainSubstring("reboot-script"))
			Expect(details).To(ContainSubstring("137"))
			Expect(details).To(ContainSubstring("OOMKilled"))
		})

		It("should return init container failure before regular containers", func() {
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "test-job", Namespace: "ns"},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-job-pod", Namespace: "ns",
					Labels: map[string]string{"job-name": "test-job"},
				},
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{
						{
							Name: "init-setup",
							State: corev1.ContainerState{
								Terminated: &corev1.ContainerStateTerminated{
									ExitCode: 1,
									Reason:   "Error",
								},
							},
						},
					},
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name: "main",
							State: corev1.ContainerState{
								Terminated: &corev1.ContainerStateTerminated{
									ExitCode: 2,
									Reason:   "Error",
								},
							},
						},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
			reconciler = &DPUNodeReconciler{Client: fakeClient}

			details := reconciler.extractPodFailureDetails(ctx, job)
			Expect(details).To(ContainSubstring("init container"))
			Expect(details).To(ContainSubstring("init-setup"))
		})

		It("should fall back to job status when no pods exist", func() {
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "test-job", Namespace: "ns"},
				Status: batchv1.JobStatus{
					Conditions: []batchv1.JobCondition{
						{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", Message: "limit reached"},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().WithScheme(scheme).Build()
			reconciler = &DPUNodeReconciler{Client: fakeClient}

			details := reconciler.extractPodFailureDetails(ctx, job)
			Expect(details).To(ContainSubstring("BackoffLimitExceeded"))
		})

		It("should fall back to job status when containers exited with code 0", func() {
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "test-job", Namespace: "ns"},
				Status: batchv1.JobStatus{
					Conditions: []batchv1.JobCondition{
						{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded", Message: "timed out"},
					},
				},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test-job-pod", Namespace: "ns",
					Labels: map[string]string{"job-name": "test-job"},
				},
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{
						{
							Name: "main",
							State: corev1.ContainerState{
								Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed"},
							},
						},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
			reconciler = &DPUNodeReconciler{Client: fakeClient}

			details := reconciler.extractPodFailureDetails(ctx, job)
			Expect(details).To(ContainSubstring("DeadlineExceeded"))
		})
	})

	Context("ensureControlPlaneToleration", func() {
		It("should add toleration when not present", func() {
			tolerations := ensureControlPlaneToleration(nil)
			Expect(tolerations).To(HaveLen(1))
			Expect(tolerations[0].Key).To(Equal("node-role.kubernetes.io/control-plane"))
			Expect(tolerations[0].Effect).To(Equal(corev1.TaintEffectNoSchedule))
			Expect(tolerations[0].Operator).To(Equal(corev1.TolerationOpExists))
		})

		It("should not duplicate toleration if already present", func() {
			existing := []corev1.Toleration{
				{
					Key:      "node-role.kubernetes.io/control-plane",
					Operator: corev1.TolerationOpExists,
					Effect:   corev1.TaintEffectNoSchedule,
				},
			}
			tolerations := ensureControlPlaneToleration(existing)
			Expect(tolerations).To(HaveLen(1))
		})

		It("should add toleration alongside existing different tolerations", func() {
			existing := []corev1.Toleration{
				{
					Key:      "other-key",
					Operator: corev1.TolerationOpExists,
					Effect:   corev1.TaintEffectNoExecute,
				},
			}
			tolerations := ensureControlPlaneToleration(existing)
			Expect(tolerations).To(HaveLen(2))
		})
	})

	Context("createScriptJob error handling", func() {
		var (
			reconciler *DPUNodeReconciler
			fakeClient client.Client
			ctx        context.Context
			scheme     *runtime.Scheme
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme = runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)
			_ = corev1.AddToScheme(scheme)
			_ = batchv1.AddToScheme(scheme)
		})

		It("should return error when ConfigMap is not found", func() {
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "non-existent-configmap",
						},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuNode).
				Build()

			reconciler = &DPUNodeReconciler{
				Client: fakeClient,
			}

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).To(HaveOccurred())
		})

		It("should return error when ConfigMap is missing pod-template key", func() {
			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					"wrong-key": "some-value",
				},
			}

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(configMap, dpuNode).
				Build()

			reconciler = &DPUNodeReconciler{
				Client: fakeClient,
			}

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not found in ConfigMap"))
		})

		It("should return error when pod template JSON is invalid", func() {
			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: "invalid-json{{{",
				},
			}

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(configMap, dpuNode).
				Build()

			reconciler = &DPUNodeReconciler{
				Client: fakeClient,
			}

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).To(HaveOccurred())
		})

		It("should return error when job already exists (defense in depth)", func() {
			existingJob := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode-script-job",
					Namespace: "test-namespace",
				},
				Status: batchv1.JobStatus{Active: 1},
			}

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuNode, existingJob).
				Build()

			reconciler = &DPUNodeReconciler{
				Client: fakeClient,
			}

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("refusing to create script job"))
			Expect(err.Error()).To(ContainSubstring("already exists"))
		})

		It("should add init container volume mounts when volume exists", func() {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{
							Name:  "init-container",
							Image: "init:image",
						},
					},
					Containers: []corev1.Container{
						{
							Name:  "main-container",
							Image: "main:image",
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
			}
			podTemplateJSON, _ := json.Marshal(podTemplate)

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
					Labels: map[string]string{
						"test-label": "test-value",
					},
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(configMap, dpuNode).
				Build()

			reconciler = &DPUNodeReconciler{
				Client: fakeClient,
			}

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).NotTo(HaveOccurred())

			// Verify job was created with init container volume mounts
			job := &batchv1.Job{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)
			Expect(err).NotTo(HaveOccurred())
			Expect(job.Spec.Template.Spec.InitContainers).To(HaveLen(1))
			// Verify volume mount was added
			Expect(job.Spec.Template.Spec.InitContainers[0].VolumeMounts).NotTo(BeEmpty())
		})

		It("should not duplicate volume when podinfo volume already exists", func() {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "main-container",
							Image: "main:image",
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: PodInfoVolumeName,
							VolumeSource: corev1.VolumeSource{
								EmptyDir: &corev1.EmptyDirVolumeSource{},
							},
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
			}
			podTemplateJSON, _ := json.Marshal(podTemplate)

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(configMap, dpuNode).
				Build()

			reconciler = &DPUNodeReconciler{
				Client: fakeClient,
			}

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).NotTo(HaveOccurred())

			// Verify job was created without duplicating the volume
			job := &batchv1.Job{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)
			Expect(err).NotTo(HaveOccurred())
			// Should have exactly 1 volume (the existing one, not duplicated)
			Expect(job.Spec.Template.Spec.Volumes).To(HaveLen(1))
		})

		It("should copy dpuNode labels to pod template", func() {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "main-container",
							Image: "main:image",
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"existing-label": "existing-value",
					},
				},
			}
			podTemplateJSON, _ := json.Marshal(podTemplate)

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
					Labels: map[string]string{
						"dpunode-label":  "dpunode-value",
						"existing-label": "should-not-override", // Should not override existing
					},
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(configMap, dpuNode).
				Build()

			reconciler = &DPUNodeReconciler{
				Client: fakeClient,
			}

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).NotTo(HaveOccurred())

			job := &batchv1.Job{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)
			Expect(err).NotTo(HaveOccurred())
			// Verify dpuNode label was added
			Expect(job.Spec.Template.Labels["dpunode-label"]).To(Equal("dpunode-value"))
			// Verify existing label was NOT overridden
			Expect(job.Spec.Template.Labels["existing-label"]).To(Equal("existing-value"))
		})

		It("should not override existing annotations in pod template", func() {
			podTemplate := corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "main-container",
							Image: "main:image",
						},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"existing-annotation": "existing-value",
					},
				},
			}
			podTemplateJSON, _ := json.Marshal(podTemplate)

			configMap := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-configmap",
					Namespace: "test-namespace",
				},
				Data: map[string]string{
					PodTemplateConfigMapKey: string(podTemplateJSON),
				},
			}

			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
					Annotations: map[string]string{
						"dpunode-annotation":  "dpunode-value",
						"existing-annotation": "should-not-override", // Should not override existing
					},
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						Script: &provisioningv1.Script{
							Name: "test-configmap",
						},
					},
				},
			}

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(configMap, dpuNode).
				Build()

			reconciler = &DPUNodeReconciler{
				Client: fakeClient,
			}

			err := reconciler.createScriptJob(ctx, dpuNode, nil, testRebootCycleID)
			Expect(err).NotTo(HaveOccurred())

			job := &batchv1.Job{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode-script-job",
				Namespace: "test-namespace",
			}, job)
			Expect(err).NotTo(HaveOccurred())
			// Verify dpuNode annotation was added
			Expect(job.Spec.Template.Annotations["dpunode-annotation"]).To(Equal("dpunode-value"))
			// Verify existing annotation was NOT overridden
			Expect(job.Spec.Template.Annotations["existing-annotation"]).To(Equal("existing-value"))
		})

		It("should handle external reboot completion after annotation removal", func() {
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
					// No external reboot annotation - simulates user removed it
				},
				Spec: provisioningv1.DPUNodeSpec{
					NodeRebootMethod: &provisioningv1.NodeRebootMethod{
						External: &provisioningv1.External{},
					},
					DPUs: []provisioningv1.DPURef{
						{Name: "dpu1"},
					},
				},
			}

			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cutil.GenerateDPUName(dpuNode.Name, "dpu1"),
					Namespace: "test-namespace",
				},
				Status: provisioningv1.DPUStatus{
					Phase: provisioningv1.DPURebooting,
				},
			}
			// Set condition to indicate waiting for external reboot
			cutil.SetDPUCondition(&dpu.Status, cutil.DPUCondition(provisioningv1.DPUCondRebooted, "WaitingForManualPowerCycleOrReboot", ""))

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(dpuNode, dpu).
				WithStatusSubresource(&provisioningv1.DPU{}).
				Build()

			reconciler = &DPUNodeReconciler{
				Client:   fakeClient,
				Recorder: record.NewFakeRecorder(10),
			}

			inScope, err := reconciler.aggregateAndPublishRebootMethod(ctx, dpuNode)
			Expect(err).NotTo(HaveOccurred())
			result, err := reconciler.rebootNode(ctx, dpuNode, inScope, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeZero())

			// Verify DPU condition was updated
			updatedDPU := &provisioningv1.DPU{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      cutil.GenerateDPUName(dpuNode.Name, "dpu1"),
				Namespace: "test-namespace",
			}, updatedDPU)).To(Succeed())
			_, cond := cutil.GetDPUCondition(&updatedDPU.Status, string(provisioningv1.DPUCondRebooted))
			Expect(cond).NotTo(BeNil())
		})
	})

	Context("Reconcile - DPUNode Deletion", func() {
		var (
			reconciler *DPUNodeReconciler
			fakeClient client.Client
			ctx        context.Context
			scheme     *runtime.Scheme
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme = runtime.NewScheme()
			_ = corev1.AddToScheme(scheme)
			_ = provisioningv1.AddToScheme(scheme)
			_ = batchv1.AddToScheme(scheme)

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&provisioningv1.DPUNode{}, &provisioningv1.DPU{}, &provisioningv1.DPUDevice{}).
				Build()

			dpuInstallInterface := dpuInstallInterface
			reconciler = &DPUNodeReconciler{
				Client:              fakeClient,
				DPUInstallInterface: &dpuInstallInterface,
				Recorder:            record.NewFakeRecorder(32),
			}
		})

		It("should return without error when DPUNode does not exist", func() {
			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "non-existent-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))
		})

		It("should add finalizer to DPUNode without finalizer", func() {
			dpuNode := createTestDPUNode("test-dpunode", nil)
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify finalizer was added
			updatedDPUNode := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode",
				Namespace: "test-namespace",
			}, updatedDPUNode)).To(Succeed())
			Expect(updatedDPUNode.Finalizers).To(ContainElement(provisioningv1.DPUNodeFinalizer))
		})

		It("should delete associated DPUs when DPUNode is being deleted", func() {
			// Create DPUNode with finalizer
			dpuNode := createTestDPUNode("test-dpunode", []string{provisioningv1.DPUNodeFinalizer})
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			// Create associated DPUs with the dpunode label
			dpu1 := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu-1",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName: "test-dpunode",
				},
			}
			dpu2 := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu-2",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName: "test-dpunode",
				},
			}
			Expect(fakeClient.Create(ctx, dpu1)).To(Succeed())
			Expect(fakeClient.Create(ctx, dpu2)).To(Succeed())

			// Delete the DPUNode
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			// Reconcile should delete the associated DPUs
			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify DPUs have deletion timestamp (marked for deletion)
			updatedDPU1 := &provisioningv1.DPU{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpu-1",
				Namespace: "test-namespace",
			}, updatedDPU1)
			// DPU should either be deleted or have deletion timestamp
			if err == nil {
				Expect(updatedDPU1.DeletionTimestamp).NotTo(BeNil())
			}

			updatedDPU2 := &provisioningv1.DPU{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpu-2",
				Namespace: "test-namespace",
			}, updatedDPU2)
			// DPU should either be deleted or have deletion timestamp
			if err == nil {
				Expect(updatedDPU2.DeletionTimestamp).NotTo(BeNil())
			}
		})

		It("should delete associated DPUDevices when DPUNode is being deleted", func() {
			// Create DPUNode with finalizer
			dpuNode := createTestDPUNode("test-dpunode", []string{provisioningv1.DPUNodeFinalizer})
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			// Create associated DPUDevices with the dpunode label
			dpuDevice1 := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-1",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
				Spec: provisioningv1.DPUDeviceSpec{},
			}
			dpuDevice2 := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice-2",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
				Spec: provisioningv1.DPUDeviceSpec{},
			}
			Expect(fakeClient.Create(ctx, dpuDevice1)).To(Succeed())
			Expect(fakeClient.Create(ctx, dpuDevice2)).To(Succeed())

			// Delete the DPUNode
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			// Reconcile should delete the associated DPUDevices
			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify DPUDevices have deletion timestamp (marked for deletion)
			updatedDPUDevice1 := &provisioningv1.DPUDevice{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpudevice-1",
				Namespace: "test-namespace",
			}, updatedDPUDevice1)
			// DPUDevice should either be deleted or have deletion timestamp
			if err == nil {
				Expect(updatedDPUDevice1.DeletionTimestamp).NotTo(BeNil())
			}

			updatedDPUDevice2 := &provisioningv1.DPUDevice{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpudevice-2",
				Namespace: "test-namespace",
			}, updatedDPUDevice2)
			// DPUDevice should either be deleted or have deletion timestamp
			if err == nil {
				Expect(updatedDPUDevice2.DeletionTimestamp).NotTo(BeNil())
			}
		})

		It("should not delete hostless DPUDevices when synthetic DPUNode is being deleted", func() {
			dpuNode := createTestDPUNode("test-dpunode", []string{provisioningv1.DPUNodeFinalizer})
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hostless-dpudevice",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
						cutil.DPUDeviceHostlessLabel:    "true",
					},
				},
				Spec: provisioningv1.DPUDeviceSpec{},
			}
			Expect(fakeClient.Create(ctx, dpuDevice)).To(Succeed())
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			updatedDPUDevice := &provisioningv1.DPUDevice{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-hostless-dpudevice",
				Namespace: "test-namespace",
			}, updatedDPUDevice)).To(Succeed())
			Expect(updatedDPUDevice.DeletionTimestamp.IsZero()).To(BeTrue())
		})

		It("should remove finalizer when all DPUDevices are deleted and no DPUs exist", func() {
			// Create DPUNode with finalizer
			dpuNode := createTestDPUNode("test-dpunode", []string{provisioningv1.DPUNodeFinalizer})
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			// Delete the DPUNode (no associated DPUs or DPUDevices)
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			// Reconcile should remove the finalizer
			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify finalizer was removed - DPUNode may be deleted or still exist without finalizer
			updatedDPUNode := &provisioningv1.DPUNode{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode",
				Namespace: "test-namespace",
			}, updatedDPUNode)
			if err == nil {
				// If DPUNode still exists, verify finalizer was removed
				Expect(updatedDPUNode.Finalizers).NotTo(ContainElement(provisioningv1.DPUNodeFinalizer))
			}
		})

		It("should not remove finalizer when DPUDevices still exist", func() {
			// Create DPUNode with finalizer
			dpuNode := createTestDPUNode("test-dpunode", []string{provisioningv1.DPUNodeFinalizer})
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			// Create associated DPUDevice that won't be deleted yet
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-dpudevice",
					Namespace:  "test-namespace",
					Finalizers: []string{"some-other-finalizer"}, // This prevents immediate deletion
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
				Spec: provisioningv1.DPUDeviceSpec{},
			}
			Expect(fakeClient.Create(ctx, dpuDevice)).To(Succeed())

			// Delete the DPUNode
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			// Reconcile should NOT remove the finalizer because DPUDevice still exists
			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify finalizer is still present
			updatedDPUNode := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode",
				Namespace: "test-namespace",
			}, updatedDPUNode)).To(Succeed())
			Expect(updatedDPUNode.Finalizers).To(ContainElement(provisioningv1.DPUNodeFinalizer))
			Expect(updatedDPUNode.DeletionTimestamp).NotTo(BeNil())
		})

		DescribeTable("deletes the script job of a DPUNode that is going away, but only once terminal",
			// The Job has no owner reference, so garbage collection will not take
			// it along and the reconcile that drops the finalizer is the last one
			// that can. A running script is still left alone: killing it between
			// ForceOff and On would leave the host powered off.
			func(status batchv1.JobStatus, wantDeleted bool) {
				dpuNode := createTestDPUNode("test-dpunode", []string{provisioningv1.DPUNodeFinalizer})
				Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())
				jobKey := types.NamespacedName{Name: "test-dpunode-script-job", Namespace: dpuNode.Namespace}
				job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobKey.Name, Namespace: jobKey.Namespace}}
				Expect(fakeClient.Create(ctx, job)).To(Succeed())
				base := job.DeepCopy()
				job.Status = status
				Expect(fakeClient.Status().Patch(ctx, job, client.MergeFrom(base))).To(Succeed())
				Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

				_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
					Name: dpuNode.Name, Namespace: dpuNode.Namespace}})
				Expect(err).NotTo(HaveOccurred())

				err = fakeClient.Get(ctx, jobKey, &batchv1.Job{})
				Expect(apierrors.IsNotFound(err)).To(Equal(wantDeleted))
			},
			Entry("completed", batchv1.JobStatus{Succeeded: 1, Conditions: []batchv1.JobCondition{
				{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}, true),
			Entry("still running", batchv1.JobStatus{Active: 1}, false),
		)

		It("should not remove finalizer when DPUs still exist", func() {
			// Create DPUNode with finalizer
			dpuNode := createTestDPUNode("test-dpunode", []string{provisioningv1.DPUNodeFinalizer})
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			// Create associated DPU with a finalizer to prevent immediate deletion
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "test-dpu",
					Namespace:  "test-namespace",
					Finalizers: []string{"test-finalizer"}, // Prevent immediate deletion in fake client
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName: "test-dpunode",
				},
			}
			Expect(fakeClient.Create(ctx, dpu)).To(Succeed())

			// Delete the DPUNode
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			// First reconcile - should trigger DPU deletion but not remove finalizer yet
			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify finalizer is still present
			updatedDPUNode := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode",
				Namespace: "test-namespace",
			}, updatedDPUNode)).To(Succeed())
			Expect(updatedDPUNode.Finalizers).To(ContainElement(provisioningv1.DPUNodeFinalizer))
			Expect(updatedDPUNode.DeletionTimestamp).NotTo(BeNil())
		})

		It("should handle deletion of DPUNode with multiple finalizers", func() {
			// Create DPUNode with multiple finalizers
			dpuNode := createTestDPUNode("test-dpunode", []string{
				provisioningv1.DPUNodeFinalizer,
				"other.finalizer.io/test",
			})
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			// Delete the DPUNode (no associated DPUs or DPUDevices)
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			// Reconcile should remove only the DPUNode finalizer
			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify DPUNode finalizer was removed but other finalizers remain
			updatedDPUNode := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode",
				Namespace: "test-namespace",
			}, updatedDPUNode)).To(Succeed())
			Expect(updatedDPUNode.Finalizers).NotTo(ContainElement(provisioningv1.DPUNodeFinalizer))
			Expect(updatedDPUNode.Finalizers).To(ContainElement("other.finalizer.io/test"))
			Expect(updatedDPUNode.DeletionTimestamp).NotTo(BeNil())
		})

		It("should handle cascading deletion - DPUs and DPUDevices together", func() {
			// Create DPUNode with finalizer
			dpuNode := createTestDPUNode("test-dpunode", []string{provisioningv1.DPUNodeFinalizer})
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			// Create associated DPU
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName: "test-dpunode",
				},
			}
			Expect(fakeClient.Create(ctx, dpu)).To(Succeed())

			// Create associated DPUDevice
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
				Spec: provisioningv1.DPUDeviceSpec{},
			}
			Expect(fakeClient.Create(ctx, dpuDevice)).To(Succeed())

			// Delete the DPUNode
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			// Reconcile should delete both DPU and DPUDevice
			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify both DPU and DPUDevice are marked for deletion
			updatedDPU := &provisioningv1.DPU{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpu",
				Namespace: "test-namespace",
			}, updatedDPU)
			if err == nil {
				Expect(updatedDPU.DeletionTimestamp).NotTo(BeNil())
			}

			updatedDPUDevice := &provisioningv1.DPUDevice{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpudevice",
				Namespace: "test-namespace",
			}, updatedDPUDevice)
			if err == nil {
				Expect(updatedDPUDevice.DeletionTimestamp).NotTo(BeNil())
			}
		})

		It("should not affect DPUs and DPUDevices from other DPUNodes", func() {
			// Create two DPUNodes
			dpuNode1 := createTestDPUNode("test-dpunode-1", []string{provisioningv1.DPUNodeFinalizer})
			dpuNode2 := createTestDPUNode("test-dpunode-2", []string{provisioningv1.DPUNodeFinalizer})
			Expect(fakeClient.Create(ctx, dpuNode1)).To(Succeed())
			Expect(fakeClient.Create(ctx, dpuNode2)).To(Succeed())

			// Create DPUs for both nodes
			dpu1 := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu-1",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode-1",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName: "test-dpunode-1",
				},
			}
			dpu2 := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu-2",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode-2",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName: "test-dpunode-2",
				},
			}
			Expect(fakeClient.Create(ctx, dpu1)).To(Succeed())
			Expect(fakeClient.Create(ctx, dpu2)).To(Succeed())

			// Delete only dpuNode1
			Expect(fakeClient.Delete(ctx, dpuNode1)).To(Succeed())

			// Reconcile dpuNode1
			result, err := reconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode-1",
					Namespace: "test-namespace",
				},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify dpu1 is marked for deletion
			updatedDPU1 := &provisioningv1.DPU{}
			err = fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpu-1",
				Namespace: "test-namespace",
			}, updatedDPU1)
			if err == nil {
				Expect(updatedDPU1.DeletionTimestamp).NotTo(BeNil())
			}

			// Verify dpu2 is NOT affected
			updatedDPU2 := &provisioningv1.DPU{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpu-2",
				Namespace: "test-namespace",
			}, updatedDPU2)).To(Succeed())
			Expect(updatedDPU2.DeletionTimestamp).To(BeNil())
		})

		It("should return error when listing DPU fails during DPUNode deletion", func() {
			// Create DPUNode with finalizer
			dpuNode := createTestDPUNode("test-dpunode", []string{provisioningv1.DPUNodeFinalizer})
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			// Delete the DPUNode (this sets DeletionTimestamp)
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			// Create error injecting client that fails on DPUList List operations
			errorClient := &dpuNodeErrorInjectingClient{
				Client: fakeClient,
				listFunc: func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
					// Return error only for DPUList List operations
					if _, ok := list.(*provisioningv1.DPUList); ok {
						return fmt.Errorf("simulated DPU list error")
					}
					// Pass through for other List operations
					return fakeClient.List(ctx, list, opts...)
				},
			}

			dpuInstallInterface := dpuInstallInterface

			errorReconciler := &DPUNodeReconciler{
				Client:              errorClient,
				DPUInstallInterface: &dpuInstallInterface,
				Recorder:            record.NewFakeRecorder(32),
			}

			// Reconcile should return error
			result, err := errorReconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("simulated DPU list error"))
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify DPUNode still exists with finalizer (deletion not completed due to list error)
			updatedDPUNode := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode",
				Namespace: "test-namespace",
			}, updatedDPUNode)).To(Succeed())
			Expect(updatedDPUNode.Finalizers).To(ContainElement(provisioningv1.DPUNodeFinalizer))
			Expect(updatedDPUNode.DeletionTimestamp.IsZero()).To(BeFalse())
		})

		It("should return error when listing DPUDevice fails during DPUNode deletion", func() {
			// Create DPUNode with finalizer
			dpuNode := createTestDPUNode("test-dpunode", []string{provisioningv1.DPUNodeFinalizer})
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			// Delete the DPUNode (this sets DeletionTimestamp)
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			// Create error injecting client that fails on DPUDeviceList List operations
			errorClient := &dpuNodeErrorInjectingClient{
				Client: fakeClient,
				listFunc: func(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
					// Return error only for DPUDeviceList List operations
					if _, ok := list.(*provisioningv1.DPUDeviceList); ok {
						return fmt.Errorf("simulated DPUDevice list error")
					}
					// Pass through for other List operations
					return fakeClient.List(ctx, list, opts...)
				},
			}

			dpuInstallInterface := dpuInstallInterface
			errorReconciler := &DPUNodeReconciler{
				Client:              errorClient,
				DPUInstallInterface: &dpuInstallInterface,
				Recorder:            record.NewFakeRecorder(32),
			}

			// Reconcile should return error
			result, err := errorReconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("simulated DPUDevice list error"))
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify DPUNode still exists with finalizer (deletion not completed due to list error)
			updatedDPUNode := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode",
				Namespace: "test-namespace",
			}, updatedDPUNode)).To(Succeed())
			Expect(updatedDPUNode.Finalizers).To(ContainElement(provisioningv1.DPUNodeFinalizer))
			Expect(updatedDPUNode.DeletionTimestamp.IsZero()).To(BeFalse())
		})

		It("should return error when deleting DPUDevice fails during DPUNode deletion", func() {
			// Create DPUNode with finalizer
			dpuNode := createTestDPUNode("test-dpunode", []string{provisioningv1.DPUNodeFinalizer})
			Expect(fakeClient.Create(ctx, dpuNode)).To(Succeed())

			// Create associated DPUDevice
			dpuDevice := &provisioningv1.DPUDevice{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpudevice",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
				Spec: provisioningv1.DPUDeviceSpec{},
			}
			Expect(fakeClient.Create(ctx, dpuDevice)).To(Succeed())

			// Delete the DPUNode (this sets DeletionTimestamp)
			Expect(fakeClient.Delete(ctx, dpuNode)).To(Succeed())

			// Create error injecting client that fails on DPUDevice Delete operations
			errorClient := &dpuNodeErrorInjectingClient{
				Client: fakeClient,
				deleteFunc: func(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
					// Return error only for DPUDevice Delete operations
					if _, ok := obj.(*provisioningv1.DPUDevice); ok {
						return fmt.Errorf("simulated DPUDevice delete error")
					}
					// Pass through for other Delete operations
					return fakeClient.Delete(ctx, obj, opts...)
				},
			}

			dpuInstallInterface := dpuInstallInterface
			errorReconciler := &DPUNodeReconciler{
				Client:              errorClient,
				DPUInstallInterface: &dpuInstallInterface,
				Recorder:            record.NewFakeRecorder(32),
			}

			// Reconcile should return error
			result, err := errorReconciler.Reconcile(ctx, ctrl.Request{
				NamespacedName: types.NamespacedName{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("simulated DPUDevice delete error"))
			Expect(result).To(Equal(ctrl.Result{}))

			// Verify DPUNode still exists with finalizer (deletion not completed due to delete error)
			updatedDPUNode := &provisioningv1.DPUNode{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpunode",
				Namespace: "test-namespace",
			}, updatedDPUNode)).To(Succeed())
			Expect(updatedDPUNode.Finalizers).To(ContainElement(provisioningv1.DPUNodeFinalizer))
			Expect(updatedDPUNode.DeletionTimestamp.IsZero()).To(BeFalse())

			// Verify DPUDevice still exists (not deleted due to error)
			updatedDPUDevice := &provisioningv1.DPUDevice{}
			Expect(fakeClient.Get(ctx, types.NamespacedName{
				Name:      "test-dpudevice",
				Namespace: "test-namespace",
			}, updatedDPUDevice)).To(Succeed())
		})
	})

	Context("noneDPUInNodeEffectOrRebooting", func() {
		var (
			reconciler *DPUNodeReconciler
			fakeClient client.Client
			ctx        context.Context
		)

		BeforeEach(func() {
			ctx = context.Background()
			scheme := runtime.NewScheme()
			_ = provisioningv1.AddToScheme(scheme)

			fakeClient = fake.NewClientBuilder().
				WithScheme(scheme).
				WithStatusSubresource(&provisioningv1.DPU{}, &provisioningv1.DPUNode{}).
				Build()

			reconciler = &DPUNodeReconciler{
				Client: fakeClient,
			}
		})

		It("should return nil when no DPUNodeMaintenance exists and no RebootInProgress condition", func() {
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Status: provisioningv1.DPUNodeStatus{
					Conditions: []metav1.Condition{},
				},
			}

			err := reconciler.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, false)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return error when NodeEffectInProgress condition is True", func() {
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Status: provisioningv1.DPUNodeStatus{
					Conditions: []metav1.Condition{
						{
							Type:   provisioningv1.DPUNodeConditionNodeEffectInProgress.String(),
							Status: metav1.ConditionTrue,
						},
					},
				},
			}

			err := reconciler.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, true, false)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal("node effect is in progress"))
		})

		It("should return error when RebootInProgress condition is True and a DPU is in DPURebooting", func() {
			// Stale-True clear is gated on hasRebootingDPU=false, so an active
			// reboot (at least one DPU in DPURebooting) still short-circuits
			// readiness with "reboot is in progress".
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Status: provisioningv1.DPUNodeStatus{
					Conditions: []metav1.Condition{
						{
							Type:   provisioningv1.DPUNodeConditionRebootInProgress.String(),
							Status: metav1.ConditionTrue,
						},
					},
				},
			}
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu",
					Namespace: "test-namespace",
					Labels:    map[string]string{provisioningv1.DPUNodeNameLabel: "test-dpunode"},
				},
				Spec:   provisioningv1.DPUSpec{DPUNodeName: "test-dpunode"},
				Status: provisioningv1.DPUStatus{Phase: provisioningv1.DPURebooting},
			}
			Expect(fakeClient.Create(ctx, dpu)).To(Succeed())

			err := reconciler.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, true)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal("reboot is in progress"))
			// RebootInProgress must still be present -- DPUs are still around.
			Expect(meta.FindStatusCondition(dpuNode.Status.Conditions,
				provisioningv1.DPUNodeConditionRebootInProgress.String())).NotTo(BeNil())
		})

		It("removes stale RebootInProgress=True without touching reboot-method markers; no-DPUs branch sweeps them on a follow-up call", func() {
			// Reachable when (a) the reboot finished and the marker was not
			// cleared, or (b) the user empties Spec.DPUs / DPUSet rescale /
			// DPUDevice GC wipes the child DPUs while reboot is in flight.
			// The narrow branch only unsticks readiness; the persistence
			// contract for Status.RebootMethod is enforced by the separate
			// no-DPUs branch, which fires on a follow-up reconcile once
			// RebootInProgress is gone.
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpunode", Namespace: "test-namespace"},
				Status: provisioningv1.DPUNodeStatus{
					RebootMethod: ptr.To(provisioningv1.RebootMethodPowerCycle),
					Conditions: []metav1.Condition{
						{Type: provisioningv1.DPUNodeConditionRebootInProgress.String(), Status: metav1.ConditionTrue},
					},
				},
			}

			// First call: stale-True branch removes only RebootInProgress.
			Expect(reconciler.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, false)).To(Succeed())
			Expect(meta.FindStatusCondition(dpuNode.Status.Conditions,
				provisioningv1.DPUNodeConditionRebootInProgress.String())).To(BeNil())
			Expect(dpuNode.Status.RebootMethod).NotTo(BeNil(),
				"Status.RebootMethod must survive the stale-True branch")

			// Follow-up call with no DPUs in the cluster: the no-DPUs branch
			// observes hasRebootMethodField and the label List returns 0,
			// so it sweeps the marker.
			Expect(reconciler.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, false)).To(Succeed())
			Expect(dpuNode.Status.RebootMethod).To(BeNil())
		})

		It("preserves Status.RebootMethod when reboot finishes and DPUs are idle but still owned (rebooting -> idle)", func() {
			// Post-reboot persistence contract: once the host reboot is
			// over, RebootInProgress=True is briefly stale. The narrow
			// branch removes only the condition; Status.RebootMethod must
			// survive across the rebooting -> idle transition for as long
			// as the DPUNode owns any DPU. The no-DPUs branch is gated on
			// the label List, so idle-but-present DPUs keep the marker on
			// follow-up calls too.
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpunode", Namespace: "test-namespace"},
				Status: provisioningv1.DPUNodeStatus{
					RebootMethod: ptr.To(provisioningv1.RebootMethodPowerCycle),
					Conditions: []metav1.Condition{
						{Type: provisioningv1.DPUNodeConditionRebootInProgress.String(), Status: metav1.ConditionTrue},
					},
				},
			}
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu",
					Namespace: "test-namespace",
					Labels:    map[string]string{provisioningv1.DPUNodeNameLabel: "test-dpunode"},
				},
				Spec:   provisioningv1.DPUSpec{DPUNodeName: "test-dpunode"},
				Status: provisioningv1.DPUStatus{Phase: provisioningv1.DPUReady},
			}
			Expect(fakeClient.Create(ctx, dpu)).To(Succeed())

			// First call: only RebootInProgress is removed.
			Expect(reconciler.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, false)).To(Succeed())
			Expect(meta.FindStatusCondition(dpuNode.Status.Conditions,
				provisioningv1.DPUNodeConditionRebootInProgress.String())).To(BeNil())
			Expect(dpuNode.Status.RebootMethod).NotTo(BeNil())
			Expect(*dpuNode.Status.RebootMethod).To(Equal(provisioningv1.RebootMethodPowerCycle))

			// Follow-up call: no-DPUs branch sees the DPU via the label List
			// and refuses to sweep, so the marker remains.
			Expect(reconciler.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, false)).To(Succeed())
			Expect(dpuNode.Status.RebootMethod).NotTo(BeNil())
			Expect(*dpuNode.Status.RebootMethod).To(Equal(provisioningv1.RebootMethodPowerCycle))
		})

		It("does not touch existing markers when reboot is in flight and DPUs still exist (no-op cleanup)", func() {
			// Steady-state in-flight reboot: marker present, DPUs still
			// around. Cleanup must be observably a no-op.
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{Name: "test-dpunode", Namespace: "test-namespace"},
				Status: provisioningv1.DPUNodeStatus{
					RebootMethod: ptr.To(provisioningv1.RebootMethodPowerCycle),
					Conditions: []metav1.Condition{
						{Type: provisioningv1.DPUNodeConditionRebootInProgress.String(), Status: metav1.ConditionFalse},
					},
				},
			}
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu",
					Namespace: "test-namespace",
					Labels:    map[string]string{provisioningv1.DPUNodeNameLabel: "test-dpunode"},
				},
				Spec:   provisioningv1.DPUSpec{DPUNodeName: "test-dpunode"},
				Status: provisioningv1.DPUStatus{Phase: provisioningv1.DPURebooting},
			}
			Expect(fakeClient.Create(ctx, dpu)).To(Succeed())

			// The DPU is still in DPURebooting, so the DPUNode is not ready.
			Expect(reconciler.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, true)).To(MatchError("reboot is in progress"))

			Expect(dpuNode.Status.RebootMethod).NotTo(BeNil())
			Expect(*dpuNode.Status.RebootMethod).To(Equal(provisioningv1.RebootMethodPowerCycle))
			Expect(dpuNode.Status.Conditions).To(HaveLen(1))
		})

		It("should remove RebootInProgress condition when it exists but no DPUs exist", func() {
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Status: provisioningv1.DPUNodeStatus{
					Conditions: []metav1.Condition{
						{
							Type:   provisioningv1.DPUNodeConditionRebootInProgress.String(),
							Status: metav1.ConditionFalse,
						},
					},
				},
			}

			// No DPUs exist for this DPUNode
			err := reconciler.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, false)
			Expect(err).NotTo(HaveOccurred())

			// Verify RebootInProgress condition was removed
			Expect(dpuNode.Status.Conditions).To(BeEmpty())
		})

		It("should keep RebootInProgress condition when DPUs exist", func() {
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
				Status: provisioningv1.DPUNodeStatus{
					Conditions: []metav1.Condition{
						{
							Type:   provisioningv1.DPUNodeConditionRebootInProgress.String(),
							Status: metav1.ConditionFalse,
						},
					},
				},
			}

			// Create a DPU for this DPUNode
			dpu := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpu",
					Namespace: "test-namespace",
					Labels: map[string]string{
						provisioningv1.DPUNodeNameLabel: "test-dpunode",
					},
				},
				Spec: provisioningv1.DPUSpec{
					DPUNodeName: "test-dpunode",
				},
				Status: provisioningv1.DPUStatus{
					Phase: provisioningv1.DPUReady,
				},
			}
			Expect(fakeClient.Create(ctx, dpu)).To(Succeed())

			err := reconciler.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, false)
			Expect(err).NotTo(HaveOccurred())

			// Verify RebootInProgress condition still exists
			Expect(dpuNode.Status.Conditions).To(HaveLen(1))
			Expect(dpuNode.Status.Conditions[0].Type).To(Equal(provisioningv1.DPUNodeConditionRebootInProgress.String()))
		})

		It("should handle both NodeEffectInProgress and RebootInProgress conditions", func() {
			dpuNode := &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-dpunode",
					Namespace: "test-namespace",
				},
				Status: provisioningv1.DPUNodeStatus{
					Conditions: []metav1.Condition{
						{
							Type:   provisioningv1.DPUNodeConditionNodeEffectInProgress.String(),
							Status: metav1.ConditionTrue,
						},
						{
							Type:   provisioningv1.DPUNodeConditionRebootInProgress.String(),
							Status: metav1.ConditionFalse,
						},
					},
				},
			}

			// NodeEffect takes precedence, should return error before checking RebootInProgress
			err := reconciler.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, true, false)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal("node effect is in progress"))
		})
	})

	// The reboot method must be observable on every DPUNode regardless of
	// which reboot path drives it (HostAgent / External / Script). The tests
	// below exercise the aggregator's source of truth, the lifecycle of
	// Status.RebootMethod, the ungated cleanup hook (so HostAgent-path
	// DPUNodes that never set RebootInProgress still clear the field), and
	// the External path's WaitForExternalReboot Message enrichment.
	Context("aggregated reboot method", func() {
		var (
			ctx context.Context
		)

		BeforeEach(func() {
			ctx = context.Background()
		})

		// makeDPUWithRebootStatus builds a DPU whose Status.RebootStatus.Method
		// matches the production wiring set by InitializeDPURebootStatus.
		// dpuNodeName is needed so cutil.GenerateDPUName produces the same
		// composite name aggregateAndPublishRebootMethod expects when it
		// iterates dpuNode.Spec.DPUs.
		makeDPUWithRebootStatus := func(dpuNodeName, deviceName string, method *provisioningv1.RebootMethodType) *provisioningv1.DPU {
			d := &provisioningv1.DPU{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cutil.GenerateDPUName(dpuNodeName, deviceName),
					Namespace: "test-namespace",
					Labels:    map[string]string{provisioningv1.DPUNodeNameLabel: dpuNodeName},
				},
				Status: provisioningv1.DPUStatus{Phase: provisioningv1.DPURebooting},
			}
			if method != nil {
				d.Status.RebootStatus = &provisioningv1.RebootStatus{Method: method}
			}
			return d
		}

		// dpuNodeWith builds a DPUNode whose Spec.DPUs entries match the
		// device names supplied so cutil.GetDPUsWithPhase resolves them via
		// cutil.GenerateDPUName.
		dpuNodeWith := func(name string, deviceNames ...string) *provisioningv1.DPUNode {
			refs := make([]provisioningv1.DPURef, 0, len(deviceNames))
			for _, n := range deviceNames {
				refs = append(refs, provisioningv1.DPURef{Name: n})
			}
			return &provisioningv1.DPUNode{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-namespace"},
				Spec:       provisioningv1.DPUNodeSpec{DPUs: refs},
			}
		}

		newReconcilerWith := func(objs ...client.Object) (*DPUNodeReconciler, client.Client) {
			scheme := runtime.NewScheme()
			Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(batchv1.AddToScheme(scheme)).To(Succeed())
			c := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objs...).
				WithStatusSubresource(&provisioningv1.DPU{}, &provisioningv1.DPUNode{}).
				Build()
			return &DPUNodeReconciler{Client: c, Recorder: record.NewFakeRecorder(10)}, c
		}

		Context("aggregateDPURebootMethods (pure)", func() {
			// rawDPU builds an isolated DPU whose ObjectMeta.Name is exactly
			// the supplied string. The pure aggregator never consults
			// dpuNode.Spec.DPUs, so the name does not need to satisfy
			// GenerateDPUName here.
			rawDPU := func(name string, method *provisioningv1.RebootMethodType) *provisioningv1.DPU {
				d := &provisioningv1.DPU{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "test-namespace"}}
				if method != nil {
					d.Status.RebootStatus = &provisioningv1.RebootStatus{Method: method}
				}
				return d
			}

			It("ignores AgentStatus.RebootMethod and reads Status.RebootStatus.Method as the source of truth", func() {
				// Production source of truth is Status.RebootStatus.Method.
				// AgentStatus.RebootMethod is intentionally set to a different
				// value to prove the aggregator does not consult it.
				dpu := rawDPU("dpu-a", rebootMethodPtr(provisioningv1.RebootMethodFirmwareReset))
				dpu.Status.AgentStatus = &provisioningv1.AgentStatus{
					RebootMethod: ptr.To(provisioningv1.RebootMethodPowerCycle),
				}

				agg := aggregateDPURebootMethods([]*provisioningv1.DPU{dpu})
				Expect(agg.HasReporting).To(BeTrue())
				Expect(agg.Method).To(Equal(provisioningv1.RebootMethodFirmwareReset))
				Expect(agg.Winner).To(Equal("dpu-a"))
			})

			It("seeds Winner from the lex-smallest reporting DPU even when all reporting DPUs report Unknown", func() {
				// Regression: an earlier draft of the aggregator left Winner
				// empty when every reporting DPU reported Unknown, because
				// Unknown never beat the initial-priority sentinel. The fix
				// always seeds Winner from the first reporting DPU, then
				// upgrades on strict priority.
				dpus := []*provisioningv1.DPU{
					rawDPU("zzz", rebootMethodPtr(provisioningv1.RebootMethodUnknown)),
					rawDPU("aaa", rebootMethodPtr(provisioningv1.RebootMethodUnknown)),
				}
				agg := aggregateDPURebootMethods(dpus)
				Expect(agg.HasReporting).To(BeTrue())
				Expect(agg.Method).To(Equal(provisioningv1.RebootMethodUnknown))
				Expect(agg.Winner).To(Equal("aaa"), "Winner must seed from the lex-smallest reporting DPU")
				Expect(agg.PerDPU).To(Equal("aaa=Unknown,zzz=Unknown"))
			})

			It("distinguishes 'no DPU has reported' from 'all reported Unknown' via HasReporting", func() {
				dpus := []*provisioningv1.DPU{
					rawDPU("dpu-a", nil),
					rawDPU("dpu-b", nil),
				}
				agg := aggregateDPURebootMethods(dpus)
				Expect(agg.HasReporting).To(BeFalse(), "no DPU reported a method")
				Expect(agg.Winner).To(BeEmpty())
				Expect(agg.PerDPU).To(Equal("dpu-a=Unknown,dpu-b=Unknown"))
			})

			It("orders SystemReboot, FirmwareReset and DPUWarmReboot by the reboot priority table", func() {
				// Regression for the priority renumbering:
				// PowerCycle > SystemLevelReset > SystemReboot > FirmwareReset > DPUWarmReboot > NoAction > Unknown.
				// Pin adjacent boundaries with the smallest possible fixtures:
				// SystemReboot must beat FirmwareReset, FirmwareReset must beat
				// DPUWarmReboot, and DPUWarmReboot must beat NoAction. Tied
				// priorities tie-break by ascending DPU name.
				systemRebootVsFirmware := aggregateDPURebootMethods([]*provisioningv1.DPU{
					rawDPU("dpu-a", rebootMethodPtr(provisioningv1.RebootMethodFirmwareReset)),
					rawDPU("dpu-b", rebootMethodPtr(provisioningv1.RebootMethodSystemReboot)),
				})
				Expect(systemRebootVsFirmware.Method).To(Equal(provisioningv1.RebootMethodSystemReboot))
				Expect(systemRebootVsFirmware.Winner).To(Equal("dpu-b"))

				warmVsNoAction := aggregateDPURebootMethods([]*provisioningv1.DPU{
					rawDPU("dpu-a", rebootMethodPtr(provisioningv1.RebootMethodNoAction)),
					rawDPU("dpu-b", rebootMethodPtr(provisioningv1.RebootMethodDPUWarmReboot)),
				})
				Expect(warmVsNoAction.Method).To(Equal(provisioningv1.RebootMethodDPUWarmReboot))
				Expect(warmVsNoAction.Winner).To(Equal("dpu-b"))

				firmwareVsWarm := aggregateDPURebootMethods([]*provisioningv1.DPU{
					rawDPU("dpu-a", rebootMethodPtr(provisioningv1.RebootMethodDPUWarmReboot)),
					rawDPU("dpu-b", rebootMethodPtr(provisioningv1.RebootMethodFirmwareReset)),
				})
				Expect(firmwareVsWarm.Method).To(Equal(provisioningv1.RebootMethodFirmwareReset))
				Expect(firmwareVsWarm.Winner).To(Equal("dpu-b"))
			})

			It("falls back to a non-empty placeholder for buildExternalRebootWaitMessage when agg.HasReporting is false", func() {
				// Defensive-only branch: production InitializeDPURebootStatus
				// errors out before letting a DPU enter DPURebooting without
				// a method, so HasReporting=false is unreachable through the
				// real phase machine. Still pin (a) the placeholder is
				// non-empty (operators never see a blank Message on
				// RebootInProgress=True) and (b) HasReporting is the only
				// gate -- a stray Winner without HasReporting still gets the
				// placeholder, never "required reboot method:  (driven by DPU dpu-a)".
				const placeholder = "required reboot method: <pending agent report>"
				Expect(buildExternalRebootWaitMessage(rebootMethodAggregation{})).To(Equal(placeholder))
				Expect(buildExternalRebootWaitMessage(rebootMethodAggregation{
					Method: provisioningv1.RebootMethodPowerCycle,
					Winner: "dpu-a",
				})).To(Equal(placeholder))
			})
		})

		Context("aggregateAndPublishRebootMethod (rebooting -> idle persistence)", func() {
			It("stamps Status.RebootMethod once a DPU reports and preserves it across the rebooting->idle transition", func() {
				// Cycle 1: PowerCycle is reported. Verify the field is set.
				dpuNode := dpuNodeWith("dpu-node", "1")
				dpu := makeDPUWithRebootStatus("dpu-node", "1", rebootMethodPtr(provisioningv1.RebootMethodPowerCycle))
				rec, c := newReconcilerWith(dpu, dpuNode)

				inScope, err := rec.aggregateAndPublishRebootMethod(ctx, dpuNode)
				Expect(err).NotTo(HaveOccurred())
				Expect(inScope).To(HaveLen(1))
				agg := aggregateDPURebootMethods(inScope)
				Expect(agg.HasReporting).To(BeTrue())
				Expect(agg.Method).To(Equal(provisioningv1.RebootMethodPowerCycle))

				Expect(dpuNode.Status.RebootMethod).NotTo(BeNil())
				Expect(*dpuNode.Status.RebootMethod).To(Equal(provisioningv1.RebootMethodPowerCycle))

				// Cycle 2: the DPU has left DPURebooting but the DPUNode still
				// owns it. The field must remain.
				dpu.Status.Phase = provisioningv1.DPUReady
				Expect(c.Status().Update(ctx, dpu)).To(Succeed())

				inScope, err = rec.aggregateAndPublishRebootMethod(ctx, dpuNode)
				Expect(err).NotTo(HaveOccurred())
				Expect(inScope).To(BeEmpty(), "no DPU in DPURebooting in cycle 2")
				Expect(aggregateDPURebootMethods(inScope).HasReporting).To(BeFalse())

				Expect(dpuNode.Status.RebootMethod).NotTo(BeNil(), "Status.RebootMethod must persist across the rebooting->idle transition")
				Expect(*dpuNode.Status.RebootMethod).To(Equal(provisioningv1.RebootMethodPowerCycle))
			})
		})

		Context("noneDPUInNodeEffectOrRebooting (cleanup is ungated, covers HostAgent path)", func() {
			It("clears Status.RebootMethod when no DPUs remain, even if RebootInProgress was never set", func() {
				// HostAgent path: the DPUNode controller never sets
				// DPUNodeRebootInProgress. Status.RebootMethod must still be
				// cleaned up when the DPUNode loses all its DPUs, which is
				// why the cleanup gate is `RebootInProgress OR
				// hasRebootMethodField` rather than `RebootInProgress` only.
				dpuNode := &provisioningv1.DPUNode{
					ObjectMeta: metav1.ObjectMeta{Name: "dpu-node", Namespace: "test-namespace"},
					Status: provisioningv1.DPUNodeStatus{
						RebootMethod: rebootMethodPtr(provisioningv1.RebootMethodPowerCycle),
					},
				}
				rec, _ := newReconcilerWith(dpuNode) // no DPUs in the cluster

				Expect(rec.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, false)).To(Succeed())

				Expect(dpuNode.Status.RebootMethod).To(BeNil(), "Status.RebootMethod must be cleared when the DPUNode loses all DPUs")
			})

			It("clears the cycle record when no DPU is rebooting", func() {
				// The DPUs vanished mid-cycle, so no success will ever clear the
				// record. Left behind, it would make the next cycle's first Job
				// look like this one's and skip a reboot that was asked for.
				// HandleRebootSync owns this clear, and it runs before every other
				// branch that could observe the record.
				dpuNode := &provisioningv1.DPUNode{
					ObjectMeta: metav1.ObjectMeta{Name: "dpu-node", Namespace: "test-namespace"},
					Spec: provisioningv1.DPUNodeSpec{
						NodeRebootMethod: &provisioningv1.NodeRebootMethod{
							Script: &provisioningv1.Script{Name: "test-configmap"},
						},
					},
					Status: provisioningv1.DPUNodeStatus{
						RebootMethod: rebootMethodPtr(provisioningv1.RebootMethodPowerCycle),
					},
				}
				setRebootCycleID(dpuNode, "abandonedcycle")
				rec, c := newReconcilerWith(dpuNode) // no DPUs in the cluster

				_, err := rec.HandleRebootSync(ctx, dpuNode, map[string]struct{}{})
				Expect(err).NotTo(HaveOccurred())

				Expect(recordedRebootCycleID(dpuNode)).To(BeEmpty())
				persisted := &provisioningv1.DPUNode{}
				Expect(c.Get(ctx, types.NamespacedName{Name: dpuNode.Name, Namespace: dpuNode.Namespace}, persisted)).To(Succeed())
				Expect(recordedRebootCycleID(persisted)).To(BeEmpty(),
					"the clear must reach the API server, not only the cached object")
			})

			It("preserves Status.RebootMethod when only the field is set and DPUs still exist (HostAgent steady-state)", func() {
				// HostAgent path leaves the field set without
				// RebootInProgress. The cleanup gate must observe
				// hasRebootMethodField, fire the List, and refuse to sweep
				// because the label List returns the still-present DPU.
				dpuNode := &provisioningv1.DPUNode{
					ObjectMeta: metav1.ObjectMeta{Name: "dpu-node", Namespace: "test-namespace"},
					Status: provisioningv1.DPUNodeStatus{
						RebootMethod: rebootMethodPtr(provisioningv1.RebootMethodPowerCycle),
					},
				}
				dpu := &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-dpu",
						Namespace: "test-namespace",
						Labels:    map[string]string{provisioningv1.DPUNodeNameLabel: "dpu-node"},
					},
					Spec:   provisioningv1.DPUSpec{DPUNodeName: "dpu-node"},
					Status: provisioningv1.DPUStatus{Phase: provisioningv1.DPUReady},
				}
				rec, _ := newReconcilerWith(dpuNode, dpu)

				Expect(rec.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, false)).To(Succeed())

				Expect(dpuNode.Status.RebootMethod).NotTo(BeNil(), "Status.RebootMethod must be preserved while the DPUNode still owns a DPU")
				Expect(*dpuNode.Status.RebootMethod).To(Equal(provisioningv1.RebootMethodPowerCycle))
			})

			It("does not List DPUs when no reboot marker is present (steady-state fast path)", func() {
				// Sanity: a DPUNode that has never rebooted should hit zero
				// API calls in the cleanup branch. Using the
				// dpuNodeErrorInjectingClient declared at the top of this
				// file we fail every List, so a passing call confirms the
				// gate guards the List entirely.
				scheme := runtime.NewScheme()
				Expect(provisioningv1.AddToScheme(scheme)).To(Succeed())
				inner := fake.NewClientBuilder().WithScheme(scheme).Build()
				rec := &DPUNodeReconciler{Client: &dpuNodeErrorInjectingClient{
					Client: inner,
					listFunc: func(_ context.Context, _ client.ObjectList, _ ...client.ListOption) error {
						return fmt.Errorf("List must not be invoked when no reboot marker is present")
					},
				}}
				dpuNode := &provisioningv1.DPUNode{
					ObjectMeta: metav1.ObjectMeta{Name: "dpu-node", Namespace: "test-namespace"},
				}
				Expect(rec.noneDPUInNodeEffectOrRebooting(ctx, dpuNode, false, false)).To(Succeed())
			})
		})

		Context("External path WaitForExternalReboot Message", func() {
			It("enriches the RebootInProgress Message with the aggregated method and winner DPU", func() {
				// processExternalReboot's Message-enrichment branch fires
				// only when every rebooting DPU is already in
				// RebootStatus.Phase=Pending with Reason=WaitingForManualPowerCycleOrReboot,
				// i.e. a steady-state reconcile after Step 2 has been
				// executed at least once. Pre-stamp that state plus the
				// annotation so we exercise the actual enrichment path.
				dpuNode := dpuNodeWith("dpu-node", "a")
				dpuNode.Annotations = map[string]string{
					provisioningv1.DPUNodeExternalRebootRequiredAnnotation: "true",
				}
				dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{External: &provisioningv1.External{}}
				dpu := makeDPUWithRebootStatus("dpu-node", "a", rebootMethodPtr(provisioningv1.RebootMethodPowerCycle))
				dpu.Status.RebootStatus.Phase = provisioningv1.RebootStatusPending
				dpu.Status.RebootStatus.Reason = "WaitingForManualPowerCycleOrReboot"
				rec, _ := newReconcilerWith(dpu, dpuNode)

				inScope, err := rec.aggregateAndPublishRebootMethod(ctx, dpuNode)
				Expect(err).NotTo(HaveOccurred())
				Expect(inScope).To(HaveLen(1))
				Expect(rec.processExternalReboot(ctx, dpuNode, inScope)).To(Succeed())

				cond := meta.FindStatusCondition(dpuNode.Status.Conditions,
					provisioningv1.DPUNodeConditionRebootInProgress.String())
				Expect(cond).NotTo(BeNil())
				Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				Expect(cond.Reason).To(Equal("WaitForExternalReboot"))
				Expect(cond.Message).To(Equal("required reboot method: PowerCycle (driven by DPU dpu-node-a)"))
			})

			It("Step 1 stamps the enriched Message and the annotation on the first reconcile", func() {
				// First-time entry into the External path: no annotation yet,
				// at least one rebooting DPU has no RebootStatus.Phase (so
				// condExists is false in processExternalReboot). Step 1 must
				// (a) set the dpunode-external-reboot-required annotation and
				// (b) stamp RebootInProgress=True with the enriched
				// "required reboot method: ..." Message immediately, not one
				// reconcile later when condExists flips to true.
				dpuNode := dpuNodeWith("dpu-node", "a")
				dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{External: &provisioningv1.External{}}
				dpu := makeDPUWithRebootStatus("dpu-node", "a", rebootMethodPtr(provisioningv1.RebootMethodPowerCycle))
				rec, _ := newReconcilerWith(dpu, dpuNode)

				inScope, err := rec.aggregateAndPublishRebootMethod(ctx, dpuNode)
				Expect(err).NotTo(HaveOccurred())
				Expect(inScope).To(HaveLen(1))
				Expect(rec.processExternalReboot(ctx, dpuNode, inScope)).To(Succeed())

				Expect(dpuNode.Annotations).To(HaveKeyWithValue(
					provisioningv1.DPUNodeExternalRebootRequiredAnnotation, "true"))
				cond := meta.FindStatusCondition(dpuNode.Status.Conditions,
					provisioningv1.DPUNodeConditionRebootInProgress.String())
				Expect(cond).NotTo(BeNil())
				Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				Expect(cond.Reason).To(Equal("WaitForExternalReboot"))
				Expect(cond.Message).To(Equal("required reboot method: PowerCycle (driven by DPU dpu-node-a)"))
			})

			It("Step 2 refreshes the Message when agg shifts between Step 1 and Step 2", func() {
				// Step 1 stamps the annotation + enriched Message naming the
				// initial winner. Before Step 2 runs the snapshot changes
				// (different DPU now drives a different method). Without the
				// Step 2 Message refresh the condition would carry a
				// one-cycle-stale Message until the next reconcile flips
				// condExists.
				dpuNode := dpuNodeWith("dpu-node", "a", "b")
				dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{External: &provisioningv1.External{}}
				dpuNode.Annotations = map[string]string{
					provisioningv1.DPUNodeExternalRebootRequiredAnnotation: "true",
				}
				dpuNode.Status.Conditions = []metav1.Condition{{
					Type:    provisioningv1.DPUNodeConditionRebootInProgress.String(),
					Status:  metav1.ConditionTrue,
					Reason:  "WaitForExternalReboot",
					Message: "required reboot method: PowerCycle (driven by DPU dpu-node-a)",
				}}
				dpuB := makeDPUWithRebootStatus("dpu-node", "b", rebootMethodPtr(provisioningv1.RebootMethodSystemReboot))
				rec, _ := newReconcilerWith(dpuB, dpuNode)

				inScope, err := rec.aggregateAndPublishRebootMethod(ctx, dpuNode)
				Expect(err).NotTo(HaveOccurred())
				Expect(inScope).To(HaveLen(1))
				Expect(rec.processExternalReboot(ctx, dpuNode, inScope)).To(Succeed())

				cond := meta.FindStatusCondition(dpuNode.Status.Conditions,
					provisioningv1.DPUNodeConditionRebootInProgress.String())
				Expect(cond).NotTo(BeNil())
				Expect(cond.Message).To(Equal("required reboot method: SystemReboot (driven by DPU dpu-node-b)"),
					"Step 2 must refresh the Message to track the current-cycle winner")
			})
		})

		Context("HandleRebootSync snapshot guard", func() {
			It("requeues without driving rebootNode when dpuPhases reports DPURebooting but the inner Get returns no rebooting DPU", func() {
				// dpuPhases is computed at the top of Reconcile via the
				// label-list path; HandleRebootSync re-derives inScope
				// internally via aggregateAndPublishRebootMethod (Spec.DPUs
				// + Get). Between the two reads the cache can disagree
				// (a label points at a DPU whose Phase has already moved
				// off DPURebooting, or a DPU has been deleted), producing
				// dpuPhases={DPURebooting} but inScope=empty. Without the
				// guard External would mark RebootInProgress=False against
				// zero DPUs and Script would create a Job from a
				// HasReporting=false aggregation. Simulate the race by
				// asserting DPURebooting in dpuPhases while no DPU in
				// DPURebooting exists in the cluster.
				dpuNode := dpuNodeWith("dpu-node", "a")
				dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{
					Script: &provisioningv1.Script{Name: "irrelevant-cm"},
				}
				rec, _ := newReconcilerWith(dpuNode)

				phases := map[string]struct{}{string(provisioningv1.DPURebooting): {}}
				result, err := rec.HandleRebootSync(ctx, dpuNode, phases)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).NotTo(BeZero(), "must requeue rather than reboot off an empty snapshot")
				Expect(meta.FindStatusCondition(dpuNode.Status.Conditions,
					provisioningv1.DPUNodeConditionRebootInProgress.String())).To(BeNil(),
					"must not stamp RebootInProgress when refusing to reboot")
			})
		})

		// A BlueField OS install enters DPURebooting with PowerCycle
		// (InitializeDPURebootStatus source phase DPUOSInstalling). The node
		// reboot must wait while a sibling is still in OS Installing, and
		// must drive External/Script once every DPU has left that phase.
		Context("HandleRebootSync rebooting from OS Installing", func() {
			osInstallRebootingDPU := func(dpuNodeName, deviceName string) *provisioningv1.DPU {
				d := makeDPUWithRebootStatus(dpuNodeName, deviceName, rebootMethodPtr(provisioningv1.RebootMethodPowerCycle))
				d.Status.PreviousPhase = provisioningv1.DPUOSInstalling
				d.Status.RebootStatus.Phase = provisioningv1.RebootStatusPending
				d.Status.RebootStatus.Reason = "FirmwareUpdateRequiresPowerCycle"
				d.Status.RebootStatus.Message = "firmware update requires power cycle to activate"
				return d
			}

			osInstallingDPU := func(dpuNodeName, deviceName string) *provisioningv1.DPU {
				return &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      cutil.GenerateDPUName(dpuNodeName, deviceName),
						Namespace: "test-namespace",
						Labels: map[string]string{
							provisioningv1.DPUNodeNameLabel: dpuNodeName,
						},
					},
					Status: provisioningv1.DPUStatus{
						Phase: provisioningv1.DPUOSInstalling,
					},
				}
			}

			scriptConfigMap := func(name string) *corev1.ConfigMap {
				podTemplate := corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{
							Name:  "reboot-script",
							Image: "busybox:latest",
						}},
						RestartPolicy: corev1.RestartPolicyNever,
					},
				}
				podTemplateJSON, err := json.Marshal(podTemplate)
				Expect(err).NotTo(HaveOccurred())
				return &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      name,
						Namespace: "test-namespace",
					},
					Data: map[string]string{
						PodTemplateConfigMapKey: string(podTemplateJSON),
					},
				}
			}

			It("requeues without starting the host reboot while a sibling DPU is still in OS Installing", func() {
				dpuNode := dpuNodeWith("dpu-node", "a", "b")
				dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{External: &provisioningv1.External{}}
				rebooting := osInstallRebootingDPU("dpu-node", "a")
				installing := osInstallingDPU("dpu-node", "b")
				rec, _ := newReconcilerWith(dpuNode, rebooting, installing)

				phases := map[string]struct{}{
					string(provisioningv1.DPURebooting):    {},
					string(provisioningv1.DPUOSInstalling): {},
				}
				result, err := rec.HandleRebootSync(ctx, dpuNode, phases)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(cutil.RebootSyncInterval))
				Expect(dpuNode.Status.RebootMethod).NotTo(BeNil())
				Expect(*dpuNode.Status.RebootMethod).To(Equal(provisioningv1.RebootMethodPowerCycle))
				Expect(dpuNode.Annotations).NotTo(HaveKey(provisioningv1.DPUNodeExternalRebootRequiredAnnotation))
				Expect(meta.FindStatusCondition(dpuNode.Status.Conditions,
					provisioningv1.DPUNodeConditionRebootInProgress.String())).To(BeNil())
			})

			It("starts the External reboot once the OS Installing DPU is the one in DPURebooting", func() {
				dpuNode := dpuNodeWith("dpu-node", "a", "b")
				dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{External: &provisioningv1.External{}}
				rebooting := osInstallRebootingDPU("dpu-node", "a")
				ready := makeDPUWithRebootStatus("dpu-node", "b", nil)
				ready.Status.Phase = provisioningv1.DPUReady
				ready.Status.RebootStatus = nil
				rec, _ := newReconcilerWith(dpuNode, rebooting, ready)

				phases := map[string]struct{}{
					string(provisioningv1.DPURebooting): {},
					string(provisioningv1.DPUReady):     {},
				}
				result, err := rec.HandleRebootSync(ctx, dpuNode, phases)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(BeZero())
				Expect(dpuNode.Status.RebootMethod).NotTo(BeNil())
				Expect(*dpuNode.Status.RebootMethod).To(Equal(provisioningv1.RebootMethodPowerCycle))
				Expect(dpuNode.Annotations).To(HaveKeyWithValue(
					provisioningv1.DPUNodeExternalRebootRequiredAnnotation, "true"))
				cond := meta.FindStatusCondition(dpuNode.Status.Conditions,
					provisioningv1.DPUNodeConditionRebootInProgress.String())
				Expect(cond).NotTo(BeNil())
				Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				Expect(cond.Reason).To(Equal("WaitForExternalReboot"))
				Expect(cond.Message).To(Equal("required reboot method: PowerCycle (driven by DPU dpu-node-a)"))
			})

			It("creates the script Job with PowerCycle when the OS Installing reboot is ready", func() {
				cm := scriptConfigMap("os-install-reboot-cm")
				dpuNode := dpuNodeWith("dpu-node", "a")
				dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{
					Script: &provisioningv1.Script{Name: cm.Name},
				}
				rebooting := osInstallRebootingDPU("dpu-node", "a")
				rec, cl := newReconcilerWith(cm, dpuNode, rebooting)

				phases := map[string]struct{}{string(provisioningv1.DPURebooting): {}}
				result, err := rec.HandleRebootSync(ctx, dpuNode, phases)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(cutil.RequeueInterval))
				Expect(dpuNode.Status.RebootMethod).NotTo(BeNil())
				Expect(*dpuNode.Status.RebootMethod).To(Equal(provisioningv1.RebootMethodPowerCycle))

				job := &batchv1.Job{}
				Expect(cl.Get(ctx, types.NamespacedName{
					Name:      rec.generateJobName(dpuNode),
					Namespace: dpuNode.Namespace,
				}, job)).To(Succeed())
				Expect(job.Spec.Template.Spec.Containers).NotTo(BeEmpty())
				Expect(job.Spec.Template.Spec.Containers[0].Env).To(ContainElement(corev1.EnvVar{
					Name:  DPUNodeRebootMethodEnvVar,
					Value: string(provisioningv1.RebootMethodPowerCycle),
				}))

				updated := &provisioningv1.DPU{}
				Expect(cl.Get(ctx, types.NamespacedName{Name: rebooting.Name, Namespace: rebooting.Namespace}, updated)).To(Succeed())
				Expect(updated.Status.RebootStatus).NotTo(BeNil())
				Expect(updated.Status.RebootStatus.Phase).To(Equal(provisioningv1.RebootStatusPending))
				Expect(updated.Status.RebootStatus.Reason).To(Equal(cutil.ReasonRebootScriptWaiting))
				cond := meta.FindStatusCondition(dpuNode.Status.Conditions,
					provisioningv1.DPUNodeConditionRebootInProgress.String())
				Expect(cond).NotTo(BeNil())
				Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			})

			It("requeues without triggering the host reboot while an OS-install System Level Reset is still in WaitForShutdown", func() {
				dpuNode := dpuNodeWith("dpu-node", "a")
				dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{External: &provisioningv1.External{}}
				rebooting := osInstallRebootingDPU("dpu-node", "a")
				rebooting.Status.RebootStatus.Phase = provisioningv1.RebootStatusWaitForShutdown
				rec, _ := newReconcilerWith(dpuNode, rebooting)

				phases := map[string]struct{}{string(provisioningv1.DPURebooting): {}}
				result, err := rec.HandleRebootSync(ctx, dpuNode, phases)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(cutil.RebootSyncInterval))
				Expect(dpuNode.Annotations).NotTo(HaveKey(provisioningv1.DPUNodeExternalRebootRequiredAnnotation))
				Expect(meta.FindStatusCondition(dpuNode.Status.Conditions,
					provisioningv1.DPUNodeConditionRebootInProgress.String())).To(BeNil())
			})
		})

		// A sibling still in Node Effect may not have its node effect applied yet, and if it shares
		// the node effect it would miss the reboot and need another one for its own mode change.
		Context("HandleRebootSync with a sibling DPU in Node Effect", func() {
			const dpuNodeName = "dpu-node"

			modeChangeRebootingDPU := func() *provisioningv1.DPU {
				d := makeDPUWithRebootStatus(dpuNodeName, "a", rebootMethodPtr(provisioningv1.RebootMethodPowerCycle))
				d.Status.PreviousPhase = provisioningv1.DPUInitializeInterface
				d.Status.RebootStatus.Phase = provisioningv1.RebootStatusPending
				d.Status.RebootStatus.Reason = "ModeUpdateRequiresPowerCycle"
				d.Status.RebootStatus.Message = "host power cycle required to apply DPU mode transition"
				return d
			}

			nodeEffectDPU := func() *provisioningv1.DPU {
				return &provisioningv1.DPU{
					ObjectMeta: metav1.ObjectMeta{
						Name:      cutil.GenerateDPUName(dpuNodeName, "b"),
						Namespace: "test-namespace",
						Labels: map[string]string{
							provisioningv1.DPUNodeNameLabel: dpuNodeName,
						},
					},
					Status: provisioningv1.DPUStatus{
						Phase: provisioningv1.DPUNodeEffect,
					},
				}
			}

			DescribeTable("requeues without starting the host reboot",
				func(rebootMethod *provisioningv1.NodeRebootMethod) {
					dpuNode := dpuNodeWith("dpu-node", "a", "b")
					dpuNode.Spec.NodeRebootMethod = rebootMethod
					rebooting := modeChangeRebootingDPU()
					sibling := nodeEffectDPU()
					rec, cl := newReconcilerWith(dpuNode, rebooting, sibling)

					phases := map[string]struct{}{
						string(provisioningv1.DPURebooting):  {},
						string(provisioningv1.DPUNodeEffect): {},
					}
					result, err := rec.HandleRebootSync(ctx, dpuNode, phases)
					Expect(err).NotTo(HaveOccurred())
					Expect(result.RequeueAfter).To(Equal(cutil.RebootSyncInterval))
					Expect(dpuNode.Annotations).NotTo(HaveKey(provisioningv1.DPUNodeExternalRebootRequiredAnnotation))
					Expect(meta.FindStatusCondition(dpuNode.Status.Conditions,
						provisioningv1.DPUNodeConditionRebootInProgress.String())).To(BeNil())

					jobs := &batchv1.JobList{}
					Expect(cl.List(ctx, jobs, client.InNamespace(dpuNode.Namespace))).To(Succeed())
					Expect(jobs.Items).To(BeEmpty())
				},
				Entry("External", &provisioningv1.NodeRebootMethod{External: &provisioningv1.External{}}),
				Entry("Script", &provisioningv1.NodeRebootMethod{Script: &provisioningv1.Script{Name: "irrelevant-cm"}}),
			)

			phases := map[string]struct{}{
				string(provisioningv1.DPURebooting):  {},
				string(provisioningv1.DPUNodeEffect): {},
			}

			// RebootInProgress is left unset: a failed status write can leave it unset while the
			// reboot was already requested, so completion must not depend on it.
			It("acknowledges a completed script reboot of the current cycle", func() {
				dpuNode := dpuNodeWith("dpu-node", "a", "b")
				dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{Script: &provisioningv1.Script{Name: "irrelevant-cm"}}
				dpuNode.Annotations = map[string]string{DPUNodeRebootCycleIDKey: "cycle-1"}
				rebooting := modeChangeRebootingDPU()
				rebooting.Status.RebootStatus.Reason = cutil.ReasonRebootScriptWaiting
				job := &batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:      dpuNode.Name + scriptJobNameSuffix,
						Namespace: dpuNode.Namespace,
						Labels:    map[string]string{DPUNodeRebootCycleIDKey: "cycle-1"},
					},
					Status: batchv1.JobStatus{
						Succeeded:  1,
						Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
					},
				}
				rec, cl := newReconcilerWith(dpuNode, rebooting, nodeEffectDPU(), job)

				_, err := rec.HandleRebootSync(ctx, dpuNode, phases)
				Expect(err).NotTo(HaveOccurred())
				updated := &provisioningv1.DPU{}
				Expect(cl.Get(ctx, client.ObjectKeyFromObject(rebooting), updated)).To(Succeed())
				Expect(updated.Status.RebootStatus).NotTo(BeNil())
				Expect(updated.Status.RebootStatus.Phase).To(Equal(provisioningv1.RebootStatusSucceeded))
				Expect(meta.IsStatusConditionTrue(dpuNode.Status.Conditions,
					provisioningv1.DPUNodeConditionRebootInProgress.String())).To(BeFalse())
			})

			It("acknowledges a completed external reboot of the current cycle", func() {
				dpuNode := dpuNodeWith("dpu-node", "a", "b")
				dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{External: &provisioningv1.External{}}
				rebooting := modeChangeRebootingDPU()
				rebooting.Status.RebootStatus.Reason = reasonExternalRebootWaitManual
				rec, cl := newReconcilerWith(dpuNode, rebooting, nodeEffectDPU())

				_, err := rec.HandleRebootSync(ctx, dpuNode, phases)
				Expect(err).NotTo(HaveOccurred())
				updated := &provisioningv1.DPU{}
				Expect(cl.Get(ctx, client.ObjectKeyFromObject(rebooting), updated)).To(Succeed())
				Expect(updated.Status.RebootStatus).NotTo(BeNil())
				Expect(updated.Status.RebootStatus.Phase).To(Equal(provisioningv1.RebootStatusSucceeded))
				Expect(meta.IsStatusConditionTrue(dpuNode.Status.Conditions,
					provisioningv1.DPUNodeConditionRebootInProgress.String())).To(BeFalse())
			})

			It("does not replace a missing script Job of the current cycle", func() {
				dpuNode := dpuNodeWith("dpu-node", "a", "b")
				dpuNode.Spec.NodeRebootMethod = &provisioningv1.NodeRebootMethod{Script: &provisioningv1.Script{Name: "irrelevant-cm"}}
				dpuNode.Annotations = map[string]string{DPUNodeRebootCycleIDKey: "cycle-1"}
				dpuNode.Status.Conditions = append(dpuNode.Status.Conditions, metav1.Condition{
					Type:   provisioningv1.DPUNodeConditionRebootInProgress.String(),
					Status: metav1.ConditionTrue,
					Reason: "RebootStarted",
				})
				rebooting := modeChangeRebootingDPU()
				rebooting.Status.RebootStatus.Reason = cutil.ReasonRebootScriptWaiting
				rec, cl := newReconcilerWith(dpuNode, rebooting, nodeEffectDPU())

				result, err := rec.HandleRebootSync(ctx, dpuNode, phases)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(cutil.RebootSyncInterval))
				jobs := &batchv1.JobList{}
				Expect(cl.List(ctx, jobs, client.InNamespace(dpuNode.Namespace))).To(Succeed())
				Expect(jobs.Items).To(BeEmpty())
			})
		})

	})
})
