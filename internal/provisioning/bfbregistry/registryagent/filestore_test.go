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
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveArtifactsPreservesUnrelatedTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	store := NewFileStore(dir)
	finalPath := filepath.Join(dir, "image")
	unrelatedTemporaryPath := filepath.Join(dir, "image-debug-123.tmp")
	for _, path := range []string{finalPath, unrelatedTemporaryPath} {
		if err := os.WriteFile(path, []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	if err := store.removeArtifacts("image"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(finalPath); !os.IsNotExist(err) {
		t.Fatalf("final artifact was not removed: %v", err)
	}
	if _, err := os.Stat(unrelatedTemporaryPath); err != nil {
		t.Fatalf("unrelated temporary file was removed: %v", err)
	}
}
