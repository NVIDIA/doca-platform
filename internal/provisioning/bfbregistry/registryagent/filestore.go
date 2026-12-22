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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FileSystem contains the filesystem operations used by the reconciler.
type FileSystem interface {
	Stat(name string) (os.FileInfo, error)
	Remove(name string) error
	Rename(oldPath, newPath string) error
	Chmod(name string, mode os.FileMode) error
	CreateTemp(dir, pattern string) (*os.File, error)
	ReadDir(name string) ([]os.DirEntry, error)
}

type osFileSystem struct{}

func (osFileSystem) Stat(name string) (os.FileInfo, error)     { return os.Stat(name) }
func (osFileSystem) Remove(name string) error                  { return os.Remove(name) }
func (osFileSystem) Rename(oldPath, newPath string) error      { return os.Rename(oldPath, newPath) }
func (osFileSystem) Chmod(name string, mode os.FileMode) error { return os.Chmod(name, mode) }
func (osFileSystem) CreateTemp(dir, pattern string) (*os.File, error) {
	return os.CreateTemp(dir, pattern)
}
func (osFileSystem) ReadDir(name string) ([]os.DirEntry, error) { return os.ReadDir(name) }

// FileStore manages final and temporary BFB files under one registry directory.
type FileStore struct {
	dir string
	fs  FileSystem
}

// NewFileStore creates an artifact store rooted at dir.
func NewFileStore(dir string) *FileStore {
	return newFileStore(dir, osFileSystem{})
}

func newFileStore(dir string, fs FileSystem) *FileStore {
	return &FileStore{dir: dir, fs: fs}
}

func (f *FileStore) finalPath(fileName string) (string, error) {
	if fileName == "" || filepath.Base(fileName) != fileName {
		return "", fmt.Errorf("invalid BFB file name %q", fileName)
	}
	return filepath.Join(f.dir, fileName), nil
}

func (f *FileStore) stat(fileName string) (os.FileInfo, bool, error) {
	path, err := f.finalPath(fileName)
	if err != nil {
		return nil, false, err
	}
	info, err := f.fs.Stat(path)
	if err == nil {
		return info, true, nil
	}
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	return nil, false, err
}

func (f *FileStore) createTemporary(fileName string) (string, error) {
	if _, err := f.finalPath(fileName); err != nil {
		return "", err
	}
	file, err := f.fs.CreateTemp(f.dir, fileName+"-*.tmp")
	if err != nil {
		return "", err
	}
	path := file.Name()
	if err := file.Close(); err != nil {
		_ = f.fs.Remove(path)
		return "", err
	}
	return path, nil
}

func (f *FileStore) publish(fileName, temporaryPath string) error {
	finalPath, err := f.finalPath(fileName)
	if err != nil {
		return err
	}
	if err := f.fs.Chmod(temporaryPath, 0644); err != nil {
		return err
	}
	return f.fs.Rename(temporaryPath, finalPath)
}

func (f *FileStore) remove(fileName string) error {
	path, err := f.finalPath(fileName)
	if err != nil {
		return err
	}
	if err := f.fs.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (f *FileStore) removeTemporary(path string) error {
	if path == "" {
		return nil
	}
	if err := f.fs.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (f *FileStore) removeArtifacts(fileName string) error {
	// Active tasks remove their exact temporary path when they are canceled.
	// Stale paths from an earlier process are removed by removeAllTemporary at
	// startup. Avoid matching by filename prefix here because another artifact
	// may legitimately have a filename that starts with this one.
	return f.remove(fileName)
}

// removeAllTemporary removes downloads left by an earlier agent process. It is
// called only during startup, before reconciliation can create new tasks.
func (f *FileStore) removeAllTemporary() error {
	entries, err := f.fs.ReadDir(f.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var cleanupErr error
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".tmp") {
			continue
		}
		cleanupErr = errors.Join(cleanupErr, f.removeTemporary(filepath.Join(f.dir, entry.Name())))
	}
	return cleanupErr
}
