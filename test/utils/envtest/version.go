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

package envtest

import (
	_ "embed"
	"strings"
)

//go:embed kubernetes-version
var kubernetesVersion string

// KubernetesVersion returns the version shared by Make and the test suites.
func KubernetesVersion() string {
	return strings.TrimSpace(kubernetesVersion)
}
