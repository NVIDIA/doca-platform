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
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	provisioningv1 "github.com/nvidia/doca-platform/api/provisioning/v1alpha1"
	"github.com/nvidia/doca-platform/internal/provisioning/bfbregistry"
)

const unpackMetadataFile = ".registry-agent-unpack.json"

type unpackMetadata struct {
	FirmwareFile string `json:"firmwareFile"`
	Version      string `json:"version"`
}

type blueFieldSoftwareFiles struct {
	root       *FileStore
	components *FileStore
	inventory  *registryArtifactInventory
}

func newBlueFieldSoftwareFiles(root *FileStore) *blueFieldSoftwareFiles {
	files := &blueFieldSoftwareFiles{
		root:       root,
		components: NewFileStore(filepath.Join(root.dir, "components")),
	}
	files.inventory = newRegistryArtifactInventory(root)
	return files
}

func (f *blueFieldSoftwareFiles) ensureDirectories() error {
	if err := os.MkdirAll(f.root.dir, 0755); err != nil {
		return fmt.Errorf("create registry directory: %w", err)
	}
	if err := os.MkdirAll(f.components.dir, 0755); err != nil {
		return fmt.Errorf("create component directory: %w", err)
	}
	if err := f.inventory.ensureDirectory(); err != nil {
		return err
	}
	return nil
}

func (f *blueFieldSoftwareFiles) fileName(
	bfs *provisioningv1.BlueFieldSoftware,
	componentType softwareComponentType,
	componentURL string,
) string {
	return componentDownloadFilename(bfs, componentType, componentURL)
}

func (f *blueFieldSoftwareFiles) path(
	componentType softwareComponentType,
	fileName string,
) string {
	return componentPath(f.root.dir, componentType, fileName)
}

func (f *blueFieldSoftwareFiles) extractionDir(bfs *provisioningv1.BlueFieldSoftware) string {
	return componentExtractionDir(
		f.root.dir,
		bfs,
	)
}

func (f *blueFieldSoftwareFiles) statPath(path string) (os.FileInfo, bool, error) {
	if err := f.validatePath(path); err != nil {
		return nil, false, err
	}
	info, err := os.Stat(path)
	if err == nil {
		return info, true, nil
	}
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	return nil, false, err
}

func (f *blueFieldSoftwareFiles) createExtractionTemporary(finalDir string) (string, error) {
	return os.MkdirTemp(filepath.Dir(finalDir), filepath.Base(finalDir)+"-*.tmp")
}

func (f *blueFieldSoftwareFiles) publishExtraction(temporaryDir, finalDir string) error {
	if err := os.RemoveAll(finalDir); err != nil {
		return err
	}
	return os.Rename(temporaryDir, finalDir)
}

func (f *blueFieldSoftwareFiles) writeUnpackMetadata(
	extractionDir, firmwarePath, version string,
) error {
	value, err := json.Marshal(unpackMetadata{
		FirmwareFile: filepath.Base(firmwarePath),
		Version:      version,
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(extractionDir, unpackMetadataFile), value, 0644)
}

func (f *blueFieldSoftwareFiles) loadUnpackedNicFirmwareInfo(
	extractionDir string,
) (path, version string, size int64, found bool, err error) {
	value, err := os.ReadFile(filepath.Join(extractionDir, unpackMetadataFile))
	if os.IsNotExist(err) {
		return "", "", 0, false, nil
	}
	if err != nil {
		return "", "", 0, false, err
	}
	metadata := unpackMetadata{}
	if err := json.Unmarshal(value, &metadata); err != nil {
		return "", "", 0, false, nil
	}
	if metadata.FirmwareFile == "" ||
		metadata.FirmwareFile == "." ||
		metadata.FirmwareFile == ".." ||
		filepath.Base(metadata.FirmwareFile) != metadata.FirmwareFile ||
		strings.ContainsRune(metadata.FirmwareFile, '\x00') {
		return "", "", 0, false, nil
	}
	path = filepath.Join(extractionDir, metadata.FirmwareFile)
	if err := f.validatePath(path); err != nil {
		return "", "", 0, false, nil
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return "", "", 0, false, nil
	}
	if err != nil {
		return "", "", 0, false, err
	}
	if !info.Mode().IsRegular() {
		return "", "", 0, false, nil
	}
	return path, metadata.Version, info.Size(), true, nil
}

func (f *blueFieldSoftwareFiles) removePath(path string) error {
	if path == "" {
		return nil
	}
	if err := f.validatePath(path); err != nil {
		return err
	}
	if err := f.validateRemovalPath(path); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (f *blueFieldSoftwareFiles) removeExtraction(finalDir string) error {
	if err := f.validateExtractionDir(finalDir); err != nil {
		return err
	}
	if err := f.validateRemovalPath(finalDir); err != nil {
		return err
	}
	if err := os.RemoveAll(finalDir); err != nil {
		return err
	}
	parent := filepath.Dir(finalDir)
	prefix := filepath.Base(finalDir) + "-"
	return removeExtractionTemporaryDirectories(parent, func(name string) bool {
		return strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".tmp")
	})
}

func (f *blueFieldSoftwareFiles) removeAllExtractionTemporary() error {
	return removeExtractionTemporaryDirectories(f.components.dir, func(name string) bool {
		return strings.Contains(name, "-extracted-") && strings.HasSuffix(name, ".tmp")
	})
}

func removeExtractionTemporaryDirectories(parent string, matches func(string) bool) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var cleanupErr error
	for _, entry := range entries {
		if !entry.IsDir() || !matches(entry.Name()) {
			continue
		}
		cleanupErr = errors.Join(cleanupErr, os.RemoveAll(filepath.Join(parent, entry.Name())))
	}
	return cleanupErr
}

func (f *blueFieldSoftwareFiles) validatePath(path string) error {
	root, err := filepath.Abs(f.root.dir)
	if err != nil {
		return err
	}
	candidate, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(root, candidate)
	if err != nil || relative == "." || relative == ".." ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("path %q is outside registry directory %q", path, f.root.dir)
	}
	return nil
}

func (f *blueFieldSoftwareFiles) validateRemovalPath(path string) error {
	return validateRemovalPathInside(f.root.dir, path)
}

func (f *blueFieldSoftwareFiles) validateExtractionDir(path string) error {
	if err := f.validatePath(path); err != nil {
		return err
	}
	componentsRoot, err := filepath.Abs(f.components.dir)
	if err != nil {
		return err
	}
	candidate, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(componentsRoot, candidate)
	if err != nil || relative == "." || relative == ".." ||
		strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("extraction directory %q is outside component directory %q",
			path, f.components.dir)
	}
	return nil
}

func (f *blueFieldSoftwareFiles) removeReportedArtifacts(
	annotation *bfbregistry.BlueFieldSoftwareAnnotation,
) error {
	for _, component := range annotation.Components {
		if err := f.removePath(component.Path); err != nil {
			return err
		}
		if component.PlatformBundleDownloadedByAgent {
			if err := f.removePath(component.PlatformBundlePath); err != nil {
				return err
			}
		}
		if component.PlatformBundlePath != "" && component.Path != "" {
			if err := f.removeExtraction(filepath.Dir(component.Path)); err != nil {
				return err
			}
		}
	}
	return nil
}
