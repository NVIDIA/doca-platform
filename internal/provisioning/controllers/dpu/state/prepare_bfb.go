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

package state

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	operatorv1 "github.com/nvidia/doca-platform/api/operator/v1alpha1"
	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	dutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/dpu/util"
	cutil "github.com/nvidia/doca-platform/internal/provisioning/controllers/util"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	BFCFGDir    = "bfcfg"
	UserDataDir = "user-data"
)

// artifactID identifies the provisioning artifacts a single DPU owns on the shared BFB volume.
func artifactID(dpu *provisioningv1.DPU) string {
	return fmt.Sprintf("%s_%s_%s", dpu.Namespace, dpu.Name, dpu.UID)
}

// BF3CFGFile returns the bf.cfg file written for a BlueField-3 DPU. The name carries no extension.
func BF3CFGFile(dpu *provisioningv1.DPU) string {
	return filepath.Join("/", cutil.BFBBaseDir, BFCFGDir, artifactID(dpu))
}

// BF4UserDataDir returns the directory of cloud-init seed artifacts written for a BlueField-4 DPU.
func BF4UserDataDir(dpu *provisioningv1.DPU) string {
	return filepath.Join("/", cutil.BFBBaseDir, UserDataDir, artifactID(dpu))
}

// RemoveArtifacts deletes the artifacts a DPU owns on the shared BFB volume. Both kinds are removed
// regardless of DPU type, as the DPUDevice carrying that type may already be gone.
func RemoveArtifacts(dpu *provisioningv1.DPU) error {
	cfgFile := BF3CFGFile(dpu)
	if err := cutil.RemoveFileEx(cfgFile); err != nil {
		return fmt.Errorf("failed to remove BF3 config file at %s: %w", cfgFile, err)
	}

	userDataDir := BF4UserDataDir(dpu)
	if err := cutil.RemoveAllEx(userDataDir); err != nil {
		return fmt.Errorf("failed to remove BF4 user-data directory at %s: %w", userDataDir, err)
	}

	return nil
}

