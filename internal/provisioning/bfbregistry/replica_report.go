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

package bfbregistry

import (
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/types"
)

// AnnotationPrefix is the prefix of the annotations that a registry replica sets on its own Pod,
// one for each BFB or BlueFieldSoftware resource it holds files for. The rest of the key is the
// resource UID because a namespace and a name together can exceed the annotation key length limit.
const AnnotationPrefix = "bfb.provisioning.dpu.nvidia.com/"

// FileState is the state of a file on one registry replica. A missing annotation means that the
// download is in progress or has not started.
type FileState string

const (
	// FileStateReady means that the file is complete on the replica.
	FileStateReady FileState = "ready"
	// FileStateFailed means that the replica exhausted the current download attempts.
	FileStateFailed FileState = "failed"
	// FileStateRetryAcknowledged means that the replica received the controller's retry request.
	FileStateRetryAcknowledged FileState = "retryAcknowledged"
	// FileStateReleasing means that the replica no longer advertises the file as available and
	// retains its path only until local cleanup completes.
	FileStateReleasing FileState = "releasing"
)

// AnnotationKey returns the annotation key of the resource with the given UID.
func AnnotationKey(uid types.UID) string {
	return AnnotationPrefix + string(uid)
}

// UIDFromAnnotationKey returns the resource UID encoded in a registry annotation key.
func UIDFromAnnotationKey(key string) (types.UID, bool) {
	uid, ok := strings.CutPrefix(key, AnnotationPrefix)
	return types.UID(uid), ok && uid != ""
}

// AnnotatedUIDs returns the sorted UIDs of all resources that have an annotation in annotations.
func AnnotatedUIDs(annotations map[string]string) []types.UID {
	var uids []types.UID
	for key := range annotations {
		if uid, ok := UIDFromAnnotationKey(key); ok {
			uids = append(uids, uid)
		}
	}
	slices.Sort(uids)
	return uids
}
