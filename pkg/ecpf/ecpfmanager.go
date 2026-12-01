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

//go:generate mockgen -copyright_file ../../hack/boilerplate.go.txt -package mock -destination mock/manager.go . ECPFManager

package ecpf

import (
	"errors"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
)

// ErrRepresentorNotFound is returned when the lookup itself worked, but no ECPF candidate has the requested
// representor. For a VF this is the case as long as the VF was not created on the host.
var ErrRepresentorNotFound = errors.New("no representor found")

// ECPFManager is an interface for managing ECPF representors.
type ECPFManager interface {
	// GetRepresentorForPFServiceInterface returns the representor for the given PF ServiceInterface.
	GetRepresentorForPFServiceInterface(pfsi *dpuservicev1.PF) (string, error)
	// GetRepresentorForVFServiceInterface returns the representor for the given VF ServiceInterface.
	GetRepresentorForVFServiceInterface(vfsi *dpuservicev1.VF) (string, error)
}
