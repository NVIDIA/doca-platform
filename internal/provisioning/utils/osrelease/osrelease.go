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

// Package osrelease reads the distribution identifiers from os-release(5) files.
package osrelease

import (
	"errors"
	"fmt"
	"strings"
)

// DefaultPaths are the os-release(5) locations in lookup order. /etc/os-release takes precedence
// over /usr/lib/os-release, as described by the specification.
var DefaultPaths = []string{"/etc/os-release", "/usr/lib/os-release"}

// Info holds the os-release fields that identify a distribution.
type Info struct {
	ID     string
	IDLike []string
}

// IDs returns the distribution identifiers in order of precedence: ID first, then each ID_LIKE
// entry. Callers match these against the distributions they support, so derivatives are recognized
// through ID_LIKE without being listed individually.
func (i Info) IDs() []string {
	return append([]string{i.ID}, i.IDLike...)
}

// Parse parses the content of an os-release file. Blank lines and comments are skipped, and values
// may be wrapped in matching single or double quotes. It returns an error when there is no ID field.
func Parse(content []byte) (Info, error) {
	fields := make(map[string]string)
	for line := range strings.SplitSeq(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		fields[strings.TrimSpace(key)] = unquote(strings.TrimSpace(value))
	}

	id := fields["ID"]
	if id == "" {
		return Info{}, errors.New("os-release has no ID field")
	}
	return Info{ID: id, IDLike: strings.Fields(fields["ID_LIKE"])}, nil
}

// Load returns the Info from the first path in paths that can be read and parsed. It uses read to
// access the files, typically filesystem.ReadFile, and falls back to DefaultPaths when paths is empty.
func Load(read func(string) ([]byte, error), paths []string) (Info, error) {
	if len(paths) == 0 {
		paths = DefaultPaths
	}

	var errs []error
	for _, path := range paths {
		content, err := read(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		info, err := Parse(content)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
			continue
		}
		return info, nil
	}
	return Info{}, fmt.Errorf("no usable os-release file: %w", errors.Join(errs...))
}

func unquote(value string) string {
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}
	return value
}
