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

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"

	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type State interface {
	Handle(ctx context.Context, client client.Client) error
}

func GetBlueFieldSoftwareState(
	bfs *provisioningv1.BlueFieldSoftware,
	recorder record.EventRecorder,
	replicas *bfbregistry.Replicas,
) State {
	switch bfs.Status.Phase {
	case provisioningv1.BlueFieldSoftwareInitializing:
		return &blueFieldSoftwareInitializingState{
			bfs,
		}
	case provisioningv1.BlueFieldSoftwareDownloading:
		if replicas != nil {
			return &blueFieldSoftwareNodeLocalDownloadingState{
				bfs:             bfs,
				recorder:        recorder,
				servingReplicas: replicas.Serving,
			}
		}
		return &blueFieldSoftwareDownloadingState{
			bfs,
			recorder,
		}
	case provisioningv1.BlueFieldSoftwareExtracting:
		state := &blueFieldSoftwareExtractingState{
			bfs:      bfs,
			recorder: recorder,
		}
		if replicas != nil {
			state.nodeLocal = true
			state.servingReplicas = replicas.Serving
		}
		return state
	case provisioningv1.BlueFieldSoftwareReady:
		if replicas != nil {
			return &blueFieldSoftwareNodeLocalReadyState{
				bfs:             bfs,
				recorder:        recorder,
				servingReplicas: replicas.Serving,
			}
		}
		return &blueFieldSoftwareReadyState{
			bfs,
			recorder,
		}
	case provisioningv1.BlueFieldSoftwareDeleting:
		if replicas != nil {
			return &blueFieldSoftwareNodeLocalDeletingState{
				bfs:             bfs,
				recorder:        recorder,
				servingReplicas: replicas.Serving,
			}
		}
		return &blueFieldSoftwareDeletingState{
			bfs,
			recorder,
		}
	case provisioningv1.BlueFieldSoftwareError:
		return &blueFieldSoftwareErrorState{
			bfs:       bfs,
			nodeLocal: replicas != nil,
		}
	}

	return &blueFieldSoftwareInitializingState{
		bfs,
	}
}

func isDeleting(bfs *provisioningv1.BlueFieldSoftware) bool {
	return bfs != nil && !bfs.DeletionTimestamp.IsZero()
}
