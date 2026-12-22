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

package state

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const waitingForBFBRegistryMessage = "waiting for every serving BFB registry replica to have the required files"

func bf3CFGRegistryPath(dpu *provisioningv1.DPU) string {
	return path.Join("/bfb", BFCFGDir, artifactID(dpu))
}

func buildBF4UserDataRegistryPath(dpu *provisioningv1.DPU) string {
	return path.Join("/bfb", UserDataDir, artifactID(dpu))
}

func buildBF4SeedISORegistryPath(dpu *provisioningv1.DPU) string {
	return path.Join(buildBF4UserDataRegistryPath(dpu), "seed.iso")
}

func prepareBF3RegistryArtifact(
	ctx context.Context,
	dpu *provisioningv1.DPU,
	content []byte,
	state *provisioningv1.DPUStatus,
	ctrlCtx *dutil.ControllerContext,
) (string, error) {
	return distributeRegistryArtifact(
		ctx,
		dpu,
		content,
		dpu.Status.BFBFile,
		bf3CFGRegistryPath(dpu),
		state,
		ctrlCtx,
	)
}

// PrepareBF4RegistryArtifact builds seed.iso in a scratch directory, uploads it to every
// reachable registry replica, and verifies both the OS ISO and seed.iso on serving replicas.
func PrepareBF4RegistryArtifact(
	ctx context.Context,
	dpu *provisioningv1.DPU,
	artifact dutil.BF4Artifact,
	state *provisioningv1.DPUStatus,
	ctrlCtx *dutil.ControllerContext,
) (string, error) {
	osISOPath, err := getBlueFieldSoftwareOSISOPath(ctx, dpu, ctrlCtx)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(
			provisioningv1.DPUCondBFBPrepared.String(),
			err,
			"FailedToGetBlueFieldSoftwareOSISO",
			err.Error(),
		))
		return "", err
	}

	seedISO, err := generateBF4SeedISO(artifact)
	if err != nil {
		err = fmt.Errorf("generate BF4 seed ISO: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(
			provisioningv1.DPUCondBFBPrepared.String(),
			err,
			"FailedToGenerateBF4SeedISO",
			err.Error(),
		))
		return "", err
	}

	return distributeRegistryArtifact(
		ctx,
		dpu,
		seedISO,
		osISOPath,
		buildBF4SeedISORegistryPath(dpu),
		state,
		ctrlCtx,
	)
}

func getBlueFieldSoftwareOSISOPath(
	ctx context.Context,
	dpu *provisioningv1.DPU,
	ctrlCtx *dutil.ControllerContext,
) (string, error) {
	if dpu.Spec.BlueFieldSoftware == nil || *dpu.Spec.BlueFieldSoftware == "" {
		return "", errors.New("DPU has no BlueFieldSoftware reference")
	}
	bfs := &provisioningv1.BlueFieldSoftware{}
	key := types.NamespacedName{Namespace: dpu.Namespace, Name: *dpu.Spec.BlueFieldSoftware}
	if err := ctrlCtx.Get(ctx, key, bfs); err != nil {
		return "", fmt.Errorf("get BlueFieldSoftware %s: %w", key, err)
	}
	if bfs.Status.DownloadedComponents.OsIso == "" {
		return "", fmt.Errorf("BlueFieldSoftware %s has no downloaded OS ISO path", key)
	}
	return bfs.Status.DownloadedComponents.OsIso, nil
}

