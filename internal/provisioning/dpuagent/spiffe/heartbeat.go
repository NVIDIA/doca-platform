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

// Package spiffe implements the DPU Agent SPIFFE heartbeat writer.
package spiffe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/dpuheartbeat"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	probeInterval      = 30 * time.Second
	maxProbeMessageLen = 256
)

var errStaleDPU = errors.New("heartbeat lease is held by another DPU")

// Config holds the heartbeat writer dependencies.
type Config struct {
	Client       crclient.Client
	DPUName      string
	DPUNamespace string
	DPUUID       string
}

// Run renews the DPU's heartbeat Lease (dpuheartbeat.LeaseName) until ctx is canceled. A renewal
// failure is reported on the DPU as status.agentStatus.spiffe.lastProbeMessage and cleared once
// a renewal succeeds again, so the DPU is written only when that message changes.
func Run(ctx context.Context, cfg Config) {
	ticker := time.NewTicker(probeInterval)
	defer ticker.Stop()

	var reported *string
	for {
		reported = cfg.probeOnce(ctx, reported)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (cfg Config) probeOnce(ctx context.Context, reported *string) *string {
	// On shutdown the context is canceled; skip the probe so a canceled-context failure doesn't
	// write a misleading failure status as the agent stops.
	if ctx.Err() != nil {
		return reported
	}
	message := ""
	if err := cfg.renewLease(ctx); err != nil {
		if ctx.Err() != nil {
			return reported
		}
		if errors.Is(err, errStaleDPU) {
			klog.Errorf("SPIFFE heartbeat: %v, expected holder %s; skipping", err, cfg.DPUUID)
			return reported
		}
		klog.ErrorS(err, "SPIFFE heartbeat failed to renew the lease")
		message = truncateProbeMessage(err.Error())
	}
	if reported != nil && *reported == message {
		return reported
	}
	if err := cfg.reportProbeMessage(ctx, message); err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
			klog.V(2).ErrorS(err, "SPIFFE heartbeat status patch denied", "message", message)
		} else {
			klog.ErrorS(err, "SPIFFE heartbeat status patch failed", "message", message)
		}
		return reported
	}
	return &message
}

func (cfg Config) renewLease(ctx context.Context) error {
	lease := &coordinationv1.Lease{}
	key := types.NamespacedName{Namespace: cfg.DPUNamespace, Name: dpuheartbeat.LeaseName(cfg.DPUName)}
	if err := cfg.Client.Get(ctx, key, lease); err != nil {
		return fmt.Errorf("get lease %s: %w", key.Name, err)
	}
	if ptr.Deref(lease.Spec.HolderIdentity, "") != cfg.DPUUID {
		return errStaleDPU
	}
	lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(time.Now()))
	if err := cfg.Client.Update(ctx, lease); err != nil {
		return fmt.Errorf("renew lease %s: %w", key.Name, err)
	}
	return nil
}

// reportProbeMessage also removes the lastProbeTime that older agents wrote on every heartbeat.
func (cfg Config) reportProbeMessage(ctx context.Context, message string) error {
	dpu := &provisioningv1.DPU{}
	if err := cfg.Client.Get(ctx, types.NamespacedName{Namespace: cfg.DPUNamespace, Name: cfg.DPUName}, dpu); err != nil {
		return fmt.Errorf("get DPU: %w", err)
	}
	if string(dpu.UID) != cfg.DPUUID {
		return nil
	}
	var spiffe any
	if message != "" {
		spiffe = map[string]any{"lastProbeTime": nil, "lastProbeMessage": message}
	} else if dpu.Status.AgentStatus == nil || dpu.Status.AgentStatus.Spiffe == nil {
		return nil
	}
	body, err := json.Marshal(map[string]any{
		"status": map[string]any{"agentStatus": map[string]any{"spiffe": spiffe}},
	})
	if err != nil {
		return fmt.Errorf("marshaling spiffe status patch: %w", err)
	}
	obj := &provisioningv1.DPU{ObjectMeta: metav1.ObjectMeta{Name: cfg.DPUName, Namespace: cfg.DPUNamespace}}
	return cfg.Client.Status().Patch(ctx, obj, crclient.RawPatch(types.MergePatchType, body))
}

func truncateProbeMessage(message string) string {
	message = strings.TrimSpace(message)
	if len(message) <= maxProbeMessageLen {
		return message
	}
	return message[:maxProbeMessageLen]
}
