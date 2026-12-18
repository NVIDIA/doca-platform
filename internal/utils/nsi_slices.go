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

package utils

import (
	"iter"
	"maps"
	"slices"
	"strings"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
)

// CompareNSIAge orders NodeServiceInterfaces slices oldest first, by name when created in the same second.
func CompareNSIAge(a, b *dpuservicev1.NodeServiceInterfaces) int {
	if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
		return c
	}
	return strings.Compare(a.Name, b.Name)
}

// KeptNSIEntryCopies returns the slice that keeps each entry, from slices ordered by CompareNSIAge: the oldest Ready
// copy, else the oldest copy. The writer and the readers of the slices use it so they agree on the same copy.
func KeptNSIEntryCopies(ordered []*dpuservicev1.NodeServiceInterfaces) map[string]*dpuservicev1.NodeServiceInterfaces {
	kept := map[string]*dpuservicev1.NodeServiceInterfaces{}
	duplicates := map[string]bool{}
	for _, nsi := range ordered {
		for _, entry := range nsi.Spec.Interfaces {
			if _, ok := kept[entry.Name]; ok {
				duplicates[entry.Name] = true
			} else {
				kept[entry.Name] = nsi
			}
		}
	}
	// Readiness hashes the entry spec, so only entries with more than one copy check it.
	readyFound := map[string]bool{}
	for _, nsi := range ordered {
		for i := range nsi.Spec.Interfaces {
			entry := &nsi.Spec.Interfaces[i]
			if duplicates[entry.Name] && !readyFound[entry.Name] && nsi.IsEntryReady(entry) {
				kept[entry.Name] = nsi
				readyFound[entry.Name] = true
			}
		}
	}
	return kept
}

// UniqueNSIEntries yields the entries of the slices of one node with one copy per type and name, together with its
// slice. An entry can be in two slices for a short time, readers must see it once. It yields the copy
// KeptNSIEntryCopies keeps and leaves out slices being deleted, as the writer does, so the writer and the readers
// agree on the same copy.
func UniqueNSIEntries(nsis []dpuservicev1.NodeServiceInterfaces) iter.Seq2[*dpuservicev1.NodeServiceInterfaces, dpuservicev1.InterfaceEntry] {
	return func(yield func(*dpuservicev1.NodeServiceInterfaces, dpuservicev1.InterfaceEntry) bool) {
		byType := map[string][]*dpuservicev1.NodeServiceInterfaces{}
		for i := range nsis {
			if !nsis[i].DeletionTimestamp.IsZero() {
				continue
			}
			byType[nsis[i].Spec.Type] = append(byType[nsis[i].Spec.Type], &nsis[i])
		}
		for _, nsiType := range slices.Sorted(maps.Keys(byType)) {
			ordered := byType[nsiType]
			slices.SortFunc(ordered, CompareNSIAge)
			kept := KeptNSIEntryCopies(ordered)
			for _, nsi := range ordered {
				for _, entry := range nsi.Spec.Interfaces {
					// Another slice holds the copy that counts.
					if kept[entry.Name] != nsi {
						continue
					}
					// yield runs the caller's loop body with this entry. It returns false once the caller breaks or
					// returns, then the iteration must stop.
					if !yield(nsi, entry) {
						return
					}
				}
			}
		}
	}
}