// generateBF4SeedISO creates the cloud-init ISO in a temporary directory and returns its bytes.
// The node-local layout uploads only the final ISO and leaves no per-DPU file on controller storage.
func generateBF4SeedISO(artifact dutil.BF4Artifact) ([]byte, error) {
	temporaryDir, err := os.MkdirTemp("", "dpf-bf4-seed-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(temporaryDir) }()

	isoPath, err := dutil.MkIso(filepath.Join(temporaryDir, "seed"), "cidata", []dutil.IsoRootFile{
		{Name: "user-data", Data: artifact.UserData},
		{Name: "meta-data", Data: []byte{}},
		{Name: "network-config", Data: artifact.NetworkConfig},
	})
	if err != nil {
		return nil, err
	}
	return os.ReadFile(isoPath)
}

// distributeRegistryArtifact uploads a per-DPU artifact to every reachable replica and waits
// until every serving replica has both the image and artifact.
func distributeRegistryArtifact(
	ctx context.Context,
	dpu *provisioningv1.DPU,
	content []byte,
	imagePath string,
	artifactPath string,
	state *provisioningv1.DPUStatus,
	ctrlCtx *dutil.ControllerContext,
) (string, error) {
	replicas, err := bfbregistry.ListReplicas(
		ctx,
		ctrlCtx.Client,
		ctrlCtx.Options.BFBRegistryNamespace,
	)
	if err != nil {
		return "", waitForBFBRegistry(ctx, dpu, state, ctrlCtx, []string{err.Error()})
	}

	uploadFailures := map[string]error{}
	for i := range replicas.Reachable {
		replica := &replicas.Reachable[i]
		if err := ctrlCtx.BFBRegistryClient.Put(ctx, replica.Status.PodIP, artifactPath, content); err != nil {
			uploadFailures[replica.Name] = err
			log.FromContext(ctx).Error(err, "Failed to upload DPU artifact to registry replica",
				"registryPod", replica.Name,
				"artifact", artifactPath,
				"serving", isServingRegistryReplica(replica.Name, replicas.Serving))
		}
	}

	// Refresh the serving set so replicas that became ready during the uploads are
	// also checked before provisioning starts.
	replicas, err = bfbregistry.ListReplicas(
		ctx,
		ctrlCtx.Client,
		ctrlCtx.Options.BFBRegistryNamespace,
	)
	if err != nil {
		return "", waitForBFBRegistry(ctx, dpu, state, ctrlCtx, []string{err.Error()})
	}

	failures := verifyRegistryFiles(ctx, ctrlCtx.BFBRegistryClient, replicas.Serving,
		imagePath, artifactPath, uploadFailures)
	if len(replicas.Serving) == 0 {
		failures = append(failures, "no serving registry replicas")
	}
	if len(failures) != 0 {
		return "", waitForBFBRegistry(ctx, dpu, state, ctrlCtx, failures)
	}

	log.FromContext(ctx).Info("DPU artifact is available on every serving registry replica",
		"artifact", artifactPath,
		"servingReplicas", len(replicas.Serving))
	return artifactPath, nil
}

// verifyRegistryFiles checks the provisioning image and per-DPU artifact on every serving
// replica. A failed upload suppresses HEAD requests to that replica and is reported directly.
func verifyRegistryFiles(
	ctx context.Context,
	registryClient bfbregistry.Client,
	servingReplicas []corev1.Pod,
	imagePath string,
	artifactPath string,
	uploadFailures map[string]error,
) []string {
	var failures []string
	for i := range servingReplicas {
		replica := &servingReplicas[i]
		if err := uploadFailures[replica.Name]; err != nil {
			failures = append(failures, fmt.Sprintf("%s: upload: %v", replica.Name, err))
			continue
		}
		if err := registryClient.Head(ctx, replica.Status.PodIP, imagePath); err != nil {
			failures = append(failures, fmt.Sprintf("%s: provisioning image: %v", replica.Name, err))
			continue
		}
		if err := registryClient.Head(ctx, replica.Status.PodIP, artifactPath); err != nil {
			failures = append(failures, fmt.Sprintf("%s: DPU artifact: %v", replica.Name, err))
		}
	}
	return failures
}

func waitForBFBRegistry(
	ctx context.Context,
	dpu *provisioningv1.DPU,
	state *provisioningv1.DPUStatus,
	ctrlCtx *dutil.ControllerContext,
	failures []string,
) error {
	details := strings.Join(failures, "; ")
	err := errors.New(waitingForBFBRegistryMessage)
	cutil.SetDPUCondition(state, cutil.NewCondition(
		provisioningv1.DPUCondBFBPrepared.String(),
		err,
		provisioningv1.DPUReasonWaitingForBFBRegistry,
		waitingForBFBRegistryMessage,
	))
	ctrlCtx.Recorder.Eventf(dpu, corev1.EventTypeWarning,
		provisioningv1.DPUReasonWaitingForBFBRegistry,
		"BFB registry replicas are not ready: %s", details)
	log.FromContext(ctx).Error(err, "DPU is waiting for BFB registry replicas", "failures", details)
	return fmt.Errorf("waiting for BFB registry replicas: %s", details)
}

// removeRegistryArtifact deletes the per-DPU file from every reachable replica. Failures on
// serving replicas block DPU deletion; failures on non-serving replicas are logged and ignored.
func removeRegistryArtifact(
	ctx context.Context,
	dpu *provisioningv1.DPU,
	ctrlCtx *dutil.ControllerContext,
) error {
	replicas, err := bfbregistry.ListReplicas(
		ctx,
		ctrlCtx.Client,
		ctrlCtx.Options.BFBRegistryNamespace,
	)
	if err != nil {
		return err
	}

	artifactPath := bf3CFGRegistryPath(dpu)
	if dpu.Status.DPUType == provisioningv1.DPUTypeBlueField4 ||
		dpu.Status.DPUType == provisioningv1.DPUTypeBlueField4CMX {
		// nginx removes a WebDAV directory only when the request URI ends in "/".
		artifactPath = buildBF4UserDataRegistryPath(dpu) + "/"
	}
	var servingFailures []string
	for i := range replicas.Reachable {
		replica := &replicas.Reachable[i]
		err := ctrlCtx.BFBRegistryClient.Delete(ctx, replica.Status.PodIP, artifactPath)
		if err == nil {
			continue
		}
		isServing := isServingRegistryReplica(replica.Name, replicas.Serving)
		log.FromContext(ctx).Error(err, "Failed to delete DPU artifact from registry replica",
			"registryPod", replica.Name,
			"artifact", artifactPath,
			"serving", isServing)
		if isServing {
			servingFailures = append(servingFailures, fmt.Sprintf("%s: %v", replica.Name, err))
		}
	}
	if len(servingFailures) != 0 {
		return fmt.Errorf("delete DPU artifact from serving registry replicas: %s",
			strings.Join(servingFailures, "; "))
	}

	log.FromContext(ctx).Info("Deleted DPU artifact from reachable registry replicas",
		"artifact", artifactPath,
		"reachableReplicas", len(replicas.Reachable))
	return nil
}

func isServingRegistryReplica(name string, servingReplicas []corev1.Pod) bool {
	for i := range servingReplicas {
		if servingReplicas[i].Name == name {
			return true
		}
	}
	return false
}
