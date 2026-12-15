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
	"fmt"
	"slices"
	"strings"

	dpuservicev1 "github.com/nvidia/doca-platform/api/dpuservice/v1alpha1"
	"github.com/nvidia/doca-platform/pkg/conditions"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// RepresentorsPresentSummary aggregates the conditions that report whether a representor exists into the
// RepresentorsPresent condition of the object one level up:
//   - the RepresentorPresent conditions of NodeServiceInterfaces entries, for a ServiceInterfaceSet
//   - the RepresentorPresent conditions of NodeServiceInterfaces entries or legacy ServiceInterfaces, for a
//     ServiceChain whose ports use them
//   - the RepresentorsPresent conditions of ServiceInterfaceSets, for a DPUServiceInterface
//   - the RepresentorsPresent conditions of ServiceChains, for a ServiceChainSet
//   - the RepresentorsPresent conditions of ServiceChainSets, for a DPUServiceChain
type RepresentorsPresentSummary struct {
	// missing are the sources that report a representor that does not exist yet.
	missing []string
	// failed are the sources that could not tell whether a representor exists.
	failed []string
	// notReported are the sources that do not report the condition.
	notReported []string
}

// Add records the condition of a source. The sourceName is how the messages list the source. The condition is
// nil if the source does not report it, which is the case for a source that was not reconciled yet or that is
// reconciled by a controller that does not set the condition.
func (s *RepresentorsPresentSummary) Add(sourceName string, condition *metav1.Condition) {
	switch {
	case condition == nil || condition.Status == metav1.ConditionUnknown:
		s.notReported = append(s.notReported, sourceName)
	case condition.Status == metav1.ConditionTrue:
	case condition.Reason == string(conditions.ReasonError):
		s.failed = append(s.failed, sourceName)
	default:
		s.missing = append(s.missing, sourceName)
	}
}

// AddFailed records a source that could not be read, so that it is not known whether its representor exists.
// The sourceName is how the messages list the source.
func (s *RepresentorsPresentSummary) AddFailed(sourceName string) {
	s.failed = append(s.failed, sourceName)
}

// RepresentorsScope tells in a message of the RepresentorsPresent condition where its sources are. A message
// reads for example "A VF representor does not exist yet for the interfaces:", followed by the sources.
type RepresentorsScope string

const (
	// RepresentorsScopeInterfaces is the scope of a ServiceInterfaceSet and of a ServiceChain.
	RepresentorsScopeInterfaces RepresentorsScope = "for the interfaces"
	// RepresentorsScopeServiceChains is the scope of a ServiceChainSet.
	RepresentorsScopeServiceChains RepresentorsScope = "for the ServiceChains"
	// RepresentorsScopeDPUClusters is the scope of a DPUServiceInterface and of a DPUServiceChain.
	RepresentorsScopeDPUClusters RepresentorsScope = "in the DPU clusters"
)

// SetCondition sets the RepresentorsPresent condition of obj. The scope tells where the sources are for the message.
// Each list in the message has at most maxListedSources sources by name.
//
// The err is the error that kept the sources from being read, so that it is not known whether the representors
// exist. The condition is then False with the reason Error, whatever sources were added. The reason is not
// Pending, so that the object one level up does not report this as a VF representor that does not exist yet.
//
// Otherwise the condition is False if at least one source is False. The reason is Error if one of them has the
// reason Error, and Pending otherwise. The condition is Unknown if no source is False and at least one source
// does not report the condition. It is True otherwise.
func (s *RepresentorsPresentSummary) SetCondition(obj conditions.GetSet, scope RepresentorsScope, err error) {
	if err != nil {
		conditions.AddFalse(obj, dpuservicev1.ConditionRepresentorsPresent, conditions.ReasonError,
			conditions.ConditionMessage(fmt.Sprintf("Error occurred: %s", err.Error())))
		return
	}

	var messages []string
	reason := conditions.ReasonPending
	if len(s.failed) > 0 {
		reason = conditions.ReasonError
		messages = append(messages, fmt.Sprintf("Representor check failed %s", listSources(scope, s.failed)))
	}
	if len(s.missing) > 0 {
		messages = append(messages, fmt.Sprintf("A VF representor does not exist yet %s\nIt appears once the VF is created on the host.", listSources(scope, s.missing)))
	}

	if len(messages) > 0 {
		conditions.AddFalse(obj, dpuservicev1.ConditionRepresentorsPresent, reason, conditions.ConditionMessage(strings.Join(messages, "\n")))
		return
	}

	if len(s.notReported) > 0 {
		message := fmt.Sprintf("Whether the representors exist is not reported %s", listSources(scope, s.notReported))
		conditions.AddUnknown(obj, dpuservicev1.ConditionRepresentorsPresent, conditions.ReasonPending, conditions.ConditionMessage(message))
		return
	}

	conditions.AddTrue(obj, dpuservicev1.ConditionRepresentorsPresent)
}

// maxListedSources is the number of sources that a message of the RepresentorsPresent condition lists by name
// for each kind of problem: representors that do not exist yet, and sources that could not tell.
// It says how many more there are, so that the message does not grow with the number of DPUs.
const maxListedSources = 3

// listSources returns the scope followed by the given sources as a list, sorted by name. A source that is given
// more than once is listed once, which is the case for an interface that several ports of a ServiceChain use.
// The list has at most maxListedSources sources by name and says how many more there are.
func listSources(scope RepresentorsScope, names []string) string {
	names = slices.Compact(slices.Sorted(slices.Values(names)))
	var b strings.Builder
	b.WriteString(string(scope) + ":")
	for _, name := range names[:min(len(names), maxListedSources)] {
		b.WriteString("\n* " + name)
	}
	if len(names) > maxListedSources {
		fmt.Fprintf(&b, "\n... and %d more", len(names)-maxListedSources)
	}
	return b.String()
}

// RepresentorsPresentConditionFromUnstructured returns the RepresentorsPresent condition of obj. It returns nil
// if obj has no status or does not have the condition.
func RepresentorsPresentConditionFromUnstructured(obj unstructured.Unstructured) (*metav1.Condition, error) {
	status := struct {
		Conditions []metav1.Condition `json:"conditions"`
	}{}
	if raw, ok := obj.Object["status"].(map[string]any); ok {
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &status); err != nil {
			return nil, fmt.Errorf("convert the status of %s %s: %w", obj.GetKind(), obj.GetName(), err)
		}
	}
	return meta.FindStatusCondition(status.Conditions, string(dpuservicev1.ConditionRepresentorsPresent)), nil
}

// NSIEntrySourceName returns the name under which a NodeServiceInterfaces entry is listed in a message of the
// RepresentorsPresent condition. It names the object and the entry separately, so that it is clear which is
// which.
func NSIEntrySourceName(nsiName, entryName string) string {
	return fmt.Sprintf("NodeServiceInterfaces %s, entry %s", nsiName, entryName)
}
