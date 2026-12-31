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

//nolint:goconst,gocyclo,dupl
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/digest"
	nvconfigutil "github.com/nvidia/doca-platform/internal/provisioning/utils/nvconfig"
	"github.com/nvidia/doca-platform/internal/utils"
	"github.com/nvidia/doca-platform/pkg/conditions"
	testutils "github.com/nvidia/doca-platform/test/utils"
	"github.com/nvidia/doca-platform/test/utils/dpuservice"
	"github.com/nvidia/doca-platform/test/utils/metrics"
	argov1 "github.com/nvidia/doca-platform/third_party/forked/argoproj/argo-cd/pkg/apis/application/v1alpha1"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	machineryruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// NodeUnschedulableTaintKey is the well known taint key that indicates a node is unschedulable, typically used when
	// draining a node
	NodeUnschedulableTaintKey = "node.kubernetes.io/unschedulable"

	// useFlavorTemplateEnvVar, when set to "true", makes the DPUDeployment full-creation flow
	// exercise the DPUFlavorTemplate path instead of a static DPUFlavor.
	useFlavorTemplateEnvVar = "E2E_USE_FLAVOR_TEMPLATE"

	// dpfOperatorConfigReadyTimeout is the wait for DPFOperatorConfig to become Ready. A transiently Degraded
	// ArgoCD Application is only re-evaluated on the periodic ArgoCD resync, so this must stay greater than the
	// ArgoCD resync period (including jitter).
	dpfOperatorConfigReadyTimeout = 5 * time.Minute

	// missingHostVFName is the name of the DPUServiceInterface for the host VF that does not exist, and the value of
	// its "vf" label that a port of the DPUDeployment matches.
	missingHostVFName = "dpudeployment-missing-host-vf"
)

// useFlavorTemplate reports whether the DPUDeployment full-creation flow should render a
// per-DPU DPUFlavor from a DPUFlavorTemplate instead of referencing a static DPUFlavor.
func useFlavorTemplate() bool {
	return os.Getenv(useFlavorTemplateEnvVar) == "true"
}

func ValidateDPUDeploymentCreation(ctx context.Context, input *systemTestInput) {
	By("Creating the dependencies")
	createDeploymentDependencies(ctx, input, "")

	By("Creating the dpudeployment")
	dpuDeployment := generateDPUDeployment(input, "")
	dpuDeployment.SetLabels(CleanupScope.It)
	Expect(input.client.Create(ctx, dpuDeployment)).To(Succeed())

	By("Checking that the underlying objects are created")
	Eventually(func(g Gomega) {
		g.Expect(VerifyDeploymentUnderlyingObjectsCreated(ctx, g, input.client, dpuDeployment)).To(BeTrue())
	}).WithTimeout(15 * time.Minute).WithPolling(time.Second).Should(Succeed())

	ValidateDPUDeploymentTraceFlow(ctx, input, dpuDeployment)
}

func ValidateDPUDeploymentMetrics(ctx context.Context, input *systemTestInput) {
	By("Create DPUDeployment for metrics")
	createDeploymentDependencies(ctx, input, "metrics")
	dpuDeployment := generateDPUDeployment(input, "metrics")
	dpuDeployment.SetLabels(CleanupScope.It)
	Expect(input.client.Create(ctx, dpuDeployment)).To(Succeed())

	By("Verify DPUDeployment and DPUServiceInterface metrics are in KSM")
	expectedMetricsNames := map[string][]string{
		"dpf_dpudeployment": {"created", "info", "status_conditions", "status_condition_last_transition_time"},
	}

	Eventually(func(g Gomega) {
		actualMetricsNames := metrics.GetKSMMetrics(g, ctx, hostClusterRESTClient, metricsURI)
		g.Expect(actualMetricsNames).NotTo(BeEmpty(), "Actual metrics are empty")
		g.Expect(metrics.VerifyMetrics(expectedMetricsNames, actualMetricsNames)).To(BeEmpty())
	}).WithTimeout(5 * time.Second).Should(Succeed())
}

// ValidateDPUDeploymentDependentOfDisruptiveServiceGetsNewRevision validates that a non-disruptive DPUService that
// depends on a disruptive one gets a new revision, referring to the new revision of its dependency, when the
// dependency is updated disruptively.
func ValidateDPUDeploymentDependentOfDisruptiveServiceGetsNewRevision(ctx context.Context, input *systemTestInput) {
	const (
		producerDiff = "dependency"
		consumerDiff = "dependent"
	)

	By("Creating the dependency DPUService, which is disruptive by default")
	producerTemplate := generateDPUServiceTemplate(input, producerDiff)
	useDummyDPUServiceChart(producerTemplate)
	producerTemplate.SetLabels(CleanupScope.It)
	Expect(input.client.Create(ctx, producerTemplate)).To(Succeed())
	producerConfiguration := generateServiceConfiguration(input, producerDiff)
	producerConfiguration.SetLabels(CleanupScope.It)
	Expect(input.client.Create(ctx, producerConfiguration)).To(Succeed())
	producerKey := producerConfiguration.Spec.DeploymentServiceName

	By("Creating the non-disruptive DPUService that renders the name of its dependency in its values")
	consumerTemplate := generateDPUServiceTemplate(input, consumerDiff)
	useDummyDPUServiceChart(consumerTemplate)
	consumerTemplate.SetLabels(CleanupScope.It)
	Expect(input.client.Create(ctx, consumerTemplate)).To(Succeed())
	consumerConfiguration := generateServiceConfiguration(input, consumerDiff)
	consumerConfiguration.SetLabels(CleanupScope.It)
	consumerConfiguration.Spec.UpgradePolicy = dpuservicev1.UpgradePolicy{ApplyNodeEffect: ptr.To(false)}
	consumerConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &machineryruntime.RawExtension{
		// The quotes are escaped because the template is part of a JSON string. The service key contains a dash, so the
		// field access syntax can't be used.
		Raw: []byte(fmt.Sprintf(`{"producerName":"{{ (index .Services \"%s\").Name }}"}`, producerKey)),
	}
	Expect(input.client.Create(ctx, consumerConfiguration)).To(Succeed())
	consumerKey := consumerConfiguration.Spec.DeploymentServiceName

	By("Creating the DPUDeployment")
	dpuDeployment := generateDPUDeployment(input, producerDiff)
	dpuDeployment.SetLabels(CleanupScope.It)
	dpuDeployment.Spec.Services[consumerKey] = dpuservicev1.DPUDeploymentServiceConfiguration{
		ServiceTemplate:      consumerTemplate.GetName(),
		ServiceConfiguration: consumerConfiguration.GetName(),
		DependsOn:            []dpuservicev1.LocalObjectDependency{{Name: producerKey}},
	}
	Expect(input.client.Create(ctx, dpuDeployment)).To(Succeed())

	listDPUServices := func(g Gomega, serviceKey string) []dpuservicev1.DPUService {
		dpuServiceList := &dpuservicev1.DPUServiceList{}
		g.Expect(input.client.List(ctx, dpuServiceList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				"svc.dpu.nvidia.com/owned-by-dpudeployment":          fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
				dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: serviceKey,
			})).To(Succeed())
		return dpuServiceList.Items
	}
	// renderedProducerName returns the name of the dependency DPUService that is rendered in the values of the dependent.
	renderedProducerName := func(g Gomega, consumer dpuservicev1.DPUService) string {
		values := map[string]any{}
		g.Expect(json.Unmarshal(consumer.Spec.HelmChart.Values.Raw, &values)).To(Succeed())
		g.Expect(values).To(HaveKeyWithValue("producerName", BeAssignableToTypeOf("")))
		return values["producerName"].(string)
	}

	By("Checking that the DPUServices are created and the dependent refers to its dependency")
	var originalProducer, originalConsumer dpuservicev1.DPUService
	Eventually(func(g Gomega) {
		g.Expect(VerifyDeploymentUnderlyingObjectsCreated(ctx, g, input.client, dpuDeployment)).To(BeTrue())
		producers := listDPUServices(g, producerKey)
		consumers := listDPUServices(g, consumerKey)
		g.Expect(producers).To(HaveLen(1))
		g.Expect(consumers).To(HaveLen(1))
		g.Expect(renderedProducerName(g, consumers[0])).To(Equal(producers[0].Name))
		originalProducer, originalConsumer = producers[0], consumers[0]
	}).WithTimeout(15 * time.Minute).WithPolling(time.Second).Should(Succeed())

	By("Updating the dependency to trigger a disruptive upgrade")
	Eventually(func(g Gomega) {
		g.Expect(input.client.Get(ctx, client.ObjectKeyFromObject(producerConfiguration), producerConfiguration)).To(Succeed())
		original := producerConfiguration.DeepCopy()
		if producerConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet == nil {
			producerConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{}
		}
		if producerConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels == nil {
			producerConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels = map[string]string{}
		}
		producerConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels["test-disruptive-upgrade"] = "true"
		g.Expect(input.client.Patch(ctx, producerConfiguration, client.MergeFrom(original))).To(Succeed())
	}).WithTimeout(30 * time.Second).Should(Succeed())

	By("Checking that the dependent gets a new revision that refers to the new revision of its dependency")
	Eventually(func(g Gomega) {
		producerNames := map[string]struct{}{}
		for _, producer := range listDPUServices(g, producerKey) {
			producerNames[producer.Name] = struct{}{}
		}
		newProducerExists := false
		for name := range producerNames {
			newProducerExists = newProducerExists || name != originalProducer.Name
		}
		// The original revision can still exist, paused, until the new one is ready.
		g.Expect(newProducerExists).To(BeTrue(), "the dependency should have a new revision")

		var newConsumers []dpuservicev1.DPUService
		for _, consumer := range listDPUServices(g, consumerKey) {
			// Every revision of the dependent refers to an existing revision of the dependency.
			g.Expect(producerNames).To(HaveKey(renderedProducerName(g, consumer)))
			if consumer.Name != originalConsumer.Name {
				newConsumers = append(newConsumers, consumer)
			}
		}
		g.Expect(newConsumers).ToNot(BeEmpty(), "the dependent should have a new revision even though it is non-disruptive")
	}).WithTimeout(5 * time.Minute).WithPolling(time.Second).Should(Succeed())
}

func ValidateDPUDeploymentDeletionWhileDisruptiveUpgradeInProgress(ctx context.Context, input *systemTestInput) {
	// This part is needed so that we can test that the deletion logic is able to delete all the DPUServices, even
	// stale paused ones.

	By("Create DPUDeployment until deletion while disruptive upgrade is in progress")
	dpuServiceTemplate := generateDPUServiceTemplate(input, "disruptive")
	Expect(input.client.Create(ctx, dpuServiceTemplate)).To(Succeed())
	dpuServiceConfiguration := generateServiceConfiguration(input, "disruptive")
	Expect(input.client.Create(ctx, dpuServiceConfiguration)).To(Succeed())
	dpuDeployment := generateDPUDeployment(input, "disruptive")
	Expect(input.client.Create(ctx, dpuDeployment)).To(Succeed())

	By("Checking that the underlying objects are created")
	Eventually(func(g Gomega) {
		g.Expect(VerifyDeploymentUnderlyingObjectsCreated(ctx, g, input.client, dpuDeployment)).To(BeTrue())

		// Checking that application exists for the created DPUService. This is needed so that the HACK step is stable.
		gotDPUServiceList := &dpuservicev1.DPUServiceList{}
		g.Expect(input.client.List(ctx,
			gotDPUServiceList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
			})).To(Succeed())
		g.Expect(gotDPUServiceList.Items).To(HaveLen(1))

		gotApplicationList := &argov1.ApplicationList{}
		g.Expect(input.client.List(ctx, gotApplicationList, client.InNamespace(dpuDeployment.GetNamespace()))).To(Succeed())
		dpuServiceNameToApplication := getDPUServiceNameToApplication(gotDPUServiceList.Items, gotApplicationList.Items)
		g.Expect(dpuServiceNameToApplication).To(HaveLen(1))
	}).WithTimeout(15 * time.Minute).WithPolling(time.Second).Should(Succeed())

	const expectedDPUServicesOnDisruptiveUpgrade = 2

	By("Triggering the disruptive upgrade with bad parameters")
	Expect(input.client.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration), dpuServiceConfiguration)).To(Succeed())
	originalDPUServiceConfiguration := dpuServiceConfiguration.DeepCopy()

	dpuServiceConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &machineryruntime.RawExtension{Raw: []byte(`{"image":{"pullPolicy":"malformedPullPolicy"}}`)}
	Expect(input.client.Patch(ctx, dpuServiceConfiguration, client.MergeFrom(originalDPUServiceConfiguration))).To(Succeed())

	By(fmt.Sprintf("Checking that %d DPUServices and Applications exist and one of them is paused", expectedDPUServicesOnDisruptiveUpgrade))
	Eventually(func(g Gomega) {
		gotDPUServiceList := &dpuservicev1.DPUServiceList{}
		g.Expect(input.client.List(ctx,
			gotDPUServiceList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
			})).To(Succeed())
		g.Expect(gotDPUServiceList.Items).To(HaveLen(expectedDPUServicesOnDisruptiveUpgrade))

		// Checking that applications exist for both the DPUServices. This is needed so that the HACK step is stable.
		gotApplicationList := &argov1.ApplicationList{}
		g.Expect(input.client.List(ctx, gotApplicationList, client.InNamespace(dpuDeployment.GetNamespace()))).To(Succeed())
		dpuServiceNameToApplication := getDPUServiceNameToApplication(gotDPUServiceList.Items, gotApplicationList.Items)
		g.Expect(dpuServiceNameToApplication).To(HaveLen(expectedDPUServicesOnDisruptiveUpgrade))

		var isAnyServicePaused bool
		for _, dpuService := range gotDPUServiceList.Items {
			if dpuService.IsPaused() {
				isAnyServicePaused = true
			}
			// We expect that no service is deleted
			g.Expect(dpuService.DeletionTimestamp).To(BeNil())
		}
		g.Expect(isAnyServicePaused).To(BeTrue())
		// We run this test repeatedly to ensure that no service is removed
	}).WithTimeout(30 * time.Second).MustPassRepeatedly(5).Should(Succeed())

	By("Deleting the dpudeployment")
	Expect(input.client.Delete(ctx, dpuDeployment)).To(Succeed())

	// Failed to apply ArgoCD Application deletion can take up to 5 mins based on the current configuration,
	// therefore we modify the application to have correct configuration so that the deletion goes faster
	// https://github.com/argoproj/argo-cd/blob/e6e92552167ad10ce7ca45c02f5534af6741e710/pkg/apis/application/v1alpha1/types.go#L1473-L1480
	By("HACK: Modify the bad application to ensure that it can be deleted faster")
	gotDPUServiceList := &dpuservicev1.DPUServiceList{}
	Eventually(func(g Gomega) {
		g.Expect(input.client.List(ctx,
			gotDPUServiceList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
			})).To(Succeed())

		// Ensure that DPUDeployment has marked all the DPUServices for removal and that the dpuservice controller has
		// already ran reconcileDelete once to ensure that the Application spec is no longer patched
		for _, dpuService := range gotDPUServiceList.Items {
			g.Expect(dpuService.DeletionTimestamp).ToNot(BeNil())
			conditionReady := conditions.Get(&dpuService, conditions.TypeReady)
			g.Expect(conditionReady).ToNot(BeNil())
			g.Expect(conditionReady.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(conditionReady.Reason).To(BeEquivalentTo(conditions.ReasonAwaitingDeletion))
		}
	}).WithTimeout(30 * time.Second).Should(Succeed())

	// Modify Application to have no malformedPullPolicy in their values
	malformedApplications := map[client.ObjectKey]any{}
	Eventually(func(g Gomega) {
		gotApplicationList := &argov1.ApplicationList{}
		g.Expect(input.client.List(ctx, gotApplicationList, client.InNamespace(dpuDeployment.GetNamespace()))).To(Succeed())
		dpuServiceNameToApplication := getDPUServiceNameToApplication(gotDPUServiceList.Items, gotApplicationList.Items)

		for _, application := range dpuServiceNameToApplication {
			if application.Spec.Source.Helm != nil &&
				application.Spec.Source.Helm.ValuesObject != nil &&
				bytes.Contains(application.Spec.Source.Helm.ValuesObject.Raw, []byte("malformedPullPolicy")) {
				origApp := application.DeepCopy()
				malformedApplications[client.ObjectKeyFromObject(origApp)] = nil

				// Set valid helm values.
				application.Spec.Source.Helm.ValuesObject = &machineryruntime.RawExtension{Raw: []byte(`{"notMalformedAnymore":"true"}`)}
				// Set maximum backoff duration to 1s for the case if it was not yet reconciled or we re-create the application.
				if application.Spec.SyncPolicy == nil {
					application.Spec.SyncPolicy = &argov1.SyncPolicy{}
				}
				if application.Spec.SyncPolicy.Retry == nil {
					application.Spec.SyncPolicy.Retry = &argov1.RetryStrategy{}
				}
				if application.Spec.SyncPolicy.Retry.Backoff == nil {
					application.Spec.SyncPolicy.Retry.Backoff = &argov1.Backoff{}
				}
				// Set maximum backoff duration to 1s for the existing operation to ensure it is not waiting for a long backoff duration.
				application.Spec.SyncPolicy.Retry.Backoff.MaxDuration = "1s"
				// Refresh ensures we use the updated values.
				application.Spec.SyncPolicy.Retry.Refresh = true

				// Force a new operation
				application.Operation = &argov1.Operation{
					InitiatedBy: argov1.OperationInitiator{
						Username: "ginkgo",
					},
					Sync: &argov1.SyncOperation{
						SyncStrategy: &argov1.SyncStrategy{
							Hook: &argov1.SyncStrategyHook{},
						},
					},
					Retry: argov1.RetryStrategy{
						// Refresh ensures we use the updated values.
						Refresh: true,
					},
				}

				// Use optimistic locking to ensure that we patch the latest version of the application to not forget a operation which was just triggered.
				g.Expect(input.client.Patch(ctx, &application, client.MergeFromWithOptions(origApp, client.MergeFromWithOptimisticLock{}))).To(Succeed())
				// Delete the application to ensure that we haven't recreated the application in the meantime with the
				// patch above
				g.Expect(input.client.Delete(ctx, &application)).To(Succeed())
			}
		}
	}).WithTimeout(30 * time.Second).Should(Succeed())

	// Ensure the malformed Application doesn't have malformedPullPolicy in their on-going operation or is gone.
	Eventually(func(g Gomega) {
		for key := range malformedApplications {
			application := &argov1.Application{}
			err := input.client.Get(ctx, key, application)
			if apierrors.IsNotFound(err) {
				continue
			}
			g.Expect(err).ToNot(HaveOccurred())

			g.Expect(application.Status.OperationState).ToNot(BeNil())
			// Cancel a currently running operation that is using malformedPullPolicy so that ArgoCD picks up the new spec.
			if application.Status.OperationState.Phase == "Running" &&
				application.Status.OperationState.SyncResult != nil &&
				application.Status.OperationState.SyncResult.Source.Helm != nil &&
				application.Status.OperationState.SyncResult.Source.Helm.ValuesObject != nil &&
				bytes.Contains(application.Status.OperationState.SyncResult.Source.Helm.ValuesObject.Raw, []byte("malformedPullPolicy")) {
				// Ensure to cancel an on-going malformed operation.
				origApp := application.DeepCopy()
				application.Status.OperationState.Phase = "Succeeded"
				application.Status.OperationState.FinishedAt = ptr.To(metav1.Now())
				application.Status.OperationState.Message = "canceled by ginkgo: operation was using malformedPullPolicy"
				// Force a new operation
				application.Operation = &argov1.Operation{
					InitiatedBy: argov1.OperationInitiator{
						Username: "ginkgo",
					},
					Sync: &argov1.SyncOperation{
						SyncStrategy: &argov1.SyncStrategy{
							Hook: &argov1.SyncStrategyHook{},
						},
					},
					Retry: argov1.RetryStrategy{
						// Refresh ensures we use the updated values.
						Refresh: true,
					},
				}
				g.Expect(input.client.Patch(ctx, application, client.MergeFromWithOptions(origApp, client.MergeFromWithOptimisticLock{}))).To(Succeed())
			}

			g.Expect(application.Status.OperationState.Phase).To(BeEquivalentTo("Running"))
			g.Expect(application.Status.OperationState.SyncResult).ToNot(BeNil())
			g.Expect(application.Status.OperationState.SyncResult.Source.Helm).ToNot(BeNil())
			g.Expect(application.Status.OperationState.SyncResult.Source.Helm.ValuesObject).ToNot(BeNil())
			g.Expect(application.Status.OperationState.SyncResult.Source.Helm.ValuesObject.Raw).To(ContainSubstring("notMalformedAnymore"))
		}
	}).WithTimeout(2 * time.Minute).Should(Succeed())

	By("Checking that the underlying objects are deleted")
	Eventually(func(g Gomega) {
		gotDPUSetList := &provisioningv1.DPUSetList{}
		g.Expect(input.client.List(ctx,
			gotDPUSetList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
			})).To(Succeed())
		g.Expect(gotDPUSetList.Items).To(BeEmpty())

		gotDPUServiceList := &dpuservicev1.DPUServiceList{}
		g.Expect(input.client.List(ctx,
			gotDPUServiceList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
			})).To(Succeed())
		g.Expect(gotDPUServiceList.Items).To(BeEmpty())

		gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
		g.Expect(input.client.List(ctx,
			gotDPUServiceChainList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
			})).To(Succeed())
		g.Expect(gotDPUServiceChainList.Items).To(BeEmpty())

		gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
		g.Expect(input.client.List(ctx,
			gotDPUServiceInterfaceList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
			})).To(Succeed())
		g.Expect(gotDPUServiceInterfaceList.Items).To(BeEmpty())

		// Expect the DPUDeployment to be deleted
		err := input.client.Get(ctx, client.ObjectKey{Namespace: dpuDeployment.GetNamespace(), Name: dpuDeployment.GetName()}, &dpuservicev1.DPUDeployment{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
	}).WithTimeout(180 * time.Second).Should(Succeed())

	By("Cleanup DPUServiceConfiguration and DPUServiceTemplate")
	Expect(input.client.Delete(ctx, dpuServiceTemplate)).To(Succeed())
	Expect(input.client.Delete(ctx, dpuServiceConfiguration)).To(Succeed())
}