func prepareBF4ISO(ctx context.Context, dpu *provisioningv1.DPU, artifact dutil.BF4Artifact, state *provisioningv1.DPUStatus) (string, error) {
	logger := log.FromContext(ctx)
	userDataBasePath := BF4UserDataDir(dpu)
	if err := os.MkdirAll(userDataBasePath, os.ModePerm); err != nil {
		err = fmt.Errorf("failed to create directory %s: %w", userDataBasePath, err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToCreateDirectory", err.Error()))
		return "", err
	}

	userDataPath := filepath.Join(userDataBasePath, UserDataDir)

	if err := cutil.RemoveFileEx(userDataPath); err != nil {
		err = fmt.Errorf("failed to remove user-data at %s: %w", userDataPath, err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToRemoveUserData", err.Error()))
		return "", err
	}

	logger.Info(fmt.Sprintf("write user-data to %s", userDataPath))
	if err := os.WriteFile(userDataPath, artifact.UserData, os.ModePerm); err != nil {
		err = fmt.Errorf("failed to write user-data to %s: %w", userDataPath, err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToWriteUserData", err.Error()))
		return "", err
	}

	networkCfgPath := filepath.Join(userDataBasePath, "network-config")
	if err := cutil.RemoveFileEx(networkCfgPath); err != nil {
		err = fmt.Errorf("failed to remove network-config at %s: %w", networkCfgPath, err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToRemoveNetworkCfg", err.Error()))
		return "", err
	}
	logger.Info(fmt.Sprintf("write network-config to %s", networkCfgPath))
	if err := os.WriteFile(networkCfgPath, artifact.NetworkConfig, os.ModePerm); err != nil {
		err = fmt.Errorf("failed to write network-config to %s: %w", networkCfgPath, err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToWriteNetworkCfg", err.Error()))
		return "", err
	}

	isoBasePath := filepath.Join(userDataBasePath, "seed")
	isoPath := isoBasePath + ".iso"

	if err := cutil.RemoveFileEx(isoPath); err != nil {
		err = fmt.Errorf("failed to remove ISO image at %s: %w", isoPath, err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToRemoveISO", err.Error()))
		return "", err
	}
	logger.Info(fmt.Sprintf("create ISO image at %s", isoPath))

	// Match mkisofs argument order: user-data meta-data network-config
	createdPath, err := dutil.MkIso(isoBasePath, "cidata", []dutil.IsoRootFile{
		{Name: "user-data", Data: artifact.UserData},
		{Name: "meta-data", Data: []byte{}},
		{Name: "network-config", Data: artifact.NetworkConfig},
	})

	if err != nil {
		err = fmt.Errorf("failed to create ISO image at %s: %w", isoPath, err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToCreateISO", err.Error()))
		return "", err
	}

	return createdPath, nil
}

func prepareBF3BFB(ctx context.Context, dpu *provisioningv1.DPU, bfCFG []byte, state *provisioningv1.DPUStatus) (string, error) {
	logger := log.FromContext(ctx)
	bfCFGPath := BF3CFGFile(dpu)
	if err := os.MkdirAll(filepath.Dir(bfCFGPath), os.ModePerm); err != nil {
		err = fmt.Errorf("failed to create directory %s: %w", filepath.Dir(bfCFGPath), err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToCreateDirectory", err.Error()))
		return "", err
	}

	logger.Info(fmt.Sprintf("write bf.cfg to %s", bfCFGPath))
	if err := os.WriteFile(bfCFGPath, bfCFG, os.ModePerm); err != nil {
		err = fmt.Errorf("failed to write bf.cfg to %s: %w", bfCFGPath, err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToPushBFCFG", err.Error()))
		return "", err
	}

	return bfCFGPath, nil
}

// ensureRBAC creates the per-DPU Role and RoleBinding for the DPU agent and returns
// the bootstrap credential to embed in the agent kubeconfig: a bootstrap token, or a
// ServiceAccount token when DPFOperatorConfig selects ServiceAccountToken. SPIFFE-mode
// DPUs authenticate with a SPIRE-issued JWT-SVID instead, so they bind the literal
// SPIFFE-ID subject and return an empty token (the cloud-init render then omits the
// bootstrap kubeconfig).
func ensureRBAC(ctx context.Context, ctrlCtx *dutil.ControllerContext, dpu *provisioningv1.DPU, dpuDevice *provisioningv1.DPUDevice) (string, error) {
	if err := cutil.EnsureDPUAgentRole(ctx, ctrlCtx.Client, dpu, dpuDevice, ctrlCtx.Options.CATrustBundleConfigMapName); err != nil {
		return "", err
	}

	if cutil.IsSpiffeDPU(dpu) {
		return "", nil
	}

	var provCfg *operatorv1.ProvisioningControllerConfiguration
	if ctrlCtx.DPFOperatorConfig != nil {
		provCfg = ctrlCtx.DPFOperatorConfig.Spec.ProvisioningController
	}
	if provCfg.GetDPUAgentBootstrapCredential() == operatorv1.DPUAgentBootstrapCredentialServiceAccountToken {
		token, err := cutil.CreateDPUAgentServiceAccountToken(ctx, ctrlCtx.Client, dpu)
		if err != nil {
			return "", fmt.Errorf("creating DPU agent ServiceAccount token: %w", err)
		}
		return token, nil
	}

	token, err := cutil.CreateDPUAgentBootstrapToken(ctx, ctrlCtx.Client, dpu)
	if err != nil {
		return "", fmt.Errorf("creating DPU agent bootstrap token: %w", err)
	}
	return token, nil
}

// kubeadmJoinSecret returns the DPU's kubeadm join Secret, or nil when it does
// not exist.
func kubeadmJoinSecret(ctx context.Context, ctrlCtx *dutil.ControllerContext, dpu *provisioningv1.DPU) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	err := ctrlCtx.Client.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: cutil.KubeadmJoinSecretName(dpu.Name)}, secret)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get kubeadm join secret: %w", err)
	}
	return secret, nil
}

// usableJoinSecret reports whether the Secret is already owned by this DPU and
// carries a join command, so PrepareBFB can reuse it without minting a new
// bootstrap token. Ownership is matched on ownerReference UID: the plain
// reference SetOwnerReference writes carries no Controller flag, so
// metav1.IsControlledBy would never match.
func usableJoinSecret(secret *corev1.Secret, dpu *provisioningv1.DPU) bool {
	if secret == nil || len(secret.Data["join"]) == 0 {
		return false
	}
	for _, ref := range secret.OwnerReferences {
		if ref.UID == dpu.UID {
			return true
		}
	}
	return false
}

// writeKubeadmJoinSecret persists a freshly minted join command for the DPU:
// it creates the join Secret when absent, and otherwise takes the existing
// Secret over — repointing it at the new token, re-adopting it onto this DPU,
// and resetting the renewal pacing annotation so the renewal step re-evaluates
// promptly.
func writeKubeadmJoinSecret(ctx context.Context, ctrlCtx *dutil.ControllerContext, dpu *provisioningv1.DPU, existing *corev1.Secret, joinCommand string) error {
	kubeadmSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cutil.KubeadmJoinSecretName(dpu.Name),
			Namespace: dpu.Namespace,
		},
		Data: map[string][]byte{
			"join": []byte(joinCommand),
		},
	}
	if err := controllerutil.SetOwnerReference(dpu, kubeadmSecret, ctrlCtx.Client.Scheme()); err != nil {
		return fmt.Errorf("failed to set owner reference on kubeadm join secret: %w", err)
	}
	if existing == nil {
		if err := ctrlCtx.Client.Create(ctx, kubeadmSecret); err != nil {
			return fmt.Errorf("failed to create kubeadm join secret: %w", err)
		}
		return nil
	}
	// Take over the existing Secret: repoint it at the new token, re-adopt
	// it onto this DPU, and reset the renewal pacing annotation so the
	// renewal step re-evaluates promptly.
	base := existing.DeepCopy()
	if existing.Data == nil {
		existing.Data = map[string][]byte{}
	}
	existing.Data["join"] = []byte(joinCommand)
	delete(existing.Annotations, provisioningv1.AnnotationNodeJoinTokenRenewNotBefore)
	existing.OwnerReferences = kubeadmSecret.OwnerReferences
	if err := ctrlCtx.Client.Patch(ctx, existing, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("failed to refresh kubeadm join secret: %w", err)
	}
	return nil
}

func PrepareBFB(ctx context.Context, dpu *provisioningv1.DPU, ctrlCtx *dutil.ControllerContext) (provisioningv1.DPUStatus, error) {
	state := dpu.Status.DeepCopy()
	flavor := &provisioningv1.DPUFlavor{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{
		Namespace: dpu.Namespace,
		Name:      dpu.Spec.DPUFlavor,
	}, flavor); err != nil {
		if apierrors.IsNotFound(err) {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "DPUFlavorNotFound", err.Error()))
			return *state, err
		}
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToGetFlavor", err.Error()))
		return *state, err
	}
	dc := &provisioningv1.DPUCluster{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Spec.Cluster.Namespace, Name: dpu.Spec.Cluster.Name}, dc); err != nil {
		if apierrors.IsNotFound(err) {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "DPUClusterNotFound", err.Error()))
			return *state, err
		}
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToGetDPUCluster", err.Error()))
		return *state, err
	}
	dpuNode := &provisioningv1.DPUNode{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUNodeName}, dpuNode); err != nil {
		if apierrors.IsNotFound(err) {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "DPUNodeNotFound", err.Error()))
			return *state, err
		}
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToGetDPUNode", err.Error()))
		return *state, err
	}

	// Reuse a join Secret this DPU already owns: every GenerateJoinCommand call
	// creates a bootstrap-token Secret in the DPU cluster, so minting
	// unconditionally on each PrepareBFB retry orphans a token per attempt.
	// Only mint when there is no usable stored join command.
	existingJoinSecret, err := kubeadmJoinSecret(ctx, ctrlCtx, dpu)
	if err != nil {
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToCreateKubeadmSecret", err.Error()))
		return *state, err
	}
	if !usableJoinSecret(existingJoinSecret, dpu) {
		joinCommand, err := ctrlCtx.JoinCommandGenerator.GenerateJoinCommand(ctx, dc, dpu)
		if err != nil {
			err = fmt.Errorf("failed to generate join command: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToGenerateJoinCommand", err.Error()))
			return *state, err
		}
		if err := writeKubeadmJoinSecret(ctx, ctrlCtx, dpu, existingJoinSecret, joinCommand); err != nil {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToCreateKubeadmSecret", err.Error()))
			return *state, err
		}
	}

	dpuDevice := &provisioningv1.DPUDevice{}
	if err := ctrlCtx.Get(ctx, types.NamespacedName{Namespace: dpu.Namespace, Name: dpu.Spec.DPUDeviceName}, dpuDevice); err != nil {
		if apierrors.IsNotFound(err) {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "DPUDeviceNotFound", err.Error()))
			return *state, err
		}
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToGetDPUDevice", err.Error()))
		return *state, err
	}

	bootstrapToken, err := ensureRBAC(ctx, ctrlCtx, dpu, dpuDevice)
	if err != nil {
		err = fmt.Errorf("failed to ensure DPU agent RBAC: %w", err)
		cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToEnsureRBAC", err.Error()))
		return *state, err
	}

	artifactGenerator := ctrlCtx.DPUArtifactGenerator
	artifactRequest := dutil.DPUArtifactRequest{
		ControllerContext: ctrlCtx,
		DPU:               dpu,
		Flavor:            flavor,
		BootstrapToken:    bootstrapToken,
	}

	var artifactPath string
	var prepErr error
	if dpuDevice.Status.DPUType == provisioningv1.DPUTypeBlueField4 {
		artifact, err := artifactGenerator.GenerateBF4(ctx, artifactRequest)
		if err != nil {
			err = fmt.Errorf("failed to generate BF4 artifact: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToGenerateBF4Artifact", err.Error()))
			return *state, err
		}
		if ctrlCtx.Options.BFBRegistryNodeLocal {
			artifactPath, prepErr = PrepareBF4RegistryArtifact(ctx, dpu, artifact, state, ctrlCtx)
		} else {
			artifactPath, prepErr = prepareBF4ISO(ctx, dpu, artifact, state)
		}
	} else {
		// A BF3 install reads its DPUFlavor bf.cfg parameters, which can set the UEFI password.
		// When DPF manages that password, the keys are left out.
		artifactRequest.Flavor, err = flavorForUEFIPassword(ctx, ctrlCtx, dpu, dpuDevice, flavor)
		if err != nil {
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToGenerateBFConfig", err.Error()))
			return *state, err
		}
		cfg, err := artifactGenerator.GenerateBF3(ctx, artifactRequest)
		if err != nil {
			err = fmt.Errorf("failed to generate bf.cfg: %w", err)
			cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), err, "FailedToGenerateBFConfig", err.Error()))
			return *state, err
		}
		if ctrlCtx.Options.BFBRegistryNodeLocal {
			artifactPath, prepErr = prepareBF3RegistryArtifact(ctx, dpu, cfg, state, ctrlCtx)
		} else {
			artifactPath, prepErr = prepareBF3BFB(ctx, dpu, cfg, state)
		}
	}
	if prepErr != nil {
		return *state, prepErr
	}

	state.BFCFGFile = artifactPath
	cutil.SetDPUCondition(state, cutil.NewCondition(provisioningv1.DPUCondBFBPrepared.String(), nil, "", ""))
	state.Phase = provisioningv1.DPUOSInstalling
	// OS install submits a new task whenever RedfishTaskID is empty; an ID left over from an
	// earlier phase would be polled as the install task instead.
	state.RedfishTaskID = nil
	return *state, nil
}
