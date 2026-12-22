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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
)

// This file defines the registry-agent's internal conventions for naming and
// locating BlueFieldSoftware artifacts, and parses platform bundle unpack results.
type softwareComponentType string

const (
	softwareComponentPlatformFWBundle softwareComponentType = "platformpldmfwbundle"
	softwareComponentOSISO            softwareComponentType = "osiso"
	softwareComponentNICFW            softwareComponentType = "nicfw"

	maxReadableOwnerLength = 80
	// Leave room below NAME_MAX for the random suffix used by temporary downloads.
	maxManagedArtifactNameLength = 220
	uidHashLength                = 16
	truncatedNameHashLength      = 8
)

// isHTTPURL reports whether value is an HTTP or HTTPS URL.
func isHTTPURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

func filenameFromHTTPURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Path == "" {
		return ""
	}
	base := path.Base(strings.TrimSuffix(u.Path, "/"))
	if base == "." || base == "/" || base == "" || base == ".." ||
		strings.HasPrefix(base, "..") || strings.ContainsAny(base, `/\`) {
		return ""
	}
	return base
}

func componentTaskName(
	bfs provisioningv1.BlueFieldSoftware,
	componentType softwareComponentType,
) string {
	return managedArtifactName(componentOwnerName(bfs), string(componentType))
}

// legacyComponentTaskName returns the filename generated before artifacts became UID-scoped.
func legacyComponentTaskName(
	bfs provisioningv1.BlueFieldSoftware,
	componentType softwareComponentType,
) string {
	return fmt.Sprintf("%s-%s-%s", bfs.Namespace, bfs.Name, componentType)
}

func componentOwnerName(bfs provisioningv1.BlueFieldSoftware) string {
	readable := fmt.Sprintf("%s-%s", bfs.Namespace, bfs.Name)
	readable = truncateToBytes(readable, maxReadableOwnerLength)
	// The marker identifies agent-managed files; the UID hash prevents a recreated
	// resource from adopting files left by the previous object.
	return fmt.Sprintf("%s-uid-%s", readable, shortHash(string(bfs.UID), uidHashLength))
}

func componentDownloadFilename(
	bfs *provisioningv1.BlueFieldSoftware,
	componentType softwareComponentType,
	specValue string,
) string {
	if name := filenameFromHTTPURL(specValue); name != "" {
		return managedArtifactName(componentOwnerName(*bfs), name)
	}
	return componentTaskName(*bfs, componentType)
}

func managedArtifactName(owner, base string) string {
	maxBaseLength := maxManagedArtifactNameLength - len(owner) - 1
	return owner + "-" + boundedBaseName(base, maxBaseLength)
}

func boundedBaseName(name string, maxLength int) string {
	if len(name) <= maxLength {
		return name
	}
	hash := shortHash(name, truncatedNameHashLength)
	extension := filepath.Ext(name)
	if len(extension) > 16 {
		extension = ""
	}
	stem := strings.TrimSuffix(name, extension)
	stemLength := maxLength - len(hash) - len(extension) - 1
	return truncateToBytes(stem, stemLength) + "-" + hash + extension
}

func truncateToBytes(value string, maxLength int) string {
	if len(value) <= maxLength {
		return value
	}
	for len(value) > maxLength {
		_, size := utf8.DecodeLastRuneInString(value)
		value = value[:len(value)-size]
	}
	return value
}

func shortHash(value string, length int) string {
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum)[:length]
}

func componentPath(baseDir string, componentType softwareComponentType, fileName string) string {
	if componentType == softwareComponentOSISO {
		return filepath.Join(string(filepath.Separator), baseDir, fileName)
	}
	return filepath.Join(string(filepath.Separator), baseDir, "components", fileName)
}

func componentExtractionDir(
	baseDir string,
	bfs *provisioningv1.BlueFieldSoftware,
) string {
	if bfs == nil {
		return ""
	}
	name := componentTaskName(*bfs, softwareComponentPlatformFWBundle)
	return filepath.Join(string(filepath.Separator), baseDir, "components", name+"-extracted")
}

// unpackedComponent is one component reported by fwpkg_unpack.py.
type unpackedComponent struct {
	ComponentVersionString string `json:"componentVersionString"`
	FWImage                string `json:"fwImage"`
}

type unpackOutput struct {
	FirmwareDeviceRecords []unpackFirmwareDeviceRecord `json:"FirmwareDeviceRecords"`
}

type unpackFirmwareDeviceRecord struct {
	Components []unpackComponent `json:"Components"`
}

type unpackComponent struct {
	ComponentVersionString string `json:"ComponentVersionString"`
	FWImage                string `json:"FWImage"`
}

func parseUnpackOutput(stdout string) ([]unpackedComponent, error) {
	if stdout == "" {
		return nil, nil
	}
	var output unpackOutput
	if err := json.Unmarshal([]byte(stdout), &output); err != nil {
		return nil, fmt.Errorf("parse stdout json: %w", err)
	}

	components := make([]unpackedComponent, 0)
	seen := map[unpackedComponent]struct{}{}
	for _, record := range output.FirmwareDeviceRecords {
		for _, value := range record.Components {
			component := unpackedComponent(value)
			if component.ComponentVersionString == "" && component.FWImage == "" {
				continue
			}
			if _, ok := seen[component]; ok {
				continue
			}
			seen[component] = struct{}{}
			components = append(components, component)
		}
	}
	return components, nil
}

func getNICFirmwareInfo(components []unpackedComponent) (path, version string, found bool) {
	for _, component := range components {
		if strings.Contains(strings.ToUpper(filepath.Base(component.FWImage)), "CX9") {
			path = component.FWImage
			version = component.ComponentVersionString
			found = true
		}
	}
	return path, version, found
}