func VerifyDeploymentUnderlyingObjectsCreated(ctx context.Context, g Gomega, testClient client.Client, dpuDeployment *dpuservicev1.DPUDeployment) bool {
	serviceCount := len(dpuDeployment.Spec.Services)
	serviceInterfaceCount := 0
	for _, config := range dpuDeployment.Spec.Services {
		serviceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
		g.Expect(testClient.Get(ctx, client.ObjectKey{Namespace: dpuDeployment.GetNamespace(), Name: config.ServiceConfiguration}, serviceConfiguration)).To(Succeed())
		serviceInterfaceCount += len(serviceConfiguration.Spec.Interfaces)
	}
	gotDPUSetList := &provisioningv1.DPUSetList{}
	g.Expect(testClient.List(ctx,
		gotDPUSetList,
		client.InNamespace(dpuDeployment.GetNamespace()),
		client.MatchingLabels{
			"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
		})).To(Succeed())
	g.Expect(gotDPUSetList.Items).To(HaveLen(len(dpuDeployment.Spec.DPUs.DPUSets)))

	if dpuDeployment.Spec.DPUs.FlavorTemplate != nil {
		for _, dpuSet := range gotDPUSetList.Items {
			g.Expect(dpuSet.Spec.DPUTemplate.Spec.DPUFlavorTemplate).To(HaveValue(Equal(*dpuDeployment.Spec.DPUs.FlavorTemplate)),
				"generated DPUSet %s should reference the DPUFlavorTemplate", dpuSet.Name)
			g.Expect(dpuSet.Spec.DPUTemplate.Spec.DPUFlavor).To(BeNil(),
				"generated DPUSet %s should not reference a DPUFlavor when a template is used", dpuSet.Name)
		}
	}

	gotDPUServiceList := &dpuservicev1.DPUServiceList{}
	g.Expect(testClient.List(ctx,
		gotDPUServiceList,
		client.InNamespace(dpuDeployment.GetNamespace()),
		client.MatchingLabels{
			"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
		})).To(Succeed())
	g.Expect(gotDPUServiceList.Items).To(HaveLen(serviceCount))

	gotDPUServiceChainList := &dpuservicev1.DPUServiceChainList{}
	g.Expect(testClient.List(ctx,
		gotDPUServiceChainList,
		client.InNamespace(dpuDeployment.GetNamespace()),
		client.MatchingLabels{
			"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
		})).To(Succeed())
	g.Expect(gotDPUServiceChainList.Items).To(HaveLen(1))

	gotDPUServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
	g.Expect(testClient.List(ctx,
		gotDPUServiceInterfaceList,
		client.InNamespace(dpuDeployment.GetNamespace()),
		client.MatchingLabels{
			"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
		})).To(Succeed())
	return g.Expect(gotDPUServiceInterfaceList.Items).To(HaveLen(serviceInterfaceCount))
	// A couple of dependencies must become ready before the DPUDeployment can take action, therefore we have to wait
	// a little longer here.
}

// savedOCPDPUDeployment holds the original OCP DPUDeployment recorded before
// ValidateDPUDeploymentFullCreation replaces it with a non-selecting stub, so
// AfterSuite can restore it once suite cleanup removes dpf-dpudeployment.
var savedOCPDPUDeployment *dpuservicev1.DPUDeployment

// restoreOriginalOCPDPUDeployment restores the pre-suite OCP DPUDeployment
// after suite cleanup removes dpf-dpudeployment, so the shared cluster is left
// with its original DPUSets and services instead of the non-selecting stub.
func restoreOriginalOCPDPUDeployment(ctx context.Context, c client.Client) {
	if savedOCPDPUDeployment == nil || c == nil {
		return
	}
	By(fmt.Sprintf("Restoring original OCP DPUDeployment %s/%s", savedOCPDPUDeployment.Namespace, savedOCPDPUDeployment.Name))
	existing := &dpuservicev1.DPUDeployment{}
	err := c.Get(ctx, client.ObjectKeyFromObject(savedOCPDPUDeployment), existing)
	if apierrors.IsNotFound(err) {
		Expect(c.Create(ctx, savedOCPDPUDeployment.DeepCopy())).To(Succeed())
		return
	}
	Expect(err).NotTo(HaveOccurred())
	patch := client.MergeFrom(existing.DeepCopy())
	existing.Spec = *savedOCPDPUDeployment.Spec.DeepCopy()
	Expect(c.Patch(ctx, existing, patch)).To(Succeed())
}

func ValidateDPUDeploymentFullCreation(ctx context.Context, input *systemTestInput) {
	ocp := isGinkgoLabelApplied(Domain.OCP)
	var existingOCPDPUs *dpuservicev1.DPUs
	if ocp {
		By("Recording and deleting the existing OCP DPUDeployment")
		dpuDeploymentList := &dpuservicev1.DPUDeploymentList{}
		Expect(input.client.List(ctx, dpuDeploymentList, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
		Expect(dpuDeploymentList.Items).NotTo(BeEmpty(),
			"OCP full creation expects an existing DPUDeployment whose provisioning configuration can be reused")

		src := dpuDeploymentList.Items[0]
		for i := range dpuDeploymentList.Items {
			if dpuDeploymentList.Items[i].Name == "dpudeployment" {
				src = dpuDeploymentList.Items[i]
				break
			}
		}
		savedOCPDPUDeployment = &dpuservicev1.DPUDeployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      src.Name,
				Namespace: src.Namespace,
			},
			Spec: *src.Spec.DeepCopy(),
		}
		existingOCPDPUs = src.Spec.DPUs.DeepCopy()
		Expect(client.IgnoreNotFound(input.client.DeleteAllOf(ctx, &dpuservicev1.DPUDeployment{},
			client.InNamespace(dpfOperatorSystemNamespace)))).To(Succeed())
	}

	By("Delete DPUs and DPUSets and ensure they are deleted for a clean test condition")

	Eventually(func(g Gomega) {
		if ocp {
			dpuDeploymentList := &dpuservicev1.DPUDeploymentList{}
			g.Expect(input.client.List(ctx, dpuDeploymentList, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
			g.Expect(dpuDeploymentList.Items).To(BeEmpty())
		}

		dpuSetList := &provisioningv1.DPUSetList{}

		g.Expect(client.IgnoreNotFound(input.client.DeleteAllOf(ctx, &provisioningv1.DPUSet{}, client.InNamespace(dpfOperatorSystemNamespace)))).To(Succeed())
		g.Expect(input.client.List(ctx, dpuSetList)).To(Succeed())
		g.Expect(dpuSetList.Items).To(BeEmpty())

		// Expect all DPUs to have been deleted.
		dpuList := &provisioningv1.DPUList{}
		g.Expect(input.client.List(ctx, dpuList)).To(Succeed())
		g.Expect(dpuList.Items).To(BeEmpty())

		nodes := &corev1.NodeList{}
		g.Expect(dpuClusterClient[0].List(ctx, nodes)).To(Succeed())
		By(fmt.Sprintf("Expected number of nodes %d to equal %d", len(nodes.Items), 0))
		g.Expect(nodes.Items).To(BeEmpty())
		// The timeout is so long here because for Zero Trust provisioning takes longer
	}).WithTimeout(45 * time.Minute).Should(Succeed())

	if existingOCPDPUs != nil {
		// DPFHCPProvisioner.spec.dpuDeploymentRef is immutable and points at
		// dpf-operator-system/dpudeployment. Without that object, ignition and
		// the dynamic bf.cfg ConfigMap disappear and dummy DPUs stick at Prepare BFB.
		By("Restoring a non-selecting DPUDeployment so HCP can regenerate bf.cfg")
		dpus := *existingOCPDPUs
		dpus.DPUSets = []dpuservicev1.DPUSet{{
			NameSuffix: "stub",
			DPUNodeSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"dpf.nvidia.com/hcp-provisioner-stub": "never-match"},
			},
		}}
		// No cleanup label: DPFHCPProvisioner.dpuDeploymentRef is immutable and
		// must keep pointing at this name after the suite. That object is created
		// by the upstream dpf-on-ocp deploy-setup-22 job; this spec depends on
		// that initial state. A BeforeSuite leftover cleanup would also have to
		// re-apply the DPUSet this test deletes at the start, so we leave the
		// stub in place instead. One service is required by the DPUDeployment
		// spec; HCP regenerates bf.cfg from the object's existence, not from
		// that service becoming Ready.
		stub := &dpuservicev1.DPUDeployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "dpudeployment",
				Namespace: dpfOperatorSystemNamespace,
			},
			Spec: dpuservicev1.DPUDeploymentSpec{
				DPUs: dpus,
				Services: map[string]dpuservicev1.DPUDeploymentServiceConfiguration{
					"doca-telemetry-service": {
						ServiceTemplate:      "doca-telemetry-service",
						ServiceConfiguration: "doca-telemetry-service",
					},
				},
			},
		}
		Expect(input.client.Create(ctx, stub)).To(Succeed())
		Eventually(func(g Gomega) {
			cms := &corev1.ConfigMapList{}
			g.Expect(input.client.List(ctx, cms, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
			matched := false
			for i := range cms.Items {
				if strings.Contains(strings.ToLower(cms.Items[i].Name), "bfcfg") {
					matched = true
					break
				}
			}
			g.Expect(matched).To(BeTrue(), "expected a bf.cfg template ConfigMap after restoring dpudeployment")
			// The HCP provisioner reconciles ignition and bf.cfg on a slow resync,
			// so regeneration is observed a few minutes after the restore.
		}).WithTimeout(10 * time.Minute).WithPolling(time.Second).Should(Succeed())
	}

	By("Create DPUServiceIPAM to be used by dpuDeployment")
	dpuServiceIPAM := input.ipPoolDPUServiceIPAM.DeepCopy()
	dpuServiceIPAM.SetLabels(CleanupScope.Suite)
	dpuServiceIPAM.SetName("dpudeployment-ipam-pool1")
	dpuServiceIPAM.SetNamespace(dpfOperatorSystemNamespace)
	// Remove selectors so it applies to all nodes
	dpuServiceIPAM.Spec.NodeSelector = nil
	Expect(input.client.Create(ctx, dpuServiceIPAM)).To(Succeed())

	By("Create a DPUDeployment with its dependencies and ensure that the underlying objects are created")
	dpuServiceTemplate := generateDPUServiceTemplate(input, "")
	useDummyDPUServiceChart(dpuServiceTemplate)
	Expect(client.IgnoreAlreadyExists(input.client.Create(ctx, dpuServiceTemplate))).To(Succeed())

	dpuServiceConfiguration := generateServiceConfiguration(input, "")
	if ocp {
		// mybrsfc chains the rdma CNI, which reaches the DPU nodes only through
		// the DPF CNI installer. OpenShift keeps that installer disabled because
		// it does not support the RHCOS BFB, so dummy services drop the mybrsfc
		// interface. Host-trusted OCP exposes ConfigPorts instead; Zero Trust
		// rejects ConfigPorts, so leave them nil there.
		dpuServiceConfiguration.Spec.Interfaces = nil
		if !isGinkgoLabelApplied(Domain.ZeroTrust) {
			dpuServiceConfiguration.Spec.ServiceConfiguration.ConfigPorts = &dpuservicev1.ConfigPorts{
				ServiceType: corev1.ServiceTypeNodePort,
				Ports: []dpuservicev1.ConfigPort{{
					Name:     "exampletcp",
					Port:     8080,
					Protocol: corev1.ProtocolTCP,
				}},
			}
		}
	}
	Expect(client.IgnoreAlreadyExists(input.client.Create(ctx, dpuServiceConfiguration))).To(Succeed())

	dpuServiceTemplate2 := generateDPUServiceTemplate(input, "2")
	useDummyDPUServiceChart(dpuServiceTemplate2)
	Expect(client.IgnoreAlreadyExists(input.client.Create(ctx, dpuServiceTemplate2))).To(Succeed())

	dpuServiceConfiguration2 := generateServiceConfiguration(input, "2")
	if ocp {
		dpuServiceConfiguration2.Spec.Interfaces = nil
		if !isGinkgoLabelApplied(Domain.ZeroTrust) {
			dpuServiceConfiguration2.Spec.ServiceConfiguration.ConfigPorts = &dpuservicev1.ConfigPorts{
				ServiceType: corev1.ServiceTypeNodePort,
				Ports: []dpuservicev1.ConfigPort{{
					Name:     "exampletcp",
					Port:     8080,
					Protocol: corev1.ProtocolTCP,
				}},
			}
		}
	} else {
		dpuServiceConfiguration2.Spec.Interfaces = []dpuservicev1.ServiceInterfaceTemplate{{Name: "net2", Network: "mybrsfc"}}
	}
	Expect(client.IgnoreAlreadyExists(input.client.Create(ctx, dpuServiceConfiguration2))).To(Succeed())

	inClusterDPUServiceTemplate := input.dpuServiceTemplate.DeepCopy()
	inClusterDPUServiceTemplate.SetLabels(CleanupScope.Suite)
	inClusterDPUServiceTemplate.SetName("dpudeployment-example-in-cluster-servicetemplate")
	inClusterDPUServiceTemplate.Spec.DeploymentServiceName = "example-in-cluster"

	inClusterDPUServiceConfiguration := input.dpuServiceConfiguration.DeepCopy()
	inClusterDPUServiceConfiguration.SetLabels(CleanupScope.Suite)
	inClusterDPUServiceConfiguration.SetName("dpudeployment-example-in-cluster-serviceconfiguration")
	inClusterDPUServiceConfiguration.Spec.Interfaces = nil
	inClusterDPUServiceConfiguration.Spec.DeploymentServiceName = "example-in-cluster"
	inClusterDPUServiceConfiguration.Spec.ServiceConfiguration.DeployInCluster = ptr.To(true)
	dpuDeployment := testutils.GenerateDPUObj("dpf-dpudeployment", input.dpuDeployment.DeepCopy().Namespace, input.dpuDeployment.DeepCopy(), CleanupScope.Suite)
	if existingOCPDPUs != nil {
		// The OCP reuse suite does not create the BFB/BlueFieldSoftware or DPUFlavor.
		// Reuse the provisioning inputs from the deployment which successfully
		// provisioned this cluster instead of relying on the generic physical config.
		dpuDeployment.Spec.DPUs.BFB = existingOCPDPUs.BFB
		dpuDeployment.Spec.DPUs.BlueFieldSoftware = existingOCPDPUs.BlueFieldSoftware
		dpuDeployment.Spec.DPUs.Flavor = existingOCPDPUs.Flavor
		dpuDeployment.Spec.DPUs.FlavorTemplate = existingOCPDPUs.FlavorTemplate
	}
	// Intentionally using deprecated field, e2e tests will be updated once we have removed the deprecated field. Unit
	// tests cover the new field, e2e tests cover the old field since there is no more unit test coverage for the deprecated field.
	dpuNodeSelector := &metav1.LabelSelector{
		MatchLabels: map[string]string{"feature.node.kubernetes.io/dpu-enabled": "true"},
	}
	if ocp {
		// OpenShift NFD stamps feature.node.kubernetes.io/dpu-enabled with an empty
		// value, so MatchLabels "true" selects no nodes. Exists matches both.
		dpuNodeSelector = &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key:      "feature.node.kubernetes.io/dpu-enabled",
				Operator: metav1.LabelSelectorOpExists,
			}},
		}
	}
	//nolint:staticcheck
	dpuDeployment.Spec.DPUs.DPUSets[0].NodeSelector = dpuNodeSelector
	if input.selectDPUDevicesDynamically {
		resolveDPUDeploymentDPUDevicePCISelectors(
			ctx,
			input.client,
			dpuDeployment,
			dpuNodeSelector,
			input.numberOfDPUNodes,
			input.numberOfDPUsPerNode,
		)
	}
	// Add example2 service to the DPUDeployment
	dpuDeployment.Spec.Services["example-2"] = dpuservicev1.DPUDeploymentServiceConfiguration{
		ServiceTemplate:      "dpudeployment-example-servicetemplate-2",
		ServiceConfiguration: "dpudeployment-example-serviceconfiguration-2",
	}

	// OCP jobs filter on OCP, not ZeroTrust, so the ZeroTrust skip above does not
	// fire. hello-world nginx also cannot run on the host cluster under restricted-v2.
	if !isGinkgoLabelApplied(Domain.ZeroTrust) && !ocp {
		Expect(input.client.Create(ctx, inClusterDPUServiceTemplate)).To(Succeed())
		Expect(input.client.Create(ctx, inClusterDPUServiceConfiguration)).To(Succeed())
		dpuDeployment.Spec.Services["example-in-cluster"] = dpuservicev1.DPUDeploymentServiceConfiguration{
			ServiceTemplate:      inClusterDPUServiceTemplate.GetName(),
			ServiceConfiguration: inClusterDPUServiceConfiguration.GetName(),
		}
	}

	if ocp {
		// The dummy services expose ConfigPorts instead of mybrsfc interfaces
		// there, so the chain is left with the uplink port alone.
		dpuDeployment.Spec.ServiceChains.Switches[0] = dpuservicev1.DPUDeploymentSwitch{
			Ports: []dpuservicev1.DPUDeploymentPort{
				{
					ServiceInterface: &dpuservicev1.ServiceIfc{
						MatchLabels: map[string]string{"uplink": "p0"},
					},
				},
			},
		}
	} else {
		// Update the switch to map net1 to net2
		dpuDeployment.Spec.ServiceChains.Switches[0] = dpuservicev1.DPUDeploymentSwitch{
			Ports: []dpuservicev1.DPUDeploymentPort{
				{
					Service: &dpuservicev1.DPUDeploymentService{
						InterfaceName: "net1",
						Name:          "example",
						IPAM: &dpuservicev1.IPAM{
							MatchLabels: map[string]string{
								"svc.dpu.nvidia.com/pool": "pool1",
							},
						},
					},
				},
				{
					Service: &dpuservicev1.DPUDeploymentService{
						InterfaceName: "net2",
						Name:          "example-2",
						IPAM: &dpuservicev1.IPAM{
							MatchLabels: map[string]string{
								"svc.dpu.nvidia.com/pool": "pool1",
							},
						},
					},
				},
				// A host VF that does not exist, like a VF that the host creates only after the DPU is ready. The
				// DPUDeployment and its disruptive upgrades must not wait for it.
				{
					ServiceInterface: &dpuservicev1.ServiceIfc{
						MatchLabels: map[string]string{"vf": missingHostVFName},
					},
				},
			},
		}
		By("Create a DPUServiceInterface for a host VF that does not exist, with the policy Tolerate")
		missingHostVFDPUServiceInterface := &dpuservicev1.DPUServiceInterface{
			ObjectMeta: metav1.ObjectMeta{
				Name:      missingHostVFName,
				Namespace: dpfOperatorSystemNamespace,
				Labels:    CleanupScope.Suite,
			},
		}
		dpuservice.SetDPUServiceInterfaceVF(missingHostVFDPUServiceInterface, dpuservice.TestDPUServiceInterfaceConfig{
			PFIndex: 0,
			// No host of the e2e setups creates this VF: the DPUFlavors set NUM_OF_VFS to at most 46.
			VFIndex: 200,
			Labels:  map[string]string{"vf": missingHostVFName},
		})
		missingHostVFDPUServiceInterface.Spec.Template.Spec.Template.Spec.VF.MissingRepresentorPolicy = dpuservicev1.MissingRepresentorPolicyTolerate
		Expect(client.IgnoreAlreadyExists(input.client.Create(ctx, missingHostVFDPUServiceInterface))).To(Succeed())
	}

	if input.hostOSInitToggle && input.dpuFlavor != nil {
		dpuDeployment.Spec.DPUs.Flavor = ptr.To(createHostOSInitDefaultFlavor(ctx, input).Name)
	}

	// The DPUs deleted above were provisioned with the default bootstrap token. This second
	// provisioning uses a per-DPU ServiceAccount token. PrepareBFB reads the setting from the
	// DPFOperatorConfig on each reconcile, so no controller restart is involved.
	useServiceAccountTokenForDPUAgentBootstrap(ctx, input.client)

	// The DPUDeployment renders a per-DPU DPUFlavor from a template (against each DPUDevice.spec.values) instead of
	// referencing a static DPUFlavor.
	//  DPUSet coverage is transitive: the DPUDeployment generates DPUSets carrying the template.
	if useFlavorTemplate() {
		By("Creating the DPUFlavorTemplate and switching the DPUDeployment to reference it")
		dpuFlavorTemplate := objectFromFile[provisioningv1.DPUFlavorTemplate]("../objects/infrastructure/dpuflavortemplate-physical.yaml")
		dpuFlavorTemplate.SetLabels(CleanupScope.Suite)
		Expect(client.IgnoreAlreadyExists(input.client.Create(ctx, dpuFlavorTemplate))).To(Succeed())
		input.dpuFlavorTemplate = dpuFlavorTemplate

		// The DPUSet controller renders the template at DPU-create time with
		// missingkey=error, so every placeholder the body references must already be in
		// DPUDevice.spec.values. DPUDevices persist across the DPUSet/DPU deletion above,
		// so patch them now, before the DPUDeployment creates its DPUSets.
		PatchDPUDeviceValuesForFlavorTemplate(ctx, input)

		dpuDeployment.Spec.DPUs.Flavor = nil
		dpuDeployment.Spec.DPUs.FlavorTemplate = &dpuFlavorTemplate.Name
	}

	Expect(input.client.Create(ctx, dpuDeployment)).To(Succeed())

	Eventually(func(g Gomega) {
		g.Expect(VerifyDeploymentUnderlyingObjectsCreated(ctx, g, input.client, dpuDeployment)).To(BeTrue())
	}).WithTimeout(180 * time.Second).Should(Succeed())

	serviceInterfaceLabels := map[string]string{}
	if !ocp {
		By("Verify ServiceInterfaceSet is created in DPF clusters")
		Eventually(func(g Gomega) {
			// Get the DPUServiceInterface owned by DPUDeployment
			dpuServiceInterfaceList := &dpuservicev1.DPUServiceInterfaceList{}
			g.Expect(input.client.List(ctx, dpuServiceInterfaceList,
				client.MatchingLabels{
					"svc.dpu.nvidia.com/owned-by-dpudeployment": fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName())})).
				To(Succeed())
			g.Expect(dpuServiceInterfaceList.Items).To(HaveLen(2))
			// getting labels for ServiceInterface check
			serviceInterfaceLabels = dpuServiceInterfaceList.Items[0].Spec.Template.Spec.Template.Labels
		}, time.Second*300, time.Millisecond*250).Should(Succeed())
	}

	if Label(Domain.Scale).MatchesLabelFilter(GinkgoLabelFilter()) {
		// mock-DMS / scale scenario: serviceChains and ServiceInterfaces cannot
		// reach ready state in mock-dms nodes
		return
	}

	if !input.hasDpuNodes() {
		return
	}

	By("Verifying DPUs are provisioned")
	VerifyDPUClusterWithNodes(ctx, ProvisionDPUClustersInput{
		numberOfDPUNodes:    input.numberOfDPUNodes,
		numberOfDPUsPerNode: input.numberOfDPUsPerNode,
		client:              input.client,
		NodeRebootConfigMap: input.nodeRebootConfigMap,
		DPUNodeBMCs:         input.dpuNodeBMCs,
	})

	if !ocp {
		By(fmt.Sprintf("Verify a NodeServiceInterfaces entry is created on %d nodes", input.totalDPUs()))
		Eventually(func(g Gomega) {
			// One NodeServiceInterfaces object per DPU cluster node, and every DPU device is its own node.
			nsiList := &dpuservicev1.NodeServiceInterfacesList{}
			g.Expect(dpuClusterClient[0].List(ctx, nsiList, client.InNamespace(utils.NSIObjectsNamespace))).To(Succeed())
			g.Expect(countNodesWithNSIEntry(nsiList, serviceInterfaceLabels)).To(Equal(input.totalDPUs()))
		}).WithTimeout(15 * time.Minute).WithPolling(time.Second).Should(Succeed())
	}

	By("Verify service pods have the service reference label")
	Eventually(func(g Gomega) {
		for serviceName, svcConfig := range dpuDeployment.Spec.Services {
			dpuSvcConfig := &dpuservicev1.DPUServiceConfiguration{}
			g.Expect(input.client.Get(ctx, client.ObjectKey{Namespace: dpuDeployment.GetNamespace(), Name: svcConfig.ServiceConfiguration}, dpuSvcConfig)).To(Succeed())
			podList := &corev1.PodList{}
			// We currently don't have an in-cluster DPUService that matches the contract for e2e tests, but in theory
			// could do the same check as below for those services.
			if dpuSvcConfig.Spec.ServiceConfiguration.ShouldDeployInCluster() {
				continue
			}

			g.Expect(dpuClusterClient[0].List(ctx, podList,
				client.MatchingLabels{dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: serviceName},
				client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
			g.Expect(podList.Items).To(HaveLen(input.totalDPUs()), "expected %d pods for service %s", input.totalDPUs(), serviceName)
		}
	}).WithTimeout(15 * time.Minute).WithPolling(time.Second).Should(Succeed())
}

func VerifyDPUDeploymentIsReady(ctx context.Context, input DisruptiveUpgradeInput) {
	if input.NumberOfDPUNodes != 2 {
		// Test assumes that there are exactly 2 host nodes to match the DPU cluster
		Skip("Skip test as there are not exactly 2 nodes")
	}
	By("Getting the existing DPUDeployment")
	// Get the DPUDeployment created in ValidateDPUDeploymentFullCreation
	dpuDeployment := &dpuservicev1.DPUDeployment{}
	dpuDeployment.SetName(input.Deployment.Name)
	dpuDeployment.SetNamespace(input.Deployment.Namespace)
	Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())

	By(fmt.Sprintf("Verifying that the dpuDeployment %s is ready", dpuDeployment.GetName()))
	Eventually(func(g Gomega) {
		g.Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())
		g.Expect(conditions.IsTrue(dpuDeployment, conditions.TypeReady)).To(BeTrue())
	}).WithTimeout(15 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())

	verifyMissingHostVFTolerated(ctx, input.client, dpuDeployment)
}

