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

package registryagent

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"

	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Readiness implements catch-up readiness and latches after its first success.
type Readiness struct {
	client         client.Client
	files          *FileStore
	podAnnotations *PodAnnotationStore
	startup        *StartupState
	latched        atomic.Bool
}

// NewReadiness creates a readiness check that waits for startup recovery and validates every
// resource already marked Ready by the provisioning controllers.
func NewReadiness(
	kubeClient client.Client,
	files *FileStore,
	podAnnotations *PodAnnotationStore,
	startup *StartupState,
) *Readiness {
	return &Readiness{
		client:         kubeClient,
		files:          files,
		podAnnotations: podAnnotations,
		startup:        startup,
	}
}

// Check verifies that this replica has the reports and files required for all resources that
// are already Ready. After the first successful check, readiness remains latched.
func (r *Readiness) Check(req *http.Request) error {
	if r.latched.Load() {
		return nil
	}
	if !r.startup.Complete() {
		return fmt.Errorf("startup scan has not completed")
	}

	ctx := context.Background()
	if req != nil {
		ctx = req.Context()
	}
	list := &provisioningv1.BFBList{}
	if err := r.client.List(ctx, list); err != nil {
		return fmt.Errorf("list BFBs for readiness: %w", err)
	}
	for i := range list.Items {
		bfb := &list.Items[i]
		if bfb.Status.Phase != provisioningv1.BFBReady {
			continue
		}
		if err := r.readyBFB(bfb); err != nil {
			return err
		}
	}
	softwareList := &provisioningv1.BlueFieldSoftwareList{}
	if err := r.client.List(ctx, softwareList); err != nil {
		return fmt.Errorf("list BlueFieldSoftware resources for readiness: %w", err)
	}
	for i := range softwareList.Items {
		bfs := &softwareList.Items[i]
		if bfs.Status.Phase != provisioningv1.BlueFieldSoftwareReady {
			continue
		}
		if err := r.readyBlueFieldSoftware(bfs); err != nil {
			return err
		}
	}
	r.latched.Store(true)
	return nil
}

func (r *Readiness) readyBFB(bfb *provisioningv1.BFB) error {
	value, exists := r.podAnnotations.Value(bfbregistry.AnnotationKey(bfb.UID))
	if !exists {
		return fmt.Errorf("BFB %s/%s has no local annotation", bfb.Namespace, bfb.Name)
	}
	annotation, err := bfbregistry.DecodeBFBAnnotation(value)
	if err != nil {
		return fmt.Errorf("decode annotation of BFB %s/%s: %w", bfb.Namespace, bfb.Name, err)
	}
	if annotation.Namespace != bfb.Namespace ||
		annotation.Name != bfb.Name ||
		annotation.FileName != bfb.Status.FileName ||
		annotation.State != bfbregistry.FileStateReady {
		return fmt.Errorf("BFB %s/%s local annotation does not match", bfb.Namespace, bfb.Name)
	}
	info, exists, err := r.files.stat(bfb.Status.FileName)
	if err != nil {
		return fmt.Errorf("stat BFB %s/%s for readiness: %w", bfb.Namespace, bfb.Name, err)
	}
	if !exists {
		return fmt.Errorf("BFB %s/%s local file is missing", bfb.Namespace, bfb.Name)
	}
	if annotation.Size != info.Size() {
		return fmt.Errorf("BFB %s/%s local file size does not match its annotation", bfb.Namespace, bfb.Name)
	}
	return nil
}

func (r *Readiness) readyBlueFieldSoftware(bfs *provisioningv1.BlueFieldSoftware) error {
	value, exists := r.podAnnotations.Value(bfbregistry.AnnotationKey(bfs.UID))
	if !exists {
		return fmt.Errorf("BlueFieldSoftware %s/%s has no local replica report",
			bfs.Namespace, bfs.Name)
	}
	annotation, err := bfbregistry.DecodeBlueFieldSoftwareAnnotation(value)
	if err != nil {
		return fmt.Errorf("decode replica report of BlueFieldSoftware %s/%s: %w",
			bfs.Namespace, bfs.Name, err)
	}
	if annotation.Namespace != bfs.Namespace || annotation.Name != bfs.Name {
		return fmt.Errorf("BlueFieldSoftware %s/%s local replica report does not match",
			bfs.Namespace, bfs.Name)
	}
	if isHTTPURL(bfs.Spec.OsIso) {
		if err := r.readySoftwareComponent(
			bfs,
			annotation,
			bfbregistry.BlueFieldSoftwareComponentOSISO,
			bfs.Status.DownloadedComponents.OsIso,
		); err != nil {
			return err
		}
	}
	nicURL := ptr.Deref(bfs.Spec.NicFw, "")
	platformURL := ptr.Deref(bfs.Spec.PlatformPldmFwBundle, "")
	if isHTTPURL(nicURL) || platformURL != "" {
		if err := r.readySoftwareComponent(
			bfs,
			annotation,
			bfbregistry.BlueFieldSoftwareComponentNicFw,
			bfs.Status.DownloadedComponents.NicFw,
		); err != nil {
			return err
		}
	}
	return nil
}

func (r *Readiness) readySoftwareComponent(
	bfs *provisioningv1.BlueFieldSoftware,
	annotation *bfbregistry.BlueFieldSoftwareAnnotation,
	component bfbregistry.BlueFieldSoftwareComponent,
	publishedPath string,
) error {
	status, exists := annotation.Components[component]
	if !exists || status.State != bfbregistry.FileStateReady {
		return fmt.Errorf("BlueFieldSoftware %s/%s component %s is not ready on this replica",
			bfs.Namespace, bfs.Name, component)
	}
	if status.Path != publishedPath {
		return fmt.Errorf(
			"BlueFieldSoftware %s/%s component %s local path %q does not match published path %q",
			bfs.Namespace, bfs.Name, component, status.Path, publishedPath)
	}
	info, exists, err := newBlueFieldSoftwareFiles(r.files).statPath(status.Path)
	if err != nil {
		return fmt.Errorf("stat BlueFieldSoftware %s/%s component %s: %w",
			bfs.Namespace, bfs.Name, component, err)
	}
	if !exists {
		return fmt.Errorf("BlueFieldSoftware %s/%s component %s file is missing",
			bfs.Namespace, bfs.Name, component)
	}
	if status.Size != info.Size() {
		return fmt.Errorf("BlueFieldSoftware %s/%s component %s size does not match its report",
			bfs.Namespace, bfs.Name, component)
	}
	return nil
}