// DisruptiveUpgradeInput describes a test deployment with sequential node
// effects and preinstalled service or service-chain fixtures. These Ginkgo
// scenarios can disrupt workloads. Callers own fixture setup and cleanup.
type DisruptiveUpgradeInput struct {
	// ManagementClient accesses the DPF objects and workload nodes.
	ManagementClient client.Client
	// HostedClient accesses the DPU cluster. It is not used by the in-cluster scenario.
	HostedClient client.Client
	// Deployment identifies the DPUDeployment. Its namespace also scopes the
	// DPF resources and hosted workloads checked by these scenarios.
	Deployment client.ObjectKey
	// ServiceName is the key in the deployment's Services map.
	// ServiceConfiguration is the backing resource name in the same namespace.
	// Neither is needed by the readiness or service-chain scenario.
	ServiceName          string
	ServiceConfiguration string
	// NumberOfDPUNodes and NumberOfDPUsPerNode describe the deployment topology.
	// The scenarios require two DPU-enabled host nodes.
	NumberOfDPUNodes    int
	NumberOfDPUsPerNode int
}

func (input DisruptiveUpgradeInput) totalDPUs() int {
	return input.NumberOfDPUNodes * input.NumberOfDPUsPerNode
}

// ValidateDPUDeploymentDPUServiceDisruptiveUpgradeDrain validates that DPUDeployment disruptive upgrade flow for
// standard DPUService works as expected with node effect drain which is the recommendation for Host Trusted
func ValidateDPUDeploymentDPUServiceDisruptiveUpgradeDrain(ctx context.Context, input DisruptiveUpgradeInput) {
	if input.NumberOfDPUNodes != 2 {
		// Test assumes that there are exactly 2 host nodes to match the DPU cluster
		Skip("Skip test as there are not exactly 2 nodes")
	}

	By("Getting the existing DPUDeployment")
	// Get the DPUDeployment created in ValidateDPUDeploymentFullCreation
	dpuDeployment := &dpuservicev1.DPUDeployment{}
	dpuDeployment.SetName(input.Deployment.Name)
	dpuDeployment.SetNamespace(input.Deployment.Namespace)
	Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())

	By("Getting the DPUServiceConfiguration for example service")
	dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
	dpuServiceConfiguration.SetName(input.ServiceConfiguration)
	dpuServiceConfiguration.SetNamespace(input.Deployment.Namespace)
	Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration), dpuServiceConfiguration)).To(Succeed())

	By("Getting the ServiceID for example service from the DPUService")
	serviceIDForExample := GetServiceIDForDPUDeploymentService(ctx, input.ManagementClient, dpuDeployment, input.ServiceName)

	By("Getting initial pods for example service in DPU cluster")
	var initialPods []corev1.Pod
	Eventually(func(g Gomega) {
		podList := &corev1.PodList{}
		g.Expect(input.HostedClient.List(ctx, podList,
			client.MatchingLabels{"svc.dpu.nvidia.com/service": serviceIDForExample},
			client.InNamespace(input.Deployment.Namespace))).To(Succeed())
		g.Expect(podList.Items).To(HaveLen(input.totalDPUs()))
		initialPods = podList.Items
	}).WithTimeout(30 * time.Second).Should(Succeed())

	By("Getting the mapping between host nodes and pods running on the DPU cluster on a DPU that is part of that node")
	// Get all nodes in the DPU cluster
	dpuClusterNodes := &corev1.NodeList{}
	Expect(input.HostedClient.List(ctx, dpuClusterNodes)).To(Succeed())

	// Create a map from DPU cluster node name to DPUNode name using the DPUNodeNameLabel label
	dpuClusterNodeToHostNodeMap := make(map[string]string)
	for _, node := range dpuClusterNodes.Items {
		// The host name and the dpuNode must match as the dpuNode represents the host node.
		if hostNodeName, ok := node.Labels[provisioningv1.DPUNodeNameLabel]; ok {
			dpuClusterNodeToHostNodeMap[node.Name] = hostNodeName
		}
	}

	// Create a map from host node name to pods running on the DPU cluster
	hostNodeToPodMap := make(map[string]corev1.Pod)
	for _, pod := range initialPods {
		// pod.Spec.NodeName is the name of the node in the DPU cluster
		hostNodeName, ok := dpuClusterNodeToHostNodeMap[pod.Spec.NodeName]
		if !ok {
			continue
		}
		hostNodeToPodMap[hostNodeName] = pod
	}
	Expect(hostNodeToPodMap).To(HaveLen(input.NumberOfDPUNodes), "Expected to find a pod on the DPU for each host node")

	By("Modifying the DPUServiceConfiguration by adding an extra label")
	originalDPUServiceConfiguration := dpuServiceConfiguration.DeepCopy()
	if dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet == nil {
		dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{}
	}
	if dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels == nil {
		dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels = make(map[string]string)
	}
	dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels["test-disruptive-upgrade"] = "true"
	Expect(input.ManagementClient.Patch(ctx, dpuServiceConfiguration, client.MergeFrom(originalDPUServiceConfiguration))).To(Succeed())

	oldServiceIDForExample := serviceIDForExample
	By("Waiting for the new DPUService revision and updating the ServiceID")
	Eventually(func(g Gomega) {
		updatedDPUServiceList := &dpuservicev1.DPUServiceList{}
		g.Expect(input.ManagementClient.List(ctx, updatedDPUServiceList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				dpuservicev1.ParentDPUDeploymentNameLabel:            fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
				dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: input.ServiceName,
			})).To(Succeed())
		g.Expect(updatedDPUServiceList.Items).ToNot(BeEmpty())
		for _, svc := range updatedDPUServiceList.Items {
			if svc.Status.ServiceID != "" && svc.Status.ServiceID != oldServiceIDForExample {
				serviceIDForExample = svc.Status.ServiceID
				return
			}
		}
		g.Expect(false).To(BeTrue(), "New DPUService revision with updated ServiceID not found yet")
	}).WithTimeout(2 * time.Minute).Should(Succeed())

	By("Checking that one of the nodes is drained")
	var drainedHostNode *corev1.Node
	Eventually(func(g Gomega) {
		drainedHostNode = verifySingleNodeDrained(g, ctx, input.ManagementClient, dpuDeployment)
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Checking that the pod running on the DPU which belongs to the drained node is replaced by a new one while the other DPU has its pod intact")
	var newPod *corev1.Pod
	Eventually(func(g Gomega) {
		// During rolling upgrade, drained node has pods with the new ServiceID
		// while non-drained nodes still have pods with the old ServiceID.
		allPods := make([]corev1.Pod, 0, 2)
		for _, sid := range []string{oldServiceIDForExample, serviceIDForExample} {
			podList := &corev1.PodList{}
			g.Expect(input.HostedClient.List(ctx, podList,
				client.MatchingLabels{"svc.dpu.nvidia.com/service": sid},
				client.InNamespace(input.Deployment.Namespace))).To(Succeed())
			allPods = append(allPods, podList.Items...)
		}
		g.Expect(allPods).To(HaveLen(input.totalDPUs()))

		// Verify that the old pod on the DPU correlated with the drained host node is replaced with a new one
		foundOldPodOnDrainedNode := false
		foundNewPodOnDrainedNode := false
		// Verify that DPUs correlated with non-drained host nodes still have their original pods (without the new label)
		foundOldPodOnNonDrainedNode := false
		foundNewPodOnNonDrainedNode := false

		for _, pod := range allPods {
			// Find the host node name that the DPU cluster node is related to
			podHostNodeName, hostExists := dpuClusterNodeToHostNodeMap[pod.Spec.NodeName]
			if !hostExists {
				continue
			}

			// Check if pod has the new label (new pod) or not (old pod)
			_, podHasNewLabel := pod.Labels["test-disruptive-upgrade"]
			podIsOnDrainedNode := podHostNodeName == drainedHostNode.Name

			switch {
			case podIsOnDrainedNode && podHasNewLabel:
				foundNewPodOnDrainedNode = true
				newPod = &pod
			case podIsOnDrainedNode && !podHasNewLabel:
				foundOldPodOnDrainedNode = true
			case !podIsOnDrainedNode && podHasNewLabel:
				foundNewPodOnNonDrainedNode = true
			case !podIsOnDrainedNode && !podHasNewLabel:
				foundOldPodOnNonDrainedNode = true
			}
		}

		// DPU correlated with the drained host node should have new pod, not old pod
		g.Expect(foundOldPodOnDrainedNode).To(BeFalse(), "Old pod without new label should be removed from the DPU correlated with the drained host node")
		g.Expect(foundNewPodOnDrainedNode).To(BeTrue(), "New pod with new label should exist on the DPU correlated with the drained host node")
		// DPUs correlated with non-drained host nodes should have old pods, not new pods
		g.Expect(foundOldPodOnNonDrainedNode).To(BeTrue(), "Old pod without new label should still exist on DPUs correlated with non-drained host nodes")
		g.Expect(foundNewPodOnNonDrainedNode).To(BeFalse(), "New pod with new label should not exist on DPUs correlated with non-drained host nodes yet")
	}).WithTimeout(10 * time.Minute).Should(Succeed())

	By("Check that the drain is not removed until the new pod is ready")
	Eventually(func(g Gomega) {
		// Get the pod to understand if it's ready or not
		gotPod := &corev1.Pod{}
		g.Expect(input.HostedClient.Get(ctx, client.ObjectKeyFromObject(newPod), gotPod)).To(Succeed())

		// Determine whether pod is ready
		isPodReady := false
		for _, condition := range gotPod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				isPodReady = true
				break
			}
		}

		// Get the node to understand if it's tainted or not
		node := &corev1.Node{}
		g.Expect(input.ManagementClient.Get(ctx, client.ObjectKey{Name: drainedHostNode.Name}, node)).To(Succeed())

		// Determine whether node is drained
		isNodeDrained := false
		for _, taint := range node.Spec.Taints {
			if taint.Key == NodeUnschedulableTaintKey && taint.Effect == corev1.TaintEffectNoSchedule {
				isNodeDrained = true
				break
			}
		}

		if isPodReady {
			g.Expect(isNodeDrained).To(BeFalse(), "Drain should be removed from the node when new pod is ready")
		} else {
			g.Expect(isNodeDrained).To(BeTrue(), "Drain should not be removed from the node until new pod is ready")
		}

		// Get out of this loop when the pod finally becomes ready and the node is not drained anymore
		g.Expect(isPodReady).To(BeTrue())
		g.Expect(isNodeDrained).To(BeFalse())
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Verifying that the DPUDeployment becomes ready")
	Eventually(func(g Gomega) {
		g.Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())
		g.Expect(conditions.IsTrue(dpuDeployment, conditions.TypeReady)).To(BeTrue())
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Verifying all pods are running the new configuration")
	Eventually(func(g Gomega) {
		podList := &corev1.PodList{}
		g.Expect(input.HostedClient.List(ctx, podList,
			client.MatchingLabels{"svc.dpu.nvidia.com/service": serviceIDForExample},
			client.InNamespace(input.Deployment.Namespace))).To(Succeed())
		g.Expect(podList.Items).To(HaveLen(input.totalDPUs()))

		// Verify all pods have the new label
		for _, pod := range podList.Items {
			g.Expect(pod.Labels).To(HaveKeyWithValue("test-disruptive-upgrade", "true"))
		}
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	// The disruptive upgrade went through although the host VF of the DPUServiceChain still does not exist.
	verifyMissingHostVFTolerated(ctx, input.client, dpuDeployment)
}

// ValidateDPUDeploymentDPUServiceDisruptiveUpgradeHold validates that DPUDeployment disruptive upgrade flow for
// standard DPUService works as expected with hold node effect which is the recommendation for Zero Trust
func ValidateDPUDeploymentDPUServiceDisruptiveUpgradeHold(ctx context.Context, input DisruptiveUpgradeInput) {
	if input.NumberOfDPUNodes != 2 {
		// Test assumes that there are exactly 2 DPUNodes
		Skip("Skip test as there are not exactly 2 DPUNodes")
	}

	By("Getting the existing DPUDeployment")
	// Get the DPUDeployment created in ValidateDPUDeploymentFullCreation
	dpuDeployment := &dpuservicev1.DPUDeployment{}
	dpuDeployment.SetName(input.Deployment.Name)
	dpuDeployment.SetNamespace(input.Deployment.Namespace)
	Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())

	By("Getting the DPUServiceConfiguration for example service")
	dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
	dpuServiceConfiguration.SetName(input.ServiceConfiguration)
	dpuServiceConfiguration.SetNamespace(input.Deployment.Namespace)
	Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration), dpuServiceConfiguration)).To(Succeed())

	By("Getting the ServiceID for example service from the DPUService")
	serviceIDForExample := GetServiceIDForDPUDeploymentService(ctx, input.ManagementClient, dpuDeployment, input.ServiceName)

	By("Getting the mapping between DPUs and DPUNodes")
	// Get all DPUs in the system
	dpuList := &provisioningv1.DPUList{}
	Expect(input.ManagementClient.List(ctx, dpuList, client.InNamespace(input.Deployment.Namespace))).To(Succeed())

	// Create a map from DPU name to DPUNode name
	dpuToDPUNodeMap := make(map[string]string)
	for _, dpu := range dpuList.Items {
		dpuToDPUNodeMap[dpu.Name] = dpu.Spec.DPUNodeName
	}

	By("Modifying the DPUServiceConfiguration by adding an extra label")
	originalDPUServiceConfiguration := dpuServiceConfiguration.DeepCopy()
	if dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet == nil {
		dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{}
	}
	if dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels == nil {
		dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels = make(map[string]string)
	}
	dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels["test-disruptive-upgrade-zt"] = "true"
	Expect(input.ManagementClient.Patch(ctx, dpuServiceConfiguration, client.MergeFrom(originalDPUServiceConfiguration))).To(Succeed())

	oldServiceIDForExample := serviceIDForExample
	By("Waiting for the new DPUService revision and updating the ServiceID")
	Eventually(func(g Gomega) {
		updatedDPUServiceList := &dpuservicev1.DPUServiceList{}
		g.Expect(input.ManagementClient.List(ctx, updatedDPUServiceList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				dpuservicev1.ParentDPUDeploymentNameLabel:            fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
				dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: input.ServiceName,
			})).To(Succeed())
		g.Expect(updatedDPUServiceList.Items).ToNot(BeEmpty())
		for _, svc := range updatedDPUServiceList.Items {
			if svc.Status.ServiceID != "" && svc.Status.ServiceID != oldServiceIDForExample {
				serviceIDForExample = svc.Status.ServiceID
				return
			}
		}
		g.Expect(false).To(BeTrue(), "New DPUService revision with updated ServiceID not found yet")
	}).WithTimeout(2 * time.Minute).Should(Succeed())

	By("Checking that DPUNodeMaintenance is created with hold annotation set to true")
	var dpuUnderNodeEffect string
	var inProgressDPUNodeMaintenance *provisioningv1.DPUNodeMaintenance
	Eventually(func(g Gomega) {
		// Get all DPUNodeMaintenance objects
		dpuNodeMaintenanceList := &provisioningv1.DPUNodeMaintenanceList{}
		g.Expect(input.ManagementClient.List(ctx, dpuNodeMaintenanceList, client.InNamespace(input.Deployment.Namespace))).To(Succeed())

		// Find the DPUNodeMaintenance with hold annotation set to "true"
		for i, dpuNodeMaintenance := range dpuNodeMaintenanceList.Items {
			if isDPUNodeMaintenanceOnHold(&dpuNodeMaintenanceList.Items[i]) {
				// Verify this DPUNode is targeted by our DPUDeployment
				// Intentionally using deprecated field, e2e tests will be updated once we have removed the deprecated field. Unit
				// tests cover the new field, e2e tests cover the old field since there is no more unit test coverage for the deprecated field.
				//nolint:staticcheck
				labelSelectorForNodes, err := utils.LabelSelectorAsSelector(dpuDeployment.Spec.DPUs.DPUSets[0].NodeSelector)
				g.Expect(err).ToNot(HaveOccurred())

				dpuNode := &provisioningv1.DPUNode{}
				err = input.ManagementClient.Get(ctx, client.ObjectKey{Name: dpuNodeMaintenance.Spec.DPUNodeName, Namespace: dpuNodeMaintenance.Namespace}, dpuNode)
				if err == nil && labelSelectorForNodes.Matches(labels.Set(dpuNode.Labels)) {
					dpuUnderNodeEffect = dpuNodeMaintenance.Spec.DPUNodeName
					inProgressDPUNodeMaintenance = &dpuNodeMaintenanceList.Items[i]
					break
				}
			}
		}
		g.Expect(dpuUnderNodeEffect).ToNot(BeEmpty(), "At least one DPUNode should have DPUNodeMaintenance with hold annotation set to true")
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Verifying pods are NOT updated while hold annotation is true")
	Consistently(func(g Gomega) {
		podList := &corev1.PodList{}
		g.Expect(input.HostedClient.List(ctx, podList,
			client.MatchingLabels{"svc.dpu.nvidia.com/service": oldServiceIDForExample},
			client.InNamespace(input.Deployment.Namespace))).To(Succeed())

		// Verify no pods have the new label yet (update hasn't started)
		for _, pod := range podList.Items {
			_, hasNewLabel := pod.Labels["test-disruptive-upgrade-zt"]
			g.Expect(hasNewLabel).To(BeFalse(), "Pods should not be updated while hold annotation is true")
		}
	}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Succeed())

	By("Simulating user action: setting hold annotation to false to allow update")
	Eventually(releaseDPUNodeMaintenanceHold).WithArguments(ctx, input.ManagementClient, inProgressDPUNodeMaintenance).WithTimeout(30 * time.Second).Should(Succeed())

	By("Checking that the pod on the DPU belonging to the DPUNode under node effect is now updated")
	var newPod *corev1.Pod
	Eventually(func(g Gomega) {
		// During rolling upgrade, the DPU under node effect has pods with the new ServiceID
		// while other DPUs still have pods with the old ServiceID.
		allPods := make([]corev1.Pod, 0, 2)
		for _, sid := range []string{oldServiceIDForExample, serviceIDForExample} {
			podList := &corev1.PodList{}
			g.Expect(input.HostedClient.List(ctx, podList,
				client.MatchingLabels{"svc.dpu.nvidia.com/service": sid},
				client.InNamespace(input.Deployment.Namespace))).To(Succeed())
			allPods = append(allPods, podList.Items...)
		}
		g.Expect(allPods).To(HaveLen(input.totalDPUs()))

		// Track pods on DPU belonging to DPUNode under node effect (should transition from old to new)
		foundOldPodOnDPUUnderNodeEffect := false
		foundNewPodOnDPUUnderNodeEffect := false
		// Track pods on DPUs not under node effect (should remain old, not yet upgraded)
		foundOldPodOnDPUNotUnderNodeEffect := false
		foundNewPodOnDPUNotUnderNodeEffect := false

		for _, pod := range allPods {
			// Find the DPUNode that this pod belongs to
			dpuName := pod.Spec.NodeName
			podDPUNodeName, dpuNodeExists := dpuToDPUNodeMap[dpuName]
			g.Expect(dpuNodeExists).To(BeTrue())

			// Check if pod has the new label (new pod) or not (old pod)
			_, podHasNewLabel := pod.Labels["test-disruptive-upgrade-zt"]
			podIsOnDPUNodeUnderNodeEffect := podDPUNodeName == dpuUnderNodeEffect

			switch {
			case podIsOnDPUNodeUnderNodeEffect && podHasNewLabel:
				foundNewPodOnDPUUnderNodeEffect = true
				newPod = &pod
			case podIsOnDPUNodeUnderNodeEffect && !podHasNewLabel:
				foundOldPodOnDPUUnderNodeEffect = true
			case !podIsOnDPUNodeUnderNodeEffect && podHasNewLabel:
				foundNewPodOnDPUNotUnderNodeEffect = true
			case !podIsOnDPUNodeUnderNodeEffect && !podHasNewLabel:
				foundOldPodOnDPUNotUnderNodeEffect = true
			}
		}

		// DPUNode under node effect should have new pod, not old pod
		g.Expect(foundOldPodOnDPUUnderNodeEffect).To(BeFalse(), "Old pod without new label should be removed from DPU belonging to DPUNode under node effect")
		g.Expect(foundNewPodOnDPUUnderNodeEffect).To(BeTrue(), "New pod with new label should exist on DPU belonging to DPUNode under node effect")
		// DPUNodes not under node effect should have old pods, not new pods
		g.Expect(foundOldPodOnDPUNotUnderNodeEffect).To(BeTrue(), "Old pod without new label should still exist on DPUs belonging to DPUNodes not under node effect")
		g.Expect(foundNewPodOnDPUNotUnderNodeEffect).To(BeFalse(), "New pod with new label should not exist on DPUs belonging to DPUNodes not under node effect yet")
	}).WithTimeout(10 * time.Minute).Should(Succeed())

	By("Verifying the new pod becomes ready on the DPUNode under node effect")
	Eventually(func(g Gomega) {
		gotPod := &corev1.Pod{}
		g.Expect(input.HostedClient.Get(ctx, client.ObjectKeyFromObject(newPod), gotPod)).To(Succeed())

		// Verify pod is ready
		isPodReady := false
		for _, condition := range gotPod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				isPodReady = true
				break
			}
		}
		g.Expect(isPodReady).To(BeTrue(), "New pod should become ready after hold annotation was set to false")
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Verifying the DPU(s) for the updated DPUNode become ready")
	Eventually(func(g Gomega) {
		dpus := &provisioningv1.DPUList{}
		g.Expect(input.ManagementClient.List(ctx, dpus, client.InNamespace(input.Deployment.Namespace))).To(Succeed())

		// Find the DPU(s) belonging to the DPUNode that was updated and verify they're ready
		foundDPU := false
		for _, dpu := range dpus.Items {
			if dpu.Spec.DPUNodeName == dpuUnderNodeEffect {
				foundDPU = true
				g.Expect(dpu.Status.Phase).To(Equal(provisioningv1.DPUReady),
					fmt.Sprintf("DPU %s should be ready after pod is ready", dpu.Name))
			}
		}
		g.Expect(foundDPU).To(BeTrue(), "Should find one DPU that is ready for the DPUNode")
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Finding and releasing the next DPUNode with hold annotation to complete the upgrade")
	// Since MaxUnavailableDPUNodes=1, the next node should now have a dpuNodeMaintenance with hold=true
	var secondMaintenanceWithHold *provisioningv1.DPUNodeMaintenance
	Eventually(func(g Gomega) {
		dpuNodeMaintenanceList := &provisioningv1.DPUNodeMaintenanceList{}
		g.Expect(input.ManagementClient.List(ctx, dpuNodeMaintenanceList, client.InNamespace(input.Deployment.Namespace))).To(Succeed())
		// We expect only a single DPUNodeMaintenance left
		g.Expect(dpuNodeMaintenanceList.Items).To(HaveLen(1))

		if isDPUNodeMaintenanceOnHold(&dpuNodeMaintenanceList.Items[0]) {
			secondMaintenanceWithHold = &dpuNodeMaintenanceList.Items[0]
		}
		g.Expect(secondMaintenanceWithHold).ToNot(BeNil(), "Second DPUNode should have DPUNodeMaintenance with hold annotation set to true")
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Simulating user action: Setting hold annotation to false on the second DPUNode")
	Eventually(releaseDPUNodeMaintenanceHold).WithArguments(ctx, input.ManagementClient, secondMaintenanceWithHold).WithTimeout(30 * time.Second).Should(Succeed())

	By("Verifying that the DPUDeployment becomes ready")
	Eventually(func(g Gomega) {
		g.Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())
		g.Expect(conditions.IsTrue(dpuDeployment, conditions.TypeReady)).To(BeTrue())
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Verifying all pods are running the new configuration")
	Eventually(func(g Gomega) {
		podList := &corev1.PodList{}
		g.Expect(input.HostedClient.List(ctx, podList,
			client.MatchingLabels{"svc.dpu.nvidia.com/service": serviceIDForExample},
			client.InNamespace(input.Deployment.Namespace))).To(Succeed())
		g.Expect(podList.Items).To(HaveLen(input.totalDPUs()))

		// Verify all pods have the new label
		for _, pod := range podList.Items {
			g.Expect(pod.Labels).To(HaveKeyWithValue("test-disruptive-upgrade-zt", "true"))
		}
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Verifying that all DPUs are ready")
	Eventually(func(g Gomega) {
		dpus := &provisioningv1.DPUList{}
		g.Expect(input.ManagementClient.List(ctx, dpus, client.InNamespace(input.Deployment.Namespace))).To(Succeed())

		readyDPUs := 0
		for _, dpu := range dpus.Items {
			if dpu.Status.Phase == provisioningv1.DPUReady {
				readyDPUs++
			}
		}

		g.Expect(readyDPUs).To(Equal(input.totalDPUs()),
			fmt.Sprintf("expected all %d DPUs to be ready, but only %d are ready",
				input.totalDPUs(), readyDPUs))
	}).WithTimeout(5 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())

	// The disruptive upgrade went through although the host VF of the DPUServiceChain still does not exist.
	verifyMissingHostVFTolerated(ctx, input.client, dpuDeployment)
}

// ValidateDPUDeploymentDPUServiceDisruptiveUpgradeBadConfigurationAndBack validates that DPUDeployment disruptive upgrade flow
// for standard DPUService behaves correctly when a bad configuration is deployed (causing the pod to be stuck in
// CrashLoopBackOff). It validates that only one host node is drained, the DPU is stuck in Node Effect Removal
// for 1 minute, and that reverting to the original configuration recovers the DPU. The other DPU should not be
// drained at any point.
func ValidateDPUDeploymentDPUServiceDisruptiveUpgradeBadConfigurationAndBack(ctx context.Context, input DisruptiveUpgradeInput) {
	if input.NumberOfDPUNodes != 2 {
		// Test assumes that there are exactly 2 host nodes to match the DPU cluster
		Skip("Skip test as there are not exactly 2 nodes")
	}

	By("Getting the existing DPUDeployment")
	// Get the DPUDeployment created in ValidateDPUDeploymentFullCreation
	dpuDeployment := &dpuservicev1.DPUDeployment{}
	dpuDeployment.SetName(input.Deployment.Name)
	dpuDeployment.SetNamespace(input.Deployment.Namespace)
	Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())

	By("Getting the DPUServiceConfiguration for example service")
	dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
	dpuServiceConfiguration.SetName(input.ServiceConfiguration)
	dpuServiceConfiguration.SetNamespace(input.Deployment.Namespace)
	Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration), dpuServiceConfiguration)).To(Succeed())

	By("Getting the ServiceID for example service from the DPUService")
	serviceIDForExample := GetServiceIDForDPUDeploymentService(ctx, input.ManagementClient, dpuDeployment, input.ServiceName)

	By("Getting initial pods for example service in DPU cluster")
	var initialPods []corev1.Pod
	Eventually(func(g Gomega) {
		podList := &corev1.PodList{}
		g.Expect(input.HostedClient.List(ctx, podList,
			client.MatchingLabels{"svc.dpu.nvidia.com/service": serviceIDForExample},
			client.InNamespace(input.Deployment.Namespace))).To(Succeed())
		g.Expect(podList.Items).To(HaveLen(input.totalDPUs()))
		initialPods = podList.Items
	}).WithTimeout(30 * time.Second).Should(Succeed())

	By("Getting the mapping between host nodes and pods running on the DPU cluster on a DPU that is part of that node")
	// Get all nodes in the DPU cluster
	dpuClusterNodes := &corev1.NodeList{}
	Expect(input.HostedClient.List(ctx, dpuClusterNodes)).To(Succeed())

	// Create a map from DPU cluster node name to host node name using the DPUNodeNameLabel label
	dpuClusterNodeToHostNodeMap := make(map[string]string)
	for _, node := range dpuClusterNodes.Items {
		if hostNodeName, ok := node.Labels[provisioningv1.DPUNodeNameLabel]; ok {
			dpuClusterNodeToHostNodeMap[node.Name] = hostNodeName
		}
	}

	// Create a map from host node name to the pod running on the DPU that belongs to that host node
	hostNodeToPodMap := make(map[string]corev1.Pod)
	for _, pod := range initialPods {
		hostNodeName, ok := dpuClusterNodeToHostNodeMap[pod.Spec.NodeName]
		if !ok {
			continue
		}
		hostNodeToPodMap[hostNodeName] = pod
	}
	Expect(hostNodeToPodMap).To(HaveLen(input.NumberOfDPUNodes), "Expected to find a pod on the DPU for each host node")

	By("Modifying the DPUServiceConfiguration with a bad image to trigger a failing disruptive upgrade")
	originalDPUServiceConfiguration := dpuServiceConfiguration.DeepCopy()
	dpuServiceConfiguration.Spec.ServiceConfiguration.HelmChart.Values = &machineryruntime.RawExtension{
		Raw: []byte(`{"image": {"repository": "invalid-image-does-not-exist", "tag": "invalid-tag-for-testing"}}`),
	}
	Expect(input.ManagementClient.Patch(ctx, dpuServiceConfiguration, client.MergeFrom(originalDPUServiceConfiguration))).To(Succeed())

	oldServiceIDForExample := serviceIDForExample
	By("Waiting for the new DPUService revision with the bad image and updating the ServiceID")
	Eventually(func(g Gomega) {
		dpuServiceList := &dpuservicev1.DPUServiceList{}
		g.Expect(input.ManagementClient.List(ctx, dpuServiceList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				dpuservicev1.ParentDPUDeploymentNameLabel:            fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
				dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: input.ServiceName,
			})).To(Succeed())
		g.Expect(dpuServiceList.Items).ToNot(BeEmpty())
		for _, svc := range dpuServiceList.Items {
			if svc.Status.ServiceID != "" && svc.Status.ServiceID != oldServiceIDForExample {
				serviceIDForExample = svc.Status.ServiceID
				return
			}
		}
		g.Expect(false).To(BeTrue(), "New DPUService revision with updated ServiceID not found yet")
	}).WithTimeout(2 * time.Minute).Should(Succeed())

	By("Checking that one of the nodes is drained")
	var drainedHostNode *corev1.Node
	Eventually(func(g Gomega) {
		drainedHostNode = verifySingleNodeDrained(g, ctx, input.ManagementClient, dpuDeployment)
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	parentLabel := fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)

	// checkStuckState validates that the DPU is in node effect removal phase, the new pod is not ready, the
	// requestor is not removed from the DPUNodeMaintenance, the drained node remains drained, and no other node is drained.
	checkStuckState := func(g Gomega) {
		// Verify that the DPU for the node that is drained is in Node Effect Removal state
		verifyDPUInNodeEffectRemoval(g, ctx, input.ManagementClient, input.Deployment.Namespace, drainedHostNode.Name)

		// Verify that the pod from the new service is deployed and not ready.
		// Capture the new pod's DPUService name label at the same time for the requestor check below.
		podList := &corev1.PodList{}
		g.Expect(input.HostedClient.List(ctx, podList,
			client.MatchingLabels{"svc.dpu.nvidia.com/service": serviceIDForExample},
			client.InNamespace(input.Deployment.Namespace))).To(Succeed())
		foundNewPod := false
		for _, pod := range podList.Items {
			podHostNodeName := dpuClusterNodeToHostNodeMap[pod.Spec.NodeName]
			if podHostNodeName != drainedHostNode.Name {
				continue
			}
			// Only act on the new pod (different UID from the initial pod)
			initialPod, exists := hostNodeToPodMap[podHostNodeName]
			if exists && pod.UID == initialPod.UID {
				continue
			}
			foundNewPod = true
			for _, condition := range pod.Status.Conditions {
				if condition.Type == corev1.PodReady {
					g.Expect(condition.Status).ToNot(Equal(corev1.ConditionTrue),
						fmt.Sprintf("Pod %s/%s with bad image should not become ready", pod.Namespace, pod.Name))
				}
			}
		}
		g.Expect(foundNewPod).To(BeTrue(), "Expected to find a new pod on the DPU correlated with the drained host node for the bad image service")

		// Identify the new DPUService by its service ID.
		dpuServiceList := &dpuservicev1.DPUServiceList{}
		g.Expect(input.ManagementClient.List(ctx, dpuServiceList,
			client.InNamespace(input.Deployment.Namespace),
			client.MatchingLabels{
				dpuservicev1.ParentDPUDeploymentNameLabel:            parentLabel,
				dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: input.ServiceName,
			})).To(Succeed())
		var newDPUServiceName string
		for _, dpuService := range dpuServiceList.Items {
			if dpuService.Status.ServiceID == serviceIDForExample {
				newDPUServiceName = dpuService.Name
				break
			}
		}
		g.Expect(newDPUServiceName).ToNot(BeEmpty(), "Should find a DPUService with the bad image in its helm values")

		// Verify the DPUNodeMaintenance has the DPUService requestor for the modified service.
		// The requestor format is: "{namespace}_{dpudeploymentname}_{dpuservicename}"
		expectedRequestor := fmt.Sprintf("%s_%s_%s", dpuDeployment.Namespace, dpuDeployment.Name, newDPUServiceName)

		// Verify that the DPUNodeMaintenance has the expected requestor
		verifyDPUNodeMaintenanceHasRequestor(g, ctx, input.ManagementClient, input.Deployment.Namespace, drainedHostNode.Name, expectedRequestor)

		// Verify that drainedHostNode remains drained and is the only drained node.
		g.Expect(verifySingleNodeDrained(g, ctx, input.ManagementClient, dpuDeployment).Name).To(Equal(drainedHostNode.Name),
			"The same node should remain drained")
	}

	By("Waiting for the DPU to enter the Node Effect Removal phase with the new pod crashing, DPUNodeMaintenance requestor in place, drained node still drained, and no other node drained")
	Eventually(checkStuckState).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Validating that the DPU remains stuck in Node Effect Removal for 1 minute")
	Consistently(checkStuckState).WithTimeout(1 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())

	By("Validating that the pod on the other DPU remained intact")
	allPods := make([]corev1.Pod, 0, 2)
	for _, sid := range []string{oldServiceIDForExample, serviceIDForExample} {
		podList := &corev1.PodList{}
		Expect(input.HostedClient.List(ctx, podList,
			client.MatchingLabels{"svc.dpu.nvidia.com/service": sid},
			client.InNamespace(input.Deployment.Namespace))).To(Succeed())
		allPods = append(allPods, podList.Items...)
	}
	Expect(allPods).To(HaveLen(input.totalDPUs()), "Expected to find a pod in each DPU")
	foundIntactPod := false
	for _, pod := range allPods {
		podHostNodeName := dpuClusterNodeToHostNodeMap[pod.Spec.NodeName]
		if podHostNodeName == drainedHostNode.Name {
			continue
		}
		foundIntactPod = true
		initialPod, exists := hostNodeToPodMap[podHostNodeName]
		Expect(exists).To(BeTrue(), fmt.Sprintf("Pod on node %s should have an initial pod in the map", podHostNodeName))
		Expect(pod.UID).To(Equal(initialPod.UID),
			fmt.Sprintf("Pod on the DPU correlated with non-drained host node %s should not have been replaced during the stuck period", podHostNodeName))
	}
	Expect(foundIntactPod).To(BeTrue(), "Expected to find the intact pod on the DPU correlated with the non-drained host node")

	By("Reverting the DPUServiceConfiguration to the original to fix the bad image")
	Eventually(func(g Gomega) {
		g.Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration), dpuServiceConfiguration)).To(Succeed())
		resetConfig := dpuServiceConfiguration.DeepCopy()
		resetConfig.Spec = originalDPUServiceConfiguration.Spec
		g.Expect(input.ManagementClient.Patch(ctx, resetConfig, client.MergeFrom(dpuServiceConfiguration))).To(Succeed())
	}).WithTimeout(30 * time.Second).Should(Succeed())

	By("Verifying that the drained node gets its drain removed")
	Eventually(func(g Gomega) {
		verifyNodeDrainRemoved(g, ctx, input.ManagementClient, drainedHostNode)
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Verifying that the DPUDeployment becomes ready")
	Eventually(func(g Gomega) {
		g.Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())
		g.Expect(conditions.IsTrue(dpuDeployment, conditions.TypeReady)).To(BeTrue())
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Getting the ServiceID for the reverted DPUService")
	Eventually(func(g Gomega) {
		dpuServiceList := &dpuservicev1.DPUServiceList{}
		g.Expect(input.ManagementClient.List(ctx, dpuServiceList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				dpuservicev1.ParentDPUDeploymentNameLabel:            fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
				dpuservicev1.ServiceReferenceInDPUDeploymentLabelKey: input.ServiceName,
			})).To(Succeed())
		g.Expect(dpuServiceList.Items).To(HaveLen(1))
		g.Expect(dpuServiceList.Items[0].Status.ServiceID).ToNot(BeEmpty())
		g.Expect(dpuServiceList.Items[0].Status.ServiceID).ToNot(Equal(serviceIDForExample))
		serviceIDForExample = dpuServiceList.Items[0].Status.ServiceID
	}).WithTimeout(30 * time.Second).Should(Succeed())

	By("Verifying that the new pod on the DPU of the drained host has the new pod and is ready and that the other DPU has its pod remain intact")
	Eventually(func(g Gomega) {
		recoveredPodList := &corev1.PodList{}
		g.Expect(input.HostedClient.List(ctx, recoveredPodList,
			client.MatchingLabels{"svc.dpu.nvidia.com/service": serviceIDForExample},
			client.InNamespace(input.Deployment.Namespace))).To(Succeed())
		g.Expect(recoveredPodList.Items).To(HaveLen(input.totalDPUs()), "Expected to find a pod in each DPU")
		foundNewReadyPod := false
		foundIntactPod := false
		for _, pod := range recoveredPodList.Items {
			podHostNodeName := dpuClusterNodeToHostNodeMap[pod.Spec.NodeName]
			if podHostNodeName == drainedHostNode.Name {
				// The new pod on the DPU correlated with the previously drained host node should now be ready
				foundNewReadyPod = true
				podReady := false
				for _, condition := range pod.Status.Conditions {
					if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
						podReady = true
					}
				}
				g.Expect(podReady).To(BeTrue(),
					fmt.Sprintf("Pod %s/%s on the DPU correlated with the previously drained host node should be ready after revert", pod.Namespace, pod.Name))
			} else {
				// The pod on the DPU correlated with the non-drained host node should remain the original pod
				foundIntactPod = true
				initialPod, exists := hostNodeToPodMap[podHostNodeName]
				g.Expect(exists).To(BeTrue(), fmt.Sprintf("Pod on node %s should have an initial pod in the map", podHostNodeName))
				g.Expect(pod.UID).To(Equal(initialPod.UID),
					fmt.Sprintf("Pod on the DPU correlated with non-drained host node %s should not have been replaced", podHostNodeName))
			}
		}
		g.Expect(foundNewReadyPod).To(BeTrue(), "Expected to find the new ready pod on the DPU correlated with the previously drained host node")
		g.Expect(foundIntactPod).To(BeTrue(), "Expected to find the intact pod on the DPU correlated with the non-drained host node")
	}).WithTimeout(15 * time.Minute).Should(Succeed())
}

// ValidateDPUDeploymentInClusterDPUServiceDisruptiveUpgrade validates that DPUDeployment disruptive upgrade flow for
// in-cluster DPUServices works as expected
func ValidateDPUDeploymentInClusterDPUServiceDisruptiveUpgrade(ctx context.Context, input DisruptiveUpgradeInput) {
	if input.NumberOfDPUNodes != 2 {
		// Test assumes that there are exactly 2 host nodes to match the DPU cluster
		Skip("Skip test as there are not exactly 2 nodes")
	}

	By("Getting the existing DPUDeployment")
	dpuDeployment := &dpuservicev1.DPUDeployment{}
	dpuDeployment.SetName(input.Deployment.Name)
	dpuDeployment.SetNamespace(input.Deployment.Namespace)
	Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())

	parentLabel := fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)

	By("Getting the dpuServiceConfiguration for in-cluster service")
	dpuServiceConfiguration := &dpuservicev1.DPUServiceConfiguration{}
	dpuServiceConfiguration.SetName(input.ServiceConfiguration)
	dpuServiceConfiguration.SetNamespace(input.Deployment.Namespace)
	Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuServiceConfiguration), dpuServiceConfiguration)).To(Succeed())

	dpuDeploymentKey := client.ObjectKeyFromObject(dpuDeployment)
	expectedVersionKey := fmt.Sprintf("%s-%s", "svc.dpu.nvidia.com/dpuservice-in-cluster-version", digest.Short(digest.FromObjects(dpuDeploymentKey, input.ServiceName), 10))

	By("Getting the in-cluster DPUService")
	dpuServiceList := &dpuservicev1.DPUServiceList{}
	Expect(input.ManagementClient.List(ctx, dpuServiceList,
		client.InNamespace(dpuDeployment.Namespace),
		client.MatchingLabels{dpuservicev1.ParentDPUDeploymentNameLabel: parentLabel},
	)).To(Succeed())

	inClusterServices := getInClusterDPUServices(dpuServiceList.Items)
	Expect(inClusterServices).To(HaveLen(1))

	originalInClusterService := inClusterServices[0].DeepCopy()

	By("Getting the target nodes")
	nodesInfo := getTargetNodesAndDPUNodeNames(ctx, input.ManagementClient, dpuDeployment)

	By("Verifying that the in-cluster service is deployed")
	Eventually(func(g Gomega) {
		allNodes := &corev1.NodeList{}
		g.Expect(input.ManagementClient.List(ctx, allNodes)).To(Succeed())

		nodesWithLabel := make(map[string]struct{})
		for _, node := range allNodes.Items {
			val, ok := node.Labels[expectedVersionKey]
			if !ok {
				continue
			}
			g.Expect(val).To(Equal(originalInClusterService.Name), fmt.Sprintf("unexpected label value on node %s", node.Name))
			nodesWithLabel[node.Name] = struct{}{}
			g.Expect(nodesInfo.targetNodes).To(HaveKey(node.Name), fmt.Sprintf("node %s should not carry in-cluster label", node.Name))
		}

		g.Expect(nodesWithLabel).To(HaveLen(len(nodesInfo.targetNodes)), "expected number of nodes with label to match targeted nodes")
	}).WithTimeout(15 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())

	By("Capturing old pod UIDs before update")
	oldPodUIDs := captureOldPodUIDs(ctx, input.ManagementClient, dpuDeployment.Namespace, originalInClusterService.Name)

	By("Capturing initial NodeEffect condition times from DPUs before update")
	initialNodeEffectStates := captureInitialNodeEffectStates(ctx, input.ManagementClient, input.Deployment.Namespace, nodesInfo.dpuNodeNames)

	By("Updating the dpuServiceConfiguration by adding an extra label to trigger disruptive upgrade")
	originalDPUServiceConfiguration := dpuServiceConfiguration.DeepCopy()
	if dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet == nil {
		dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet = &dpuservicev1.DPUServiceConfigurationServiceDaemonSetValues{}
	}
	if dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels == nil {
		dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels = make(map[string]string)
	}
	dpuServiceConfiguration.Spec.ServiceConfiguration.ServiceDaemonSet.Labels["test-disruptive-upgrade"] = "true"
	Expect(input.ManagementClient.Patch(ctx, dpuServiceConfiguration, client.MergeFrom(originalDPUServiceConfiguration))).To(Succeed())

	By("Verifying that a new DPUService is created")
	newInClusterService := waitForNewInClusterDPUService(ctx, input.ManagementClient, dpuDeployment.Namespace, parentLabel, originalInClusterService.Name)

	By("Verifying that all target DPUs went through dpuNodeMaintenance (NodeEffectReady completed and NodeEffectRemoved)")
	verifyDPUsCompletedMaintenance(ctx, input.ManagementClient, input.Deployment.Namespace, nodesInfo.dpuNodeNames, initialNodeEffectStates)

	By("Verifying that pods were recreated")
	verifyPodsRecreated(ctx, input.ManagementClient, dpuDeployment.Namespace, newInClusterService.Name, oldPodUIDs)

	By("Verifying that the DPUDeployment becomes ready")
	Eventually(func(g Gomega) {
		g.Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())
		g.Expect(conditions.IsTrue(dpuDeployment, conditions.TypeReady)).To(BeTrue())
	}).WithTimeout(15 * time.Minute).Should(Succeed())
}

// ValidateDPUDeploymentDPUServiceChainDisruptiveUpgradeDrain validates that DPUDeployment disruptive upgrade flow for
// DPUServiceChain works as expected with drain node effect which is the recommendation for Host Trusted
func ValidateDPUDeploymentDPUServiceChainDisruptiveUpgradeDrain(ctx context.Context, input DisruptiveUpgradeInput) {
	if input.NumberOfDPUNodes != 2 {
		// Test assumes that there are exactly 2 host nodes to match the DPU cluster
		Skip("Skip test as there are not exactly 2 nodes")
	}

	By("Getting the existing DPUDeployment")
	// Get the DPUDeployment created in ValidateDPUDeploymentFullCreation
	dpuDeployment := &dpuservicev1.DPUDeployment{}
	dpuDeployment.SetName(input.Deployment.Name)
	dpuDeployment.SetNamespace(input.Deployment.Namespace)
	Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())

	By("Getting initial ServiceChains in DPU cluster")
	var initialServiceChains []dpuservicev1.ServiceChain
	Eventually(func(g Gomega) {
		serviceChainList := &dpuservicev1.ServiceChainList{}
		g.Expect(input.HostedClient.List(ctx, serviceChainList,
			client.InNamespace(input.Deployment.Namespace))).To(Succeed())
		g.Expect(serviceChainList.Items).To(HaveLen(input.totalDPUs()))
		initialServiceChains = serviceChainList.Items
	}).WithTimeout(30 * time.Second).Should(Succeed())

	By("Getting the mapping between host nodes and ServiceChains existing in the DPU cluster on a DPU that is part of that node")
	// Get all DPUs in the system
	dpuList := &provisioningv1.DPUList{}
	Expect(input.ManagementClient.List(ctx, dpuList, client.InNamespace(input.Deployment.Namespace))).To(Succeed())

	// Get all DPUNodes in the system
	dpuNodeList := &provisioningv1.DPUNodeList{}
	Expect(input.ManagementClient.List(ctx, dpuNodeList, client.InNamespace(input.Deployment.Namespace))).To(Succeed())

	// Create a map from DPUNode name to host node name (via KubeNodeRef)
	dpuNodeToHostNodeMap := make(map[string]string)
	for _, dpuNode := range dpuNodeList.Items {
		if dpuNode.Status.KubeNodeRef != nil {
			dpuNodeToHostNodeMap[dpuNode.Name] = *dpuNode.Status.KubeNodeRef
		}
	}

	// Create a map from DPU name to DPUNode name
	dpuToDPUNodeMap := make(map[string]string)
	for _, dpu := range dpuList.Items {
		dpuToDPUNodeMap[dpu.Name] = dpu.Spec.DPUNodeName
	}

	// Create a map from host node name to ServiceChains running on the DPU cluster
	// The node name in the ServiceChain spec is the same as the DPU object name
	hostNodeToServiceChainMap := make(map[string]dpuservicev1.ServiceChain)
	for _, serviceChain := range initialServiceChains {
		Expect(serviceChain.Spec.Node).ToNot(BeNil())
		dpuNodeName, ok := dpuToDPUNodeMap[*serviceChain.Spec.Node]
		if !ok {
			continue
		}
		hostNodeName, ok := dpuNodeToHostNodeMap[dpuNodeName]
		if !ok {
			continue
		}
		hostNodeToServiceChainMap[hostNodeName] = serviceChain
	}
	Expect(hostNodeToServiceChainMap).To(HaveLen(input.NumberOfDPUNodes), "Expected to find a ServiceChain for each host node")

	By("Modifying the DPUDeployment ServiceChains by changing ServiceMTU")
	originalDPUDeployment := dpuDeployment.DeepCopy()
	// Change the ServiceMTU to trigger a disruptive upgrade
	dpuDeployment.Spec.ServiceChains.Switches[0].ServiceMTU = ptr.To(testMTUValue)
	Expect(input.ManagementClient.Patch(ctx, dpuDeployment, client.MergeFrom(originalDPUDeployment))).To(Succeed())

	By("Checking that one of the nodes is drained")
	var drainedHostNode *corev1.Node
	Eventually(func(g Gomega) {
		drainedHostNode = verifySingleNodeDrained(g, ctx, input.ManagementClient, dpuDeployment)
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Checking that the ServiceChain on the DPU correlated with the drained host node is updated while the others remain unchanged")
	var newServiceChain *dpuservicev1.ServiceChain
	Eventually(func(g Gomega) {
		serviceChainList := &dpuservicev1.ServiceChainList{}
		g.Expect(input.HostedClient.List(ctx, serviceChainList,
			client.InNamespace(input.Deployment.Namespace))).To(Succeed())

		// Verify that we have service chains on both nodes
		g.Expect(serviceChainList.Items).To(HaveLen(input.totalDPUs()))

		// Track which nodes have new vs old service chains
		foundOldServiceChainOnDrainedNode := false
		foundNewServiceChainOnDrainedNode := false
		foundOldServiceChainOnNonDrainedNode := false
		foundNewServiceChainOnNonDrainedNode := false

		for _, serviceChain := range serviceChainList.Items {
			g.Expect(serviceChain.Spec.Node).ToNot(BeNil())

			// Find the DPUNode name that is related to the DPU this ServiceChain belongs to
			serviceChainDPUNodeName, dpuNodeExists := dpuToDPUNodeMap[*serviceChain.Spec.Node]
			g.Expect(dpuNodeExists).To(BeTrue())

			// Find the host node name that the above DPUNode is related to
			serviceChainHostNodeName, hostExists := dpuNodeToHostNodeMap[serviceChainDPUNodeName]
			g.Expect(hostExists).To(BeTrue())

			// Check if this is a new ServiceChain
			previousServiceChain := hostNodeToServiceChainMap[serviceChainHostNodeName]
			isNewServiceChain := previousServiceChain.UID != serviceChain.UID
			serviceChainIsOnDrainedNode := serviceChainHostNodeName == drainedHostNode.Name

			switch {
			case serviceChainIsOnDrainedNode && isNewServiceChain:
				foundNewServiceChainOnDrainedNode = true
				newServiceChain = &serviceChain
			case serviceChainIsOnDrainedNode && !isNewServiceChain:
				foundOldServiceChainOnDrainedNode = true
			case !serviceChainIsOnDrainedNode && isNewServiceChain:
				foundNewServiceChainOnNonDrainedNode = true
			case !serviceChainIsOnDrainedNode && !isNewServiceChain:
				foundOldServiceChainOnNonDrainedNode = true
			}
		}

		// DPU correlated with the drained host node should have new ServiceChain, not old ServiceChain
		g.Expect(foundOldServiceChainOnDrainedNode).To(BeFalse(), "Old ServiceChain should be removed from the DPU correlated with the drained host node")
		g.Expect(foundNewServiceChainOnDrainedNode).To(BeTrue(), "New ServiceChain should exist on the DPU correlated with the drained host node")
		// DPUs correlated with non-drained host nodes should have old ServiceChains, not new ServiceChains
		g.Expect(foundOldServiceChainOnNonDrainedNode).To(BeTrue(), "Old ServiceChain should still exist on DPUs correlated with non-drained host nodes")
		g.Expect(foundNewServiceChainOnNonDrainedNode).To(BeFalse(), "New ServiceChain should not exist on DPUs correlated with non-drained host nodes yet")
	}).WithTimeout(1 * time.Minute).Should(Succeed())

	By("Check that the drain is not removed until the new ServiceChain is ready")
	Eventually(func(g Gomega) {
		// Get the ServiceChain to understand if it's ready or not
		gotServiceChain := &dpuservicev1.ServiceChain{}
		g.Expect(input.HostedClient.Get(ctx, client.ObjectKeyFromObject(newServiceChain), gotServiceChain)).To(Succeed())

		// Determine whether ServiceChain is ready
		isServiceChainReady := conditions.IsTrue(gotServiceChain, conditions.TypeReady)

		// Get the node to understand if it's tainted or not
		node := &corev1.Node{}
		g.Expect(input.ManagementClient.Get(ctx, client.ObjectKey{Name: drainedHostNode.Name}, node)).To(Succeed())

		// Determine whether node is drained
		isNodeDrained := false
		for _, taint := range node.Spec.Taints {
			if taint.Key == NodeUnschedulableTaintKey && taint.Effect == corev1.TaintEffectNoSchedule {
				isNodeDrained = true
				break
			}
		}

		if isServiceChainReady {
			g.Expect(isNodeDrained).To(BeFalse(), "Drain should be removed from the node when new ServiceChain is ready")
		} else {
			g.Expect(isNodeDrained).To(BeTrue(), "Drain should not be removed from the node until new ServiceChain is ready")
		}

		// Get out of this loop when the ServiceChain finally becomes ready and the drain is removed
		g.Expect(isServiceChainReady).To(BeTrue())
		g.Expect(isNodeDrained).To(BeFalse())
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Verifying that the DPUDeployment becomes ready")
	Eventually(func(g Gomega) {
		g.Expect(input.ManagementClient.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())
		g.Expect(conditions.IsTrue(dpuDeployment, conditions.TypeReady)).To(BeTrue())
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Verifying all ServiceChains are running the new configuration")
	Eventually(func(g Gomega) {
		serviceChainList := &dpuservicev1.ServiceChainList{}
		g.Expect(input.HostedClient.List(ctx, serviceChainList,
			client.InNamespace(input.Deployment.Namespace))).To(Succeed())
		g.Expect(serviceChainList.Items).To(HaveLen(input.totalDPUs()))

		// Verify all ServiceChains have the new MTU
		for _, serviceChain := range serviceChainList.Items {
			g.Expect(serviceChain.Spec.Switches).To(HaveLen(1))
			g.Expect(serviceChain.Spec.Switches[0].ServiceMTU).ToNot(BeNil())
			g.Expect(*serviceChain.Spec.Switches[0].ServiceMTU).To(Equal(testMTUValue))
		}
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	// The disruptive upgrade went through although the host VF of the DPUServiceChain still does not exist.
	verifyMissingHostVFTolerated(ctx, input.client, dpuDeployment)
}

// ValidateDPUDeploymentDPUServiceChainDisruptiveUpgradeHold validates that DPUDeployment disruptive upgrade flow for
// DPUServiceChain works as expected with hold node effect which is the default recommendation for Zero Trust
func ValidateDPUDeploymentDPUServiceChainDisruptiveUpgradeHold(ctx context.Context, input *systemTestInput) {
	if input.numberOfDPUNodes != 2 {
		// Test assumes that there are exactly 2 DPUNodes
		Skip("Skip test as there are not exactly 2 DPUNodes")
	}

	By("Getting the existing DPUDeployment")
	dpuDeployment := &dpuservicev1.DPUDeployment{}
	dpuDeployment.SetName("dpf-dpudeployment")
	dpuDeployment.SetNamespace(dpfOperatorSystemNamespace)
	Expect(input.client.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())

	By("Creating mapping from DPU to DPUNode")
	dpuList := &provisioningv1.DPUList{}
	Expect(input.client.List(ctx, dpuList, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())

	// Create a map from DPU name to DPUNode name
	dpuToDPUNodeMap := make(map[string]string)
	for _, dpu := range dpuList.Items {
		dpuToDPUNodeMap[dpu.Name] = dpu.Spec.DPUNodeName
	}

	By("Modifying the DPUDeployment ServiceChains by changing ServiceMTU")
	originalDPUDeployment := dpuDeployment.DeepCopy()
	dpuDeployment.Spec.ServiceChains.Switches[0].ServiceMTU = ptr.To(testMTUValue)
	Expect(input.client.Patch(ctx, dpuDeployment, client.MergeFrom(originalDPUDeployment))).To(Succeed())

	By("Checking that DPUNodeMaintenance is created with hold annotation set to true")
	var dpuNodeUnderNodeEffect string
	var inProgressDPUNodeMaintenance *provisioningv1.DPUNodeMaintenance
	Eventually(func(g Gomega) {
		dpuNodeMaintenanceList := &provisioningv1.DPUNodeMaintenanceList{}
		g.Expect(input.client.List(ctx, dpuNodeMaintenanceList, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())

		for i, dpuNodeMaintenance := range dpuNodeMaintenanceList.Items {
			if isDPUNodeMaintenanceOnHold(&dpuNodeMaintenanceList.Items[i]) {
				// Intentionally using deprecated field, e2e tests will be updated once we have removed the deprecated field. Unit
				// tests cover the new field, e2e tests cover the old field since there is no more unit test coverage for the deprecated field.
				//nolint:staticcheck
				labelSelectorForNodes, err := utils.LabelSelectorAsSelector(dpuDeployment.Spec.DPUs.DPUSets[0].NodeSelector)
				g.Expect(err).ToNot(HaveOccurred())

				dpuNode := &provisioningv1.DPUNode{}
				err = input.client.Get(ctx, client.ObjectKey{Name: dpuNodeMaintenance.Spec.DPUNodeName, Namespace: dpuNodeMaintenance.Namespace}, dpuNode)
				if err == nil && labelSelectorForNodes.Matches(labels.Set(dpuNode.Labels)) {
					dpuNodeUnderNodeEffect = dpuNodeMaintenance.Spec.DPUNodeName
					inProgressDPUNodeMaintenance = &dpuNodeMaintenanceList.Items[i]
					break
				}
			}
		}
		g.Expect(dpuNodeUnderNodeEffect).ToNot(BeEmpty(), "At least one DPUNode should have DPUNodeMaintenance with hold annotation set to true")
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Verifying ServiceChains are NOT updated while hold annotation is true")
	Consistently(func(g Gomega) {
		serviceChainList := &dpuservicev1.ServiceChainList{}
		g.Expect(dpuClusterClient[0].List(ctx, serviceChainList,
			client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())

		// Verify no ServiceChains have the new MTU yet (update hasn't started)
		for _, serviceChain := range serviceChainList.Items {
			if serviceChain.Spec.Switches[0].ServiceMTU != nil {
				g.Expect(*serviceChain.Spec.Switches[0].ServiceMTU).ToNot(Equal(testMTUValue), "ServiceChains should not be updated while hold annotation is true")
			}
		}
	}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Succeed())

	By("Simulating user action: setting hold annotation to false to allow update")
	Eventually(releaseDPUNodeMaintenanceHold).WithArguments(ctx, input.client, inProgressDPUNodeMaintenance).WithTimeout(30 * time.Second).Should(Succeed())

	By("Checking that the ServiceChain on the DPU under node effect is updated")
	var newServiceChain *dpuservicev1.ServiceChain
	Eventually(func(g Gomega) {
		serviceChainList := &dpuservicev1.ServiceChainList{}
		g.Expect(dpuClusterClient[0].List(ctx, serviceChainList,
			client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
		g.Expect(serviceChainList.Items).To(HaveLen(input.totalDPUs()))

		// Track ServiceChains on DPUs under and not under node effect
		foundOldServiceChainOnDPUUnderNodeEffect := false
		foundNewServiceChainOnDPUUnderNodeEffect := false
		foundOldServiceChainOnDPUNotUnderNodeEffect := false
		foundNewServiceChainOnDPUNotUnderNodeEffect := false

		for _, serviceChain := range serviceChainList.Items {
			serviceChainDPUNodeName, dpuNodeExists := dpuToDPUNodeMap[*serviceChain.Spec.Node]
			g.Expect(dpuNodeExists).To(BeTrue())

			// Check if this is a new ServiceChain (has the new MTU)
			hasNewMTU := serviceChain.Spec.Switches[0].ServiceMTU != nil && *serviceChain.Spec.Switches[0].ServiceMTU == testMTUValue
			serviceChainIsOnDPUUnderNodeEffect := serviceChainDPUNodeName == dpuNodeUnderNodeEffect

			switch {
			case serviceChainIsOnDPUUnderNodeEffect && hasNewMTU:
				foundNewServiceChainOnDPUUnderNodeEffect = true
				newServiceChain = &serviceChain
			case serviceChainIsOnDPUUnderNodeEffect && !hasNewMTU:
				foundOldServiceChainOnDPUUnderNodeEffect = true
			case !serviceChainIsOnDPUUnderNodeEffect && hasNewMTU:
				foundNewServiceChainOnDPUNotUnderNodeEffect = true
			case !serviceChainIsOnDPUUnderNodeEffect && !hasNewMTU:
				foundOldServiceChainOnDPUNotUnderNodeEffect = true
			}
		}

		// DPU under node effect should have new ServiceChain, not old ServiceChain
		g.Expect(foundOldServiceChainOnDPUUnderNodeEffect).To(BeFalse(), "Old ServiceChain should be removed from DPU under node effect")
		g.Expect(foundNewServiceChainOnDPUUnderNodeEffect).To(BeTrue(), "New ServiceChain should exist on DPU under node effect")
		// DPUs not under node effect should have old ServiceChains, not new ServiceChains
		g.Expect(foundOldServiceChainOnDPUNotUnderNodeEffect).To(BeTrue(), "Old ServiceChain should still exist on DPUs not under node effect")
		g.Expect(foundNewServiceChainOnDPUNotUnderNodeEffect).To(BeFalse(), "New ServiceChain should not exist on DPUs not under node effect yet")
	}).WithTimeout(10 * time.Minute).Should(Succeed())

	By("Verifying the new ServiceChain becomes ready")
	Eventually(func(g Gomega) {
		gotServiceChain := &dpuservicev1.ServiceChain{}
		g.Expect(dpuClusterClient[0].Get(ctx, client.ObjectKeyFromObject(newServiceChain), gotServiceChain)).To(Succeed())
		g.Expect(conditions.IsTrue(gotServiceChain, conditions.TypeReady)).To(BeTrue(), "New ServiceChain should become ready after hold annotation was set to false")
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Verifying the DPU(s) for the updated DPUNode become ready")
	Eventually(func(g Gomega) {
		dpus := &provisioningv1.DPUList{}
		g.Expect(input.client.List(ctx, dpus, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())

		foundDPU := false
		for _, dpu := range dpus.Items {
			if dpu.Spec.DPUNodeName == dpuNodeUnderNodeEffect {
				foundDPU = true
				g.Expect(dpu.Status.Phase).To(Equal(provisioningv1.DPUReady),
					fmt.Sprintf("DPU %s should be ready after ServiceChain is ready", dpu.Name))
			}
		}
		g.Expect(foundDPU).To(BeTrue(), "Should find at least one DPU for the updated DPUNode")
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Finding and releasing the next DPUNode with hold annotation to complete the upgrade")
	var secondMaintenanceWithHold *provisioningv1.DPUNodeMaintenance
	Eventually(func(g Gomega) {
		dpuNodeMaintenanceList := &provisioningv1.DPUNodeMaintenanceList{}
		g.Expect(input.client.List(ctx, dpuNodeMaintenanceList, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
		// We expect only a single DPUNodeMaintenance left
		g.Expect(dpuNodeMaintenanceList.Items).To(HaveLen(1))

		if isDPUNodeMaintenanceOnHold(&dpuNodeMaintenanceList.Items[0]) {
			secondMaintenanceWithHold = &dpuNodeMaintenanceList.Items[0]
		}
		g.Expect(secondMaintenanceWithHold).ToNot(BeNil(), "Second DPUNode should have DPUNodeMaintenance with hold annotation set to true")
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Setting hold annotation to false on the second DPUNode")
	Eventually(releaseDPUNodeMaintenanceHold).WithArguments(ctx, input.client, secondMaintenanceWithHold).WithTimeout(30 * time.Second).Should(Succeed())

	By("Verifying that the DPUDeployment becomes ready")
	Eventually(func(g Gomega) {
		g.Expect(input.client.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())
		g.Expect(conditions.IsTrue(dpuDeployment, conditions.TypeReady)).To(BeTrue())
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Verifying all ServiceChains are running the new configuration")
	Eventually(func(g Gomega) {
		serviceChainList := &dpuservicev1.ServiceChainList{}
		g.Expect(dpuClusterClient[0].List(ctx, serviceChainList,
			client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
		g.Expect(serviceChainList.Items).To(HaveLen(input.totalDPUs()))

		for _, serviceChain := range serviceChainList.Items {
			g.Expect(serviceChain.Spec.Switches).To(HaveLen(1))
			g.Expect(serviceChain.Spec.Switches[0].ServiceMTU).ToNot(BeNil())
			g.Expect(*serviceChain.Spec.Switches[0].ServiceMTU).To(Equal(testMTUValue))
		}
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Verifying that all DPUs are ready")
	Eventually(func(g Gomega) {
		dpus := &provisioningv1.DPUList{}
		g.Expect(input.client.List(ctx, dpus, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())

		readyDPUs := 0
		for _, dpu := range dpus.Items {
			if dpu.Status.Phase == provisioningv1.DPUReady {
				readyDPUs++
			}
		}

		g.Expect(readyDPUs).To(Equal(input.totalDPUs()),
			fmt.Sprintf("expected all %d DPUs to be ready, but only %d are ready",
				input.totalDPUs(), readyDPUs))
	}).WithTimeout(5 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())

	// The disruptive upgrade went through although the host VF of the DPUServiceChain still does not exist.
	verifyMissingHostVFTolerated(ctx, input.client, dpuDeployment)
}

// ValidateDPUDeploymentDPUServiceChainDisruptiveUpgradeBadConfigurationAndBack validates that the DPUDeployment
// disruptive upgrade flow for DPUServiceChain behaves correctly when a bad configuration is deployed (causing the
// ServiceChain to be stuck not-ready). It validates that only one host node is drained, the DPU is stuck in Node
// Effect Removal for 1 minute, and that reverting to the original configuration recovers the DPU. The other DPU
// should not be drained at any point.
func ValidateDPUDeploymentDPUServiceChainDisruptiveUpgradeBadConfigurationAndBack(ctx context.Context, input *systemTestInput) {
	if input.numberOfDPUNodes != 2 {
		// Test assumes that there are exactly 2 host nodes to match the DPU cluster
		Skip("Skip test as there are not exactly 2 nodes")
	}

	By("Getting the existing DPUDeployment")
	dpuDeployment := &dpuservicev1.DPUDeployment{}
	dpuDeployment.SetName("dpf-dpudeployment")
	dpuDeployment.SetNamespace(dpfOperatorSystemNamespace)
	Expect(input.client.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())

	By("Getting initial ServiceChains in DPU cluster")
	var initialServiceChains []dpuservicev1.ServiceChain
	Eventually(func(g Gomega) {
		serviceChainList := &dpuservicev1.ServiceChainList{}
		g.Expect(dpuClusterClient[0].List(ctx, serviceChainList,
			client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
		g.Expect(serviceChainList.Items).To(HaveLen(input.totalDPUs()))
		initialServiceChains = serviceChainList.Items
	}).WithTimeout(30 * time.Second).Should(Succeed())

	By("Getting the mapping between host nodes and ServiceChains existing in the DPU cluster on a DPU that is part of that node")
	dpuList := &provisioningv1.DPUList{}
	Expect(input.client.List(ctx, dpuList, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())

	dpuNodeList := &provisioningv1.DPUNodeList{}
	Expect(input.client.List(ctx, dpuNodeList, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())

	dpuNodeToHostNodeMap := make(map[string]string)
	for _, dpuNode := range dpuNodeList.Items {
		if dpuNode.Status.KubeNodeRef != nil {
			dpuNodeToHostNodeMap[dpuNode.Name] = *dpuNode.Status.KubeNodeRef
		}
	}

	dpuToDPUNodeMap := make(map[string]string)
	for _, dpu := range dpuList.Items {
		dpuToDPUNodeMap[dpu.Name] = dpu.Spec.DPUNodeName
	}

	hostNodeToServiceChainMap := make(map[string]dpuservicev1.ServiceChain)
	for _, serviceChain := range initialServiceChains {
		Expect(serviceChain.Spec.Node).ToNot(BeNil())
		dpuNodeName, ok := dpuToDPUNodeMap[*serviceChain.Spec.Node]
		if !ok {
			continue
		}
		hostNodeName, ok := dpuNodeToHostNodeMap[dpuNodeName]
		if !ok {
			continue
		}
		hostNodeToServiceChainMap[hostNodeName] = serviceChain
	}
	Expect(hostNodeToServiceChainMap).To(HaveLen(input.numberOfDPUNodes), "Expected to find a ServiceChain for each host node")

	By("Modifying the DPUDeployment ServiceChains with a bad interface name to trigger a failing disruptive upgrade")
	originalDPUDeployment := dpuDeployment.DeepCopy()
	dpuDeployment.Spec.ServiceChains.Switches[0].Ports[0].Service.InterfaceName = "badnet"
	Expect(input.client.Patch(ctx, dpuDeployment, client.MergeFrom(originalDPUDeployment))).To(Succeed())

	By("Checking that one of the nodes is drained")
	var drainedHostNode *corev1.Node
	Eventually(func(g Gomega) {
		drainedHostNode = verifySingleNodeDrained(g, ctx, input.client, dpuDeployment)
	}).WithTimeout(5 * time.Minute).Should(Succeed())

	parentLabel := fmt.Sprintf("%s_%s", dpuDeployment.Namespace, dpuDeployment.Name)

	// checkStuckState validates that the DPU is in node effect removal phase, the new ServiceChain is not ready,
	// the requestor is not removed from the DPUNodeMaintenance, the drained node remains drained, and no other node is drained.
	checkStuckState := func(g Gomega) {
		// Verify that the DPU for the node that is drained is in Node Effect Removal state
		verifyDPUInNodeEffectRemoval(g, ctx, input.client, dpfOperatorSystemNamespace, drainedHostNode.Name)

		// Verify that the new ServiceChain on the DPU correlated with the drained host node is not ready.
		serviceChainList := &dpuservicev1.ServiceChainList{}
		g.Expect(dpuClusterClient[0].List(ctx, serviceChainList,
			client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
		foundNewServiceChain := false
		for _, serviceChain := range serviceChainList.Items {
			g.Expect(serviceChain.Spec.Node).ToNot(BeNil())
			serviceChainDPUNodeName, dpuNodeExists := dpuToDPUNodeMap[*serviceChain.Spec.Node]
			g.Expect(dpuNodeExists).To(BeTrue())

			serviceChainHostNodeName, hostExists := dpuNodeToHostNodeMap[serviceChainDPUNodeName]
			g.Expect(hostExists).To(BeTrue())
			if serviceChainHostNodeName != drainedHostNode.Name {
				continue
			}
			// Only check the new ServiceChain (different UID from initial)
			initialServiceChain, exists := hostNodeToServiceChainMap[serviceChainHostNodeName]
			if exists && serviceChain.UID == initialServiceChain.UID {
				continue
			}
			foundNewServiceChain = true
			g.Expect(conditions.IsTrue(&serviceChain, conditions.TypeReady)).To(BeFalse(),
				fmt.Sprintf("ServiceChain %s with bad interface should not become ready", serviceChain.Name))
		}
		g.Expect(foundNewServiceChain).To(BeTrue(), "Expected to find a new ServiceChain on the DPU correlated with the drained host node with the bad interface")

		// Identify the new DPUServiceChain by finding the one with the bad interface name in its spec.
		// The DPUDeployment controller converts Service.InterfaceName to MatchLabels["svc.dpu.nvidia.com/interface"].
		dpuServiceChainList := &dpuservicev1.DPUServiceChainList{}
		g.Expect(input.client.List(ctx, dpuServiceChainList,
			client.InNamespace(dpfOperatorSystemNamespace),
			client.MatchingLabels{
				dpuservicev1.ParentDPUDeploymentNameLabel: parentLabel,
			})).To(Succeed())
		var newDPUServiceChainName string
		for _, dpuServiceChain := range dpuServiceChainList.Items {
			for _, sw := range dpuServiceChain.Spec.Template.Spec.Template.Spec.Switches {
				for _, port := range sw.Ports {
					if port.ServiceInterface.MatchLabels["svc.dpu.nvidia.com/interface"] == "badnet" {
						newDPUServiceChainName = dpuServiceChain.Name
					}
				}
			}
		}
		g.Expect(newDPUServiceChainName).ToNot(BeEmpty(), "Should find a DPUServiceChain with the bad interface name in its spec")

		// Verify the DPUNodeMaintenance has the DPUServiceChain requestor for the modified chain.
		// The requestor format is: "{namespace}_{dpudeploymentname}_{dpuservicechainname}"
		expectedRequestor := fmt.Sprintf("%s_%s_%s", dpuDeployment.Namespace, dpuDeployment.Name, newDPUServiceChainName)

		// Verify that the DPUNodeMaintenance has the expected requestor
		verifyDPUNodeMaintenanceHasRequestor(g, ctx, input.client, dpfOperatorSystemNamespace, drainedHostNode.Name, expectedRequestor)

		// Verify that drainedHostNode remains drained and is the only drained node.
		g.Expect(verifySingleNodeDrained(g, ctx, input.client, dpuDeployment).Name).To(Equal(drainedHostNode.Name),
			"The same node should remain drained")
	}

	By("Waiting for the DPU to enter the Node Effect Removal phase with the new ServiceChain not ready, DPUNodeMaintenance requestor in place, drained node still drained, and no other node drained")
	Eventually(checkStuckState).WithTimeout(5 * time.Minute).Should(Succeed())

	By("Validating that the DPU remains stuck in Node Effect Removal for 1 minute")
	Consistently(checkStuckState).WithTimeout(1 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())

	By("Validating that the ServiceChain on the other node remained intact")
	serviceChainListCheck := &dpuservicev1.ServiceChainList{}
	Expect(dpuClusterClient[0].List(ctx, serviceChainListCheck,
		client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
	Expect(serviceChainListCheck.Items).To(HaveLen(input.totalDPUs()), "Expected to find a ServiceChain in each DPU")
	foundIntactServiceChain := false
	for _, serviceChain := range serviceChainListCheck.Items {
		Expect(serviceChain.Spec.Node).ToNot(BeNil())
		scDPUNodeName, dpuNodeExists := dpuToDPUNodeMap[*serviceChain.Spec.Node]
		Expect(dpuNodeExists).To(BeTrue())

		scHostNodeName, hostExists := dpuNodeToHostNodeMap[scDPUNodeName]
		Expect(hostExists).To(BeTrue())
		if scHostNodeName == drainedHostNode.Name {
			continue
		}
		foundIntactServiceChain = true
		initialServiceChain, exists := hostNodeToServiceChainMap[scHostNodeName]
		Expect(exists).To(BeTrue(), fmt.Sprintf("ServiceChain on node %s should have an initial ServiceChain in the map", scHostNodeName))
		Expect(serviceChain.UID).To(Equal(initialServiceChain.UID),
			fmt.Sprintf("ServiceChain on non-drained node %s should not have been replaced during the stuck period", scHostNodeName))
	}
	Expect(foundIntactServiceChain).To(BeTrue(), "Expected to find the intact ServiceChain on the non-drained node")

	By("Reverting the DPUDeployment to the original to fix the bad interface configuration")
	Eventually(func(g Gomega) {
		g.Expect(input.client.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())
		resetDeployment := dpuDeployment.DeepCopy()
		resetDeployment.Spec = originalDPUDeployment.Spec
		g.Expect(input.client.Patch(ctx, resetDeployment, client.MergeFrom(dpuDeployment))).To(Succeed())
	}).WithTimeout(30 * time.Second).Should(Succeed())

	By("Verifying that the drained node gets its drain removed")
	Eventually(func(g Gomega) {
		verifyNodeDrainRemoved(g, ctx, input.client, drainedHostNode)
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Verifying that the DPUDeployment becomes ready")
	Eventually(func(g Gomega) {
		g.Expect(input.client.Get(ctx, client.ObjectKeyFromObject(dpuDeployment), dpuDeployment)).To(Succeed())
		g.Expect(conditions.IsTrue(dpuDeployment, conditions.TypeReady)).To(BeTrue())
	}).WithTimeout(15 * time.Minute).Should(Succeed())

	By("Verifying that the new ServiceChain on the DPU of the drained host is ready and that the other DPU has its ServiceChain remain intact")
	Eventually(func(g Gomega) {
		recoveredServiceChainList := &dpuservicev1.ServiceChainList{}
		g.Expect(dpuClusterClient[0].List(ctx, recoveredServiceChainList,
			client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())
		g.Expect(recoveredServiceChainList.Items).To(HaveLen(input.totalDPUs()), "Expected to find a ServiceChain in each DPU")
		foundNewReadyServiceChain := false
		foundIntactServiceChain := false
		for _, serviceChain := range recoveredServiceChainList.Items {
			g.Expect(serviceChain.Spec.Node).ToNot(BeNil())
			scDPUNodeName, dpuNodeExists := dpuToDPUNodeMap[*serviceChain.Spec.Node]
			g.Expect(dpuNodeExists).To(BeTrue())

			scHostNodeName, hostExists := dpuNodeToHostNodeMap[scDPUNodeName]
			g.Expect(hostExists).To(BeTrue())

			if scHostNodeName == drainedHostNode.Name {
				foundNewReadyServiceChain = true
				g.Expect(conditions.IsTrue(&serviceChain, conditions.TypeReady)).To(BeTrue(),
					fmt.Sprintf("ServiceChain %s on the previously drained node should be ready after revert", serviceChain.Name))
			} else {
				foundIntactServiceChain = true
				initialServiceChain, exists := hostNodeToServiceChainMap[scHostNodeName]
				g.Expect(exists).To(BeTrue(), fmt.Sprintf("ServiceChain on node %s should have an initial ServiceChain in the map", scHostNodeName))
				g.Expect(serviceChain.UID).To(Equal(initialServiceChain.UID),
					fmt.Sprintf("ServiceChain on non-drained node %s should not have been replaced", scHostNodeName))
			}
		}
		g.Expect(foundNewReadyServiceChain).To(BeTrue(), "Expected to find the new ready ServiceChain on the previously drained node")
		g.Expect(foundIntactServiceChain).To(BeTrue(), "Expected to find the intact ServiceChain on the non-drained node")
	}).WithTimeout(15 * time.Minute).Should(Succeed())
}

// verifyMissingHostVFTolerated verifies that the host VF, which a port of the DPUDeployment uses, still does not
// exist and is tolerated: the DPUServiceInterface of the host VF and the DPUServiceChains of the DPUDeployment are
// Ready and report in RepresentorsPresent that a VF representor does not exist yet. The DPUDeployment has no such
// port on OCP.
func verifyMissingHostVFTolerated(ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment) {
	GinkgoHelper()
	if isGinkgoLabelApplied(Domain.OCP) {
		return
	}

	By("Verifying that the missing host VF is tolerated and still reported as missing")
	Eventually(func(g Gomega) {
		dpuServiceInterface := &dpuservicev1.DPUServiceInterface{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: dpfOperatorSystemNamespace, Name: missingHostVFName}, dpuServiceInterface)).To(Succeed())
		verifyReadyWithMissingRepresentor(g, dpuServiceInterface)

		dpuServiceChainList := &dpuservicev1.DPUServiceChainList{}
		g.Expect(c.List(ctx, dpuServiceChainList,
			client.InNamespace(dpuDeployment.GetNamespace()),
			client.MatchingLabels{
				dpuservicev1.ParentDPUDeploymentNameLabel: fmt.Sprintf("%s_%s", dpuDeployment.GetNamespace(), dpuDeployment.GetName()),
			})).To(Succeed())
		g.Expect(dpuServiceChainList.Items).ToNot(BeEmpty())
		for i := range dpuServiceChainList.Items {
			verifyReadyWithMissingRepresentor(g, &dpuServiceChainList.Items[i])
		}
	}).WithTimeout(3 * time.Minute).WithPolling(time.Second).Should(Succeed())
}

// verifyReadyWithMissingRepresentor verifies that obj is Ready and reports in RepresentorsPresent that a VF
// representor does not exist yet. Both conditions must be reported for the current generation of obj.
func verifyReadyWithMissingRepresentor(g Gomega, obj conditions.GetSet) {
	// conditions.IsTrue also requires ObservedGeneration == Generation.
	g.Expect(conditions.IsTrue(obj, conditions.TypeReady)).To(BeTrue())
	g.Expect(conditions.Get(obj, dpuservicev1.ConditionRepresentorsPresent)).To(And(
		HaveField("Status", metav1.ConditionFalse),
		HaveField("Reason", string(conditions.ReasonPending)),
		HaveField("ObservedGeneration", obj.GetGeneration()),
	))
}

// useServiceAccountTokenForDPUAgentBootstrap selects the ServiceAccountToken bootstrap credential for
// DPUs provisioned from here on, and restores the previous value once this container finishes.
func useServiceAccountTokenForDPUAgentBootstrap(ctx context.Context, c client.Client) {
	By("Selecting a ServiceAccount token for the DPU agent's bootstrap credential")
	cfg := &operatorv1.DPFOperatorConfig{}
	Expect(c.Get(ctx, client.ObjectKey{Namespace: dpfOperatorSystemNamespace, Name: configName}, cfg)).To(Succeed())
	original := cfg.DeepCopy()
	if cfg.Spec.ProvisioningController.GetDPUAgentBootstrapCredential() == operatorv1.DPUAgentBootstrapCredentialServiceAccountToken {
		return
	}
	if cfg.Spec.ProvisioningController == nil {
		cfg.Spec.ProvisioningController = &operatorv1.ProvisioningControllerConfiguration{}
	}
	cfg.Spec.ProvisioningController.DPUAgentBootstrapCredential = operatorv1.DPUAgentBootstrapCredentialServiceAccountToken
	Expect(c.Patch(ctx, cfg, client.MergeFrom(original))).To(Succeed())
	DeferCleanup(func() {
		revertDPUAgentBootstrapCredential(ctx, c, original)
	})

	By("Validating that the DPFOperatorConfig is ready for the current generation")
	VerifyDPFOperatorConfigReady(ctx, c, dpfOperatorConfigReadyTimeout)
}

// revertDPUAgentBootstrapCredential restores the bootstrap credential captured by
// useServiceAccountTokenForDPUAgentBootstrap.
func revertDPUAgentBootstrapCredential(ctx context.Context, c client.Client, original *operatorv1.DPFOperatorConfig) {
	By("Restoring the DPU agent bootstrap credential")
	// An empty value is the default and means BootstrapToken, but the field is omitempty, so a merge
	// patch would drop it and leave ServiceAccountToken in place. Write BootstrapToken explicitly.
	previous := operatorv1.DPUAgentBootstrapCredentialBootstrapToken
	if original.Spec.ProvisioningController != nil && original.Spec.ProvisioningController.DPUAgentBootstrapCredential != "" {
		previous = original.Spec.ProvisioningController.DPUAgentBootstrapCredential
	}
	Eventually(func(g Gomega) {
		current := &operatorv1.DPFOperatorConfig{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: dpfOperatorSystemNamespace, Name: configName}, current)).To(Succeed())
		updated := current.DeepCopy()
		if updated.Spec.ProvisioningController == nil {
			updated.Spec.ProvisioningController = &operatorv1.ProvisioningControllerConfiguration{}
		}
		updated.Spec.ProvisioningController.DPUAgentBootstrapCredential = previous
		g.Expect(c.Patch(ctx, updated, client.MergeFrom(current))).To(Succeed())
	}).WithTimeout(30 * time.Second).Should(Succeed())

	VerifyDPFOperatorConfigReady(ctx, c, dpfOperatorConfigReadyTimeout)
}

// setMaxUnavailableDPUNodes patches the DPFOperatorConfig to set MaxUnavailableDPUNodes to 1 so that only
// one node is upgraded at a time, and verifies the provisioning controller reflects the new setting.
// It registers a DeferCleanup that reverts the change, so the revert also runs if a later check fails.
//
// The change restarts the provisioning controller, which can move its leader to a node without the downloaded
// BFB/BlueFieldSoftware files and trigger a re-download. It is therefore applied once for the whole
// "Validate DPUDeployment full creation" container rather than per test. It must run after the DPUs are
// provisioned, since the limit also serializes the node effects of initial provisioning.
func setMaxUnavailableDPUNodes(ctx context.Context, c client.Client) {
	dpfOperatorConfig := &operatorv1.DPFOperatorConfig{}
	Expect(c.Get(ctx, client.ObjectKey{Namespace: dpfOperatorSystemNamespace, Name: configName}, dpfOperatorConfig)).To(Succeed())
	originalDPFOperatorConfig := dpfOperatorConfig.DeepCopy()

	// Set MaxUnavailableDPUNodes to 1 to ensure only one node is upgraded at a time
	if dpfOperatorConfig.Spec.ProvisioningController == nil {
		dpfOperatorConfig.Spec.ProvisioningController = &operatorv1.ProvisioningControllerConfiguration{}
	}
	dpfOperatorConfig.Spec.ProvisioningController.MaxUnavailableDPUNodes = ptr.To(int32(1))
	Expect(c.Patch(ctx, dpfOperatorConfig, client.MergeFrom(originalDPFOperatorConfig))).To(Succeed())
	DeferCleanup(func() {
		revertMaxUnavailableDPUNodes(ctx, c, dpfOperatorConfig, originalDPFOperatorConfig)
	})

	By("Validating that the DPFOperatorConfig is ready for the current generation")
	VerifyDPFOperatorConfigReady(ctx, c, dpfOperatorConfigReadyTimeout)

	// TODO: This check can be dropped if DPFOperatorConfig updates its status readiness to reflect
	// the correct generation of the underlying objects it creates (e.g. the provisioning controller deployment).
	By("Validating that all provisioning controller pods have --max-unavailable-dpu-nodes=1")
	VerifyProvisioningControllerPodsArg(ctx, c, "--max-unavailable-dpu-nodes=1", 2*time.Minute)

	waitForDPUDeploymentSoftwareReady(ctx, c)
}

// revertMaxUnavailableDPUNodes restores the DPFOperatorConfig spec captured by setMaxUnavailableDPUNodes and waits
// until the restarted provisioning controller has settled.
func revertMaxUnavailableDPUNodes(ctx context.Context, c client.Client, dpfOperatorConfig, originalDPFOperatorConfig *operatorv1.DPFOperatorConfig) {
	By("Reverting the DPFOperatorConfig to its original setting")
	Eventually(func(g Gomega) {
		g.Expect(c.Get(ctx, client.ObjectKeyFromObject(dpfOperatorConfig), dpfOperatorConfig)).To(Succeed())
		resetConfig := dpfOperatorConfig.DeepCopy()
		resetConfig.Spec = originalDPFOperatorConfig.Spec
		g.Expect(c.Patch(ctx, resetConfig, client.MergeFrom(dpfOperatorConfig))).To(Succeed())
	}).WithTimeout(30 * time.Second).Should(Succeed())

	By("Validating that the DPFOperatorConfig is ready for the current generation")
	VerifyDPFOperatorConfigReady(ctx, c, dpfOperatorConfigReadyTimeout)

	// VerifyDPFOperatorConfigReady does not prove the deployment rolled out, so wait for the pods themselves.
	// Otherwise the software readiness wait below could pass against the old controller pod.
	if pc := originalDPFOperatorConfig.Spec.ProvisioningController; pc != nil && pc.MaxUnavailableDPUNodes != nil {
		arg := fmt.Sprintf("--max-unavailable-dpu-nodes=%d", *pc.MaxUnavailableDPUNodes)
		By(fmt.Sprintf("Validating that all provisioning controller pods have %s", arg))
		VerifyProvisioningControllerPodsArg(ctx, c, arg, 2*time.Minute)
	} else {
		// The operator omits the flag when the field is unset.
		By("Validating that no provisioning controller pod has --max-unavailable-dpu-nodes")
		verifyProvisioningControllerPodsWithoutArgPrefix(ctx, c, "--max-unavailable-dpu-nodes=", 2*time.Minute)
	}

	waitForDPUDeploymentSoftwareReady(ctx, c)
}

// verifyProvisioningControllerPodsWithoutArgPrefix waits until no provisioning controller pod has an argument with the
// given prefix in its manager container args.
func verifyProvisioningControllerPodsWithoutArgPrefix(ctx context.Context, c client.Client, prefix string, timeout time.Duration) {
	Eventually(func(g Gomega) {
		pods := &corev1.PodList{}
		g.Expect(c.List(ctx, pods,
			client.InNamespace(dpfOperatorSystemNamespace),
			client.MatchingLabels{operatorv1.DPFComponentLabelKey: "dpf-provisioning-controller-manager"},
		)).To(Succeed())
		g.Expect(pods.Items).ToNot(BeEmpty())
		for _, pod := range pods.Items {
			for _, container := range pod.Spec.Containers {
				if container.Name != "manager" {
					continue
				}
				g.Expect(slices.ContainsFunc(container.Args, func(arg string) bool {
					return strings.HasPrefix(arg, prefix)
				})).To(BeFalse(), "pod %s manager container still has an arg with prefix %q", pod.Name, prefix)
			}
		}
	}).WithTimeout(timeout).WithPolling(time.Second).Should(Succeed())
}

const (
	// provisioningLeaderElectionID is the leader election lease name used by the provisioning controller.
	provisioningLeaderElectionID = "provisioning.dpu.nvidia.com"
	// provisioningSoftwareStableFor is how long the BFB/BlueFieldSoftware objects must stay Ready after the
	// provisioning controller took over leadership before they are considered settled.
	provisioningSoftwareStableFor = 15 * time.Second
)

// waitForDPUDeploymentSoftwareReady waits until a current provisioning controller pod holds the leader lease and
// the BFB/BlueFieldSoftware objects referenced by DPUDeployments have been continuously Ready for
// provisioningSoftwareStableFor.
//
// The provisioning controller stores downloaded software on a node-local hostPath. When a restart reschedules it to
// another node, it finds the files missing and moves the objects back to Downloading. While that happens the
// DPUDeployment controller blocks on PrerequisitesReady, so tests that change DPUServices right after a restart
// would wait on a re-download instead of on the behavior under test.
func waitForDPUDeploymentSoftwareReady(ctx context.Context, c client.Client) {
	By("Waiting for a current provisioning controller pod to hold the leader lease")
	Eventually(func(g Gomega) {
		lease := &coordinationv1.Lease{}
		g.Expect(c.Get(ctx, client.ObjectKey{Namespace: dpfOperatorSystemNamespace, Name: provisioningLeaderElectionID}, lease)).To(Succeed())
		g.Expect(lease.Spec.HolderIdentity).ToNot(BeNil(), "lease has no holder")
		// controller-runtime sets the holder identity to "<hostname>_<uuid>"; the hostname is the pod name.
		holder, _, _ := strings.Cut(*lease.Spec.HolderIdentity, "_")

		pods := &corev1.PodList{}
		g.Expect(c.List(ctx, pods,
			client.InNamespace(dpfOperatorSystemNamespace),
			client.MatchingLabels{operatorv1.DPFComponentLabelKey: "dpf-provisioning-controller-manager"},
		)).To(Succeed())
		g.Expect(slices.ContainsFunc(pods.Items, func(p corev1.Pod) bool {
			return p.Name == holder && p.DeletionTimestamp.IsZero()
		})).To(BeTrue(), "lease holder %q is not a current provisioning controller pod", holder)
	}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())

	By("Waiting for the BFB/BlueFieldSoftware objects used by DPUDeployments to be stably Ready")
	// The new leader re-checks the on-disk files only on its first reconcile, so a single Ready observation right
	// after the leader change can be stale. Require the objects to stay Ready for a while.
	var readySince time.Time
	Eventually(func(g Gomega) {
		notReady := dpuDeploymentSoftwareNotReady(ctx, g, c)
		if len(notReady) > 0 {
			readySince = time.Time{}
			g.Expect(notReady).To(BeEmpty(), "BFB/BlueFieldSoftware objects are not Ready")
		}
		if readySince.IsZero() {
			readySince = time.Now()
		}
		g.Expect(time.Since(readySince)).To(BeNumerically(">=", provisioningSoftwareStableFor),
			"BFB/BlueFieldSoftware objects have not been Ready for %s yet", provisioningSoftwareStableFor)
	}).WithTimeout(15 * time.Minute).WithPolling(time.Second).Should(Succeed())
}

// dpuDeploymentSoftwareNotReady returns the BFB and BlueFieldSoftware objects referenced by DPUDeployments in the
// DPF operator namespace that are not in the Ready phase, formatted as "<Kind>/<name>: <phase>".
func dpuDeploymentSoftwareNotReady(ctx context.Context, g Gomega, c client.Client) []string {
	dpuDeployments := &dpuservicev1.DPUDeploymentList{}
	g.Expect(c.List(ctx, dpuDeployments, client.InNamespace(dpfOperatorSystemNamespace))).To(Succeed())

	var notReady []string
	seen := sets.New[string]()
	for _, d := range dpuDeployments.Items {
		if name := d.Spec.DPUs.BFB; name != nil && !seen.Has("BFB/"+*name) {
			seen.Insert("BFB/" + *name)
			bfb := &provisioningv1.BFB{}
			g.Expect(c.Get(ctx, client.ObjectKey{Namespace: d.Namespace, Name: *name}, bfb)).To(Succeed())
			if bfb.Status.Phase != provisioningv1.BFBReady {
				notReady = append(notReady, fmt.Sprintf("BFB/%s: %s", *name, bfb.Status.Phase))
			}
		}
		if name := d.Spec.DPUs.BlueFieldSoftware; name != nil && !seen.Has("BlueFieldSoftware/"+*name) {
			seen.Insert("BlueFieldSoftware/" + *name)
			bfs := &provisioningv1.BlueFieldSoftware{}
			g.Expect(c.Get(ctx, client.ObjectKey{Namespace: d.Namespace, Name: *name}, bfs)).To(Succeed())
			if bfs.Status.Phase != provisioningv1.BlueFieldSoftwareReady {
				notReady = append(notReady, fmt.Sprintf("BlueFieldSoftware/%s: %s", *name, bfs.Status.Phase))
			}
		}
	}
	return notReady
}

// verifyNodeDrainRemoved asserts that the given node has no unschedulable taint.
func verifyNodeDrainRemoved(g Gomega, ctx context.Context, c client.Client, node *corev1.Node) {
	currentNode := &corev1.Node{}
	g.Expect(c.Get(ctx, client.ObjectKey{Name: node.Name}, currentNode)).To(Succeed())
	for _, taint := range currentNode.Spec.Taints {
		g.Expect(taint.Key).ToNot(Equal(NodeUnschedulableTaintKey),
			"Drain should be removed from the node")
	}
}

// verifyDPUInNodeEffectRemoval asserts that the DPU associated with drainedHostNodeName is in the
// DPUNodeEffectRemoval phase.
func verifyDPUInNodeEffectRemoval(g Gomega, ctx context.Context, c client.Client, namespace string, drainedHostNodeName string) {
	dpus := &provisioningv1.DPUList{}
	g.Expect(c.List(ctx, dpus, client.InNamespace(namespace))).To(Succeed())

	for _, dpu := range dpus.Items {
		if dpu.Spec.DPUNodeName == drainedHostNodeName {
			g.Expect(dpu.Status.Phase).To(Equal(provisioningv1.DPUNodeEffectRemoval),
				fmt.Sprintf("DPU %s should be in Node Effect Removal", dpu.Name))
		}
	}
}

// verifyDPUNodeMaintenanceHasRequestor verifies that a DPUNodeMaintenance exists for the given node, that it
// contains the expected requestor, and that it is currently active (ConditionNodeEffectApplied is True).
func verifyDPUNodeMaintenanceHasRequestor(g Gomega, ctx context.Context, c client.Client, namespace string, drainedHostNodeName, expectedRequestor string) {
	dpuNodeMaintenanceList := &provisioningv1.DPUNodeMaintenanceList{}
	g.Expect(c.List(ctx, dpuNodeMaintenanceList, client.InNamespace(namespace))).To(Succeed())
	foundDPUNodeMaintenance := false
	for i := range dpuNodeMaintenanceList.Items {
		dpuNodeMaintenance := &dpuNodeMaintenanceList.Items[i]
		if dpuNodeMaintenance.Spec.DPUNodeName == drainedHostNodeName {
			foundDPUNodeMaintenance = true
			g.Expect(dpuNodeMaintenance.Spec.Requestor).To(ContainElement(expectedRequestor),
				"DPUNodeMaintenance should contain the expected requestor")
			// Avoid conditions.IsTrue which also requires ObservedGeneration == Generation.
			// A spec update by the provisioning controller (e.g. removing its own requestor) bumps the
			// generation and briefly makes that check return false even though the drain is still applied.
			cond := conditions.Get(dpuNodeMaintenance, provisioningv1.ConditionNodeEffectApplied)
			g.Expect(cond != nil && cond.Status == metav1.ConditionTrue).To(BeTrue(),
				"DPUNodeMaintenance should be active (ConditionNodeEffectApplied is True)")
			// The DPF build that dpf-on-ocp deploys does not set Ready on DPUNodeMaintenance yet.
			if isGinkgoLabelApplied(Domain.OCP) {
				continue
			}
			ready := conditions.Get(dpuNodeMaintenance, conditions.TypeReady)
			g.Expect(ready != nil && ready.Status == metav1.ConditionTrue).To(BeTrue(),
				"DPUNodeMaintenance should be Ready")
		}
	}
	g.Expect(foundDPUNodeMaintenance).To(BeTrue(), "Should find a DPUNodeMaintenance for the drained host node")
}

// verifySingleNodeDrained lists nodes matching the DPUDeployment's DPUSet NodeSelector, asserts that exactly
// one node is drained, asserts that all other nodes are not drained, and returns the drained node.
func verifySingleNodeDrained(g Gomega, ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment) *corev1.Node {
	gotHostNodeList := &corev1.NodeList{}
	// Intentionally using deprecated field, e2e tests will be updated once we have removed the deprecated field. Unit
	// tests cover the new field, e2e tests cover the old field since there is no more unit test coverage for the deprecated field.
	//nolint:staticcheck
	labelSelectorForNodes, err := utils.LabelSelectorAsSelector(dpuDeployment.Spec.DPUs.DPUSets[0].NodeSelector)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(c.List(ctx, gotHostNodeList, client.MatchingLabelsSelector{Selector: labelSelectorForNodes})).To(Succeed())

	var drainedNode *corev1.Node
	drainedCount := 0
	for i := range gotHostNodeList.Items {
		node := &gotHostNodeList.Items[i]
		for _, taint := range node.Spec.Taints {
			if taint.Key == NodeUnschedulableTaintKey && taint.Effect == corev1.TaintEffectNoSchedule {
				drainedNode = node
				drainedCount++
				break
			}
		}
	}
	g.Expect(drainedCount).To(Equal(1), "Exactly one node should be drained")
	return drainedNode
}

func createDeploymentDependencies(ctx context.Context, input *systemTestInput, nameDiff string) {
	dpuServiceTemplate := generateDPUServiceTemplate(input, nameDiff)
	useDummyDPUServiceChart(dpuServiceTemplate)
	Expect(input.client.Create(ctx, dpuServiceTemplate)).To(Succeed())
	dpuServiceConfiguration := generateServiceConfiguration(input, nameDiff)
	Expect(input.client.Create(ctx, dpuServiceConfiguration)).To(Succeed())
}

func generateDPUServiceTemplate(input *systemTestInput, nameDiff string) *dpuservicev1.DPUServiceTemplate {
	if nameDiff != "" {
		nameDiff = "-" + nameDiff
	}
	dpuServiceTemplate := input.dpuServiceTemplate.DeepCopy()
	dpuServiceTemplate.SetLabels(CleanupScope.Suite)
	dpuServiceTemplate.SetName(dpuServiceTemplate.GetName() + nameDiff)
	dpuServiceTemplate.Spec.DeploymentServiceName += nameDiff
	return dpuServiceTemplate
}

func useDummyDPUServiceChart(dpuServiceTemplate *dpuservicev1.DPUServiceTemplate) {
	dpuServiceTemplate.Spec.HelmChart.Source = dpuservicev1.ApplicationSource{
		Chart:   "dummydpuservice-chart",
		Version: tag,
		RepoURL: helmRegistry,
	}
	dpuServiceTemplate.Spec.HelmChart.Values = nil
	values := map[string]any{}
	if ngcAPIKey != "" {
		values["imagePullSecrets"] = []map[string]string{{"name": ngcPullSecretName}}
	}
	if airgapMirror != nil {
		// The chart defaults to the dummydpuservice image it was packaged with.
		values["image"] = map[string]string{"repository": dpuRepository(dummyDPUServiceImage())}
	}
	if len(values) > 0 {
		raw, err := json.Marshal(values)
		Expect(err).NotTo(HaveOccurred())
		dpuServiceTemplate.Spec.HelmChart.Values = &machineryruntime.RawExtension{Raw: raw}
	}
}

// dummyDPUServiceImage is the repository of the dummydpuservice image the chart is packaged with.
func dummyDPUServiceImage() string {
	if img := os.Getenv("DUMMYDPUSERVICE_IMAGE"); img != "" {
		return img
	}
	return os.Getenv("REGISTRY") + "/dummydpuservice"
}

func generateServiceConfiguration(input *systemTestInput, nameDiff string) *dpuservicev1.DPUServiceConfiguration {
	if nameDiff != "" {
		nameDiff = "-" + nameDiff
	}
	dpuServiceConfiguration := input.dpuServiceConfiguration.DeepCopy()
	dpuServiceConfiguration.SetLabels(CleanupScope.Suite)
	dpuServiceConfiguration.SetName(dpuServiceConfiguration.GetName() + nameDiff)
	dpuServiceConfiguration.Spec.DeploymentServiceName += nameDiff
	return dpuServiceConfiguration
}

func generateDPUDeployment(input *systemTestInput, nameDiff string) *dpuservicev1.DPUDeployment {
	if nameDiff != "" {
		nameDiff = "-" + nameDiff
	}
	dpuDeployment := input.dpuDeployment.DeepCopy()
	dpuDeployment.SetLabels(CleanupScope.Suite)
	dpuDeployment.SetName(dpuDeployment.GetName() + nameDiff)
	currentSpecService := dpuDeployment.Spec.Services

	newSpecServiceConfig := make(map[string]dpuservicev1.DPUDeploymentServiceConfiguration)
	for key, specService := range currentSpecService {
		newSpecServiceConfig[key+nameDiff] = dpuservicev1.DPUDeploymentServiceConfiguration{
			ServiceTemplate:      specService.ServiceTemplate + nameDiff,
			ServiceConfiguration: specService.ServiceConfiguration + nameDiff,
		}

	}
	dpuDeployment.Spec.Services = newSpecServiceConfig

	if dpuDeployment.Spec.ServiceChains != nil {
		for i := range dpuDeployment.Spec.ServiceChains.Switches {
			for j := range dpuDeployment.Spec.ServiceChains.Switches[i].Ports {
				if dpuDeployment.Spec.ServiceChains.Switches[i].Ports[j].Service != nil {
					dpuDeployment.Spec.ServiceChains.Switches[i].Ports[j].Service.Name += nameDiff
				}
			}
		}
	}

	return dpuDeployment
}

// getDPUServiceNameToApplicationName returns a map that has as key the DPUService name and as value the Application name
// associated with this DPUService. This function is not namespace safe.
func getDPUServiceNameToApplication(dpuServices []dpuservicev1.DPUService, applications []argov1.Application) map[string]argov1.Application {
	dpuServiceNameToApplicationName := make(map[string]argov1.Application)
	for _, app := range applications {
		dpuServiceName, ok := app.Labels[dpuservicev1.DPUServiceNameLabelKey]
		if !ok {
			continue
		}
		dpuServiceNamespace, ok := app.Labels[dpuservicev1.DPUServiceNamespaceLabelKey]
		if !ok {
			continue
		}
		for _, dpuService := range dpuServices {
			if dpuServiceName == dpuService.Name && dpuServiceNamespace == dpuService.Namespace {
				dpuServiceNameToApplicationName[dpuService.Name] = app
			}
		}
	}
	return dpuServiceNameToApplicationName
}

// dpuNodeEffectState holds the state of NodeEffect conditions for a DPU
type dpuNodeEffectState struct {
	nodeEffectReadyTime   metav1.Time
	nodeEffectRemovedTime metav1.Time
}

// getInClusterDPUServices filters and returns only in-cluster DPU services from a service list
func getInClusterDPUServices(services []dpuservicev1.DPUService) []dpuservicev1.DPUService {
	inClusterServices := make([]dpuservicev1.DPUService, 0)
	for _, svc := range services {
		if ptr.Deref(svc.Spec.DeployInCluster, false) {
			inClusterServices = append(inClusterServices, svc)
		}
	}
	return inClusterServices
}

// DPUDeploymentNodesInfo holds information about target nodes and DPUNodes
type DPUDeploymentNodesInfo struct {
	targetNodes  map[string]corev1.Node
	dpuNodeNames []string
}

// getTargetNodesAndDPUNodeNames gets target nodes and DPU node names based on DPUDeployment selector
func getTargetNodesAndDPUNodeNames(ctx context.Context, c client.Client, dpuDeployment *dpuservicev1.DPUDeployment) DPUDeploymentNodesInfo {
	targetNodes := make(map[string]corev1.Node)
	// Intentionally using deprecated field, e2e tests will be updated once we have removed the deprecated field. Unit
	// tests cover the new field, e2e tests cover the old field since there is no more unit test coverage for the deprecated field.
	//nolint:staticcheck
	nodeSelector := dpuDeployment.Spec.DPUs.DPUSets[0].NodeSelector
	Expect(nodeSelector).ToNot(BeNil())

	selector, err := metav1.LabelSelectorAsSelector(nodeSelector)
	Expect(err).ToNot(HaveOccurred())

	// List DPUNodes matching the selector
	dpuNodeList := &provisioningv1.DPUNodeList{}
	Expect(c.List(ctx, dpuNodeList, client.MatchingLabelsSelector{Selector: selector})).To(Succeed())
	Expect(dpuNodeList.Items).ToNot(BeEmpty(), fmt.Sprintf("expected DPUNodes matching selector for DPUSet %s", dpuDeployment.Spec.DPUs.DPUSets[0].NameSuffix))

	// Get the corev1.Nodes referenced by the DPUNodes
	dpuNodeNames := make([]string, 0)
	for _, dpuNode := range dpuNodeList.Items {
		if dpuNode.Status.KubeNodeRef == nil {
			continue
		}
		node := &corev1.Node{}
		Expect(c.Get(ctx, client.ObjectKey{Name: *dpuNode.Status.KubeNodeRef}, node)).To(Succeed())
		targetNodes[node.Name] = *node
		dpuNodeNames = append(dpuNodeNames, dpuNode.Name)
	}
	Expect(targetNodes).ToNot(BeEmpty(), "expected DPUDeployment to target nodes")

	return DPUDeploymentNodesInfo{
		targetNodes:  targetNodes,
		dpuNodeNames: dpuNodeNames,
	}
}

// captureOldPodUIDs captures UIDs of old pods before update
func captureOldPodUIDs(ctx context.Context, c client.Client, namespace string, serviceName string) map[string]struct{} {
	oldPods := &corev1.PodList{}
	Expect(c.List(ctx, oldPods,
		client.InNamespace(namespace),
		client.MatchingLabels{"app.kubernetes.io/instance": "in-cluster-" + serviceName})).To(Succeed())
	Expect(oldPods.Items).ToNot(BeEmpty())
	oldPodUIDs := make(map[string]struct{})
	for _, pod := range oldPods.Items {
		oldPodUIDs[string(pod.UID)] = struct{}{}
	}
	return oldPodUIDs
}

// captureInitialNodeEffectStates captures initial NodeEffect condition states from DPUs
func captureInitialNodeEffectStates(ctx context.Context, c client.Client, namespace string, dpuNodeNames []string) map[string]dpuNodeEffectState {
	initialNodeEffectStates := make(map[string]dpuNodeEffectState)
	dpuList := &provisioningv1.DPUList{}
	Expect(c.List(ctx, dpuList, client.InNamespace(namespace))).To(Succeed())

	for _, dpu := range dpuList.Items {
		// Only track DPUs that belong to our target DPUNodes
		if !slices.Contains(dpuNodeNames, dpu.Spec.DPUNodeName) {
			continue
		}

		state := dpuNodeEffectState{}
		for _, cond := range dpu.Status.Conditions {
			if cond.Type == string(provisioningv1.DPUCondNodeEffectReady) {
				state.nodeEffectReadyTime = cond.LastTransitionTime
			} else if cond.Type == string(provisioningv1.DPUCondNodeEffectRemoved) {
				state.nodeEffectRemovedTime = cond.LastTransitionTime
			}
		}
		initialNodeEffectStates[dpu.Name] = state
	}
	return initialNodeEffectStates
}

// waitForNewInClusterDPUService waits for a new in-cluster DPU service to be created during disruptive upgrade
func waitForNewInClusterDPUService(ctx context.Context, c client.Client, namespace, parentLabel string, originalServiceName string) *dpuservicev1.DPUService {
	var newInClusterService *dpuservicev1.DPUService
	Eventually(func(g Gomega) {
		dpuServiceList := &dpuservicev1.DPUServiceList{}
		g.Expect(c.List(ctx, dpuServiceList,
			client.InNamespace(namespace),
			client.MatchingLabels{dpuservicev1.ParentDPUDeploymentNameLabel: parentLabel},
		)).To(Succeed())

		inClusterServices := getInClusterDPUServices(dpuServiceList.Items)
		g.Expect(inClusterServices).To(HaveLen(2), "expected old and new in-cluster services during disruptive upgrade")

		// Find the new service (different name from original)
		for i := range inClusterServices {
			if inClusterServices[i].Name != originalServiceName {
				newInClusterService = &inClusterServices[i]
				break
			}
		}
		g.Expect(newInClusterService).ToNot(BeNil(), "expected new in-cluster service to be created")
	}).WithTimeout(2 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())

	return newInClusterService
}

// dpuMaintenanceCompleted checks if a DPU has completed its dpuNodeMaintenance cycle
func dpuMaintenanceCompleted(dpu provisioningv1.DPU, initialStates map[string]dpuNodeEffectState) bool {
	initialState, hadInitialState := initialStates[dpu.Name]
	nodeEffectReadyCompleted := false
	nodeEffectRemoved := false

	for _, cond := range dpu.Status.Conditions {
		if cond.Type == string(provisioningv1.DPUCondNodeEffectReady) {
			if cond.Status == metav1.ConditionTrue &&
				cond.Reason == "NodeEffectCompleted" &&
				(!hadInitialState || cond.LastTransitionTime.After(initialState.nodeEffectReadyTime.Time)) {
				nodeEffectReadyCompleted = true
			}
		} else if cond.Type == string(provisioningv1.DPUCondNodeEffectRemoved) {
			if cond.Status == metav1.ConditionTrue &&
				cond.Reason == "NodeEffectRemoved" &&
				(!hadInitialState || cond.LastTransitionTime.After(initialState.nodeEffectRemovedTime.Time)) {
				nodeEffectRemoved = true
			}
		}
	}

	return nodeEffectReadyCompleted && nodeEffectRemoved
}

// verifyDPUsCompletedMaintenance verifies that all target DPUs completed their dpuNodeMaintenance cycle
func verifyDPUsCompletedMaintenance(ctx context.Context, c client.Client, namespace string, dpuNodeNames []string, initialStates map[string]dpuNodeEffectState) {
	Eventually(func(g Gomega) {
		dpusCompletedMaintenance := make(map[string]struct{})

		dpuList := &provisioningv1.DPUList{}
		g.Expect(c.List(ctx, dpuList, client.InNamespace(namespace))).To(Succeed())

		for _, dpu := range dpuList.Items {
			// Only check DPUs that belong to our target DPUNodes
			if !slices.Contains(dpuNodeNames, dpu.Spec.DPUNodeName) {
				continue
			}

			if dpuMaintenanceCompleted(dpu, initialStates) {
				dpusCompletedMaintenance[dpu.Spec.DPUNodeName] = struct{}{}
			}
		}

		g.Expect(dpusCompletedMaintenance).To(HaveLen(len(dpuNodeNames)),
			fmt.Sprintf("expected all %d target DPUNodes' DPUs to complete dpuNodeMaintenance cycle (NodeEffectReady=True with reason=NodeEffectCompleted and NodeEffectRemoved updated), but only %d did",
				len(dpuNodeNames), len(dpusCompletedMaintenance)))
	}).WithTimeout(15 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())
}

// verifyPodsRecreated verifies that pods were recreated with new UIDs
func verifyPodsRecreated(ctx context.Context, c client.Client, namespace, serviceName string, oldPodUIDs map[string]struct{}) {
	Eventually(func(g Gomega) {
		newPods := &corev1.PodList{}
		g.Expect(c.List(ctx, newPods,
			client.InNamespace(namespace),
			client.MatchingLabels{"app.kubernetes.io/instance": "in-cluster-" + serviceName})).To(Succeed())

		g.Expect(newPods.Items).ToNot(BeEmpty(), "expected new pods to be created")

		// Verify these are NEW pods (different UIDs from old ones)
		for _, pod := range newPods.Items {
			_, existsInOld := oldPodUIDs[string(pod.UID)]
			g.Expect(existsInOld).To(BeFalse(),
				fmt.Sprintf("expected new pod, but found old pod UID: %s", pod.UID))
			g.Expect(pod.Status.Phase).To(Equal(corev1.PodRunning),
				fmt.Sprintf("expected pod %s to be running", pod.Name))
		}
	}).WithTimeout(5 * time.Minute).WithPolling(250 * time.Millisecond).Should(Succeed())
}

// dpuFlavorTemplateNodeLabelKey is the tenant-Node label produced by the templated
// node-labeling-flavortemplate.sh script embedded in dpuflavortemplate-physical.yaml.
// The label value is the labelSuffix injected into DPUDevice.spec.values, so it
// proves that the DPUFlavorTemplate was rendered per-DPU using DPUDevice values.
const dpuFlavorTemplateNodeLabelKey = "scripts.dpu.nvidia.com/node-labeling-flavortemplate"

// labelSuffixForDPUDevice returns a label-value-safe suffix that identifies a
// single DPUDevice. Used by PatchDPUDeviceValuesForFlavorTemplate to inject a
// per-device value into DPUDevice.spec.values and by ValidateDPUFlavorTemplatePerDeviceNodeLabels
// to reconstruct the expected label value; both must agree, hence the shared helper.
func labelSuffixForDPUDevice(dpuDevice *provisioningv1.DPUDevice) string {
	const maxLabelValueLength = 63
	suffix := dpuDevice.Name
	if len(suffix) > maxLabelValueLength {
		suffix = suffix[:maxLabelValueLength]
	}
	// Truncation can land on a separator; a label value must end alphanumeric.
	return strings.TrimRight(suffix, "-_.")
}

// PatchDPUDeviceValuesForFlavorTemplate patches each DPUDevice.spec.values with a
// per-device labelSuffix so the DPUFlavorTemplate body renders with real data.
// Rendering runs with missingkey=error, so unset keys would fail the render and
// starve the DPUSet controller.
func PatchDPUDeviceValuesForFlavorTemplate(ctx context.Context, input *systemTestInput) {
	By("Patching DPUDevice.spec.values so the DPUFlavorTemplate render has per-device data")
	// dpuDiscovery creates one DPUDevice per physical DPU, which can exceed the number of
	// provisioned DPUs (totalDPUs) on hosts that expose multiple DPUs. Wait for at least that
	// many, then patch every discovered device: patching extras is harmless because the
	// per-device node-label check only inspects DPUDevices that back provisioned DPUs.
	Eventually(func(g Gomega) {
		dpuDeviceList := &provisioningv1.DPUDeviceList{}
		g.Expect(input.client.List(ctx, dpuDeviceList)).To(Succeed())
		g.Expect(len(dpuDeviceList.Items)).To(BeNumerically(">=", input.totalDPUs()),
			"expected at least %d DPUDevice objects, got %d", input.totalDPUs(), len(dpuDeviceList.Items))
	}).WithTimeout(5 * time.Minute).WithPolling(time.Second).Should(Succeed())

	dpuDeviceList := &provisioningv1.DPUDeviceList{}
	Expect(input.client.List(ctx, dpuDeviceList)).To(Succeed())
	for i := range dpuDeviceList.Items {
		dpuDevice := &dpuDeviceList.Items[i]
		original := dpuDevice.DeepCopy()
		suffix := labelSuffixForDPUDevice(dpuDevice)
		raw, err := json.Marshal(map[string]string{"labelSuffix": suffix})
		Expect(err).NotTo(HaveOccurred())
		dpuDevice.Spec.Values = &machineryruntime.RawExtension{Raw: raw}
		Expect(input.client.Patch(ctx, dpuDevice, client.MergeFrom(original))).To(Succeed(),
			"failed to patch DPUDevice %s spec.values", dpuDevice.Name)
	}
}

// ValidateDPUFlavorTemplatePerDeviceNodeLabels verifies that each tenant Node
// carries a node label whose value equals the labelSuffix injected into its
// DPUDevice.spec.values. This proves the DPUFlavorTemplate was rendered per-DPU
// with data pulled from DPUDevice.spec.values and applied on the DPU by dpuagent.
func ValidateDPUFlavorTemplatePerDeviceNodeLabels(ctx context.Context, input *systemTestInput) {
	if input.dpuFlavorTemplate == nil {
		Skip("Config does not supply a DPUFlavorTemplate; skipping per-device template node label validation")
	}
	if !input.hasDpuNodes() {
		Skip("Skip test as DPU nodes are required")
	}
	if len(dpuClusterClient) == 0 || dpuClusterClient[0] == nil {
		Fail("DPUCluster client is not initialized; expected ValidateDPUDeploymentFullCreation to run first")
	}

	By("Waiting for tenant Nodes to report the templated DPUFlavor node label per DPUDevice")
	Eventually(func(g Gomega) {
		dpuList := &provisioningv1.DPUList{}
		g.Expect(input.client.List(ctx, dpuList)).To(Succeed())
		g.Expect(dpuList.Items).To(HaveLen(input.totalDPUs()))

		for i := range dpuList.Items {
			dpu := &dpuList.Items[i]
			dpuDevice, err := getDPUDeviceByName(ctx, input.client, dpu.Spec.DPUDeviceName)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(dpuDevice).NotTo(BeNil())
			if dpuDevice == nil {
				return
			}
			expected := labelSuffixForDPUDevice(dpuDevice)

			node, err := getTenantNode(ctx, dpuClusterClient[0], dpu.Name)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(node).NotTo(BeNil())
			if node == nil {
				return
			}
			g.Expect(node.Labels).To(HaveKeyWithValue(dpuFlavorTemplateNodeLabelKey, expected),
				"tenant Node %s should carry label %s=%s produced by templated node-labeling-flavortemplate.sh on DPUDevice %s",
				node.Name, dpuFlavorTemplateNodeLabelKey, expected, dpuDevice.Name)
		}
	}).WithTimeout(15 * time.Minute).WithPolling(time.Second).Should(Succeed())
}

// createHostOSInitDefaultFlavor creates the flavor the DPUDeployment full creation provisions with when
// the e2e config sets hostOSInitToggle: the suite flavor without DELAY_HOST_OS_INIT, so the DPU agent
// returns the parameter to its firmware default. The suite DPUSet provisioned with the hold, so the
// agent finds the parameter pending again in this cycle and requests a PowerCycle, and a completed
// run leaves the lab at the default.
func createHostOSInitDefaultFlavor(ctx context.Context, input *systemTestInput) *provisioningv1.DPUFlavor {
	flavor := input.dpuFlavor.DeepCopy()
	flavor.SetName(input.dpuFlavor.Name + "-host-os-init-default")
	flavor.SetLabels(CleanupScope.Suite)
	unsetDPUFlavorNVConfigParam(flavor, nvconfigutil.DelayHostOSInitParam)
	By("Creating the DPUFlavor " + flavor.Name + " without " + nvconfigutil.DelayHostOSInitParam + " for the DPUDeployment full creation")
	// The flavor is derived in code, so an existing object with this name is not known to carry
	// the same settings. The BeforeSuite cleanup removes suite-scoped leftovers of earlier runs,
	// so one here is an anomaly and the create fails on it.
	Expect(input.client.Create(ctx, flavor)).To(Succeed())
	return flavor
}
