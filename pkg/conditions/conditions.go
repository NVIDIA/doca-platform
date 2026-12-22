/*
Copyright 2024 NVIDIA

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

package conditions

import (
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
)

// ConditionType represents different types of conditions in the conditions pkg.
// There are generally three types of conditions:
//
//   - Ready: A singleton type indicating the overall status of the controller.
//     Possible reasons include: Success, Failure, Pending, or AwaitingDeletion.
//
//   - XXXReady: Indicates the readiness status of specific resources managed by the controller.
//     Possible reasons include: Success, Failure, Pending, or AwaitingDeletion.
//
//   - XXXReconciled: Reflects the status of the reconciliation process, indicating that
//     changes to the resource have been applied.
//     Possible reasons include: Success, Error, Pending, or AwaitingDeletion.
type ConditionType string

const (
	// TypeReady is the overall ready type for the controller.
	TypeReady ConditionType = "Ready"
)

// ConditionReason is the type for the reason of a condition.
type ConditionReason string

const (
	// ReasonAwaitingDeletion if the controller is waiting for the deletion.
	ReasonAwaitingDeletion ConditionReason = "AwaitingDeletion"
	// ReasonPending indicates that the resource has not yet reached the expected state.
	ReasonPending ConditionReason = "Pending"
	// ReasonError is an error the system CAN recover from.
	ReasonError ConditionReason = "Error"
	// ReasonFailure is a terminal state the system CANNOT recover from.
	ReasonFailure ConditionReason = "Failure"
	// ReasonSuccess is the success reason.
	ReasonSuccess ConditionReason = "Success"
	// ReasonRetrying indicates that the operation is being retried after a failure.
	ReasonRetrying ConditionReason = "Retrying"
	// ReasonRetryRequested indicates that the controller has requested workers to retry.
	ReasonRetryRequested ConditionReason = "RetryRequested"
)

// ConditionMessage is the message type for the conditions.
type ConditionMessage string

const (
	MessageNotReady = "The following conditions are not ready"
)

type GetSet interface {
	GetConditions() []metav1.Condition
	SetConditions([]metav1.Condition)
	GetGeneration() int64
}

func TypesAsStrings(conditionsTypes []ConditionType) []string {
	out := make([]string, 0, len(conditionsTypes))
	for _, conditionType := range conditionsTypes {
		out = append(out, string(conditionType))
	}
	return out
}

func ReadyConditionMessage(message string, unreadyConditions []string) string {
	if len(unreadyConditions) == 0 {
		return ""
	}

	output := message + ":"
	for _, condition := range unreadyConditions {
		output += fmt.Sprintf("\n* %s", condition)
	}
	return output
}

// EnsureConditions ensures that all specified conditions are present.
// allConditions can be left nil if no conditions must be initialized.
func EnsureConditions(obj GetSet, allConditions []ConditionType) {
	conditions := obj.GetConditions()

	if conditions == nil {
		conditions = []metav1.Condition{}
	}

	// Ensure all conditions exist.
	for _, condition := range allConditions {
		if meta.FindStatusCondition(conditions, string(condition)) == nil {
			meta.SetStatusCondition(&conditions, metav1.Condition{
				Type:               string(condition),
				Status:             metav1.ConditionUnknown,
				Reason:             string(ReasonPending),
				Message:            "",
				ObservedGeneration: obj.GetGeneration(),
			})
		}
	}

	obj.SetConditions(conditions)
}

// AddTrue adds a condition with Status=True, Reason=Successful and Message=Reconciliation successful.
func AddTrue(obj GetSet, conditionType ConditionType) {
	add(obj, metav1.ConditionTrue, conditionType, ReasonSuccess, "")
}

// AddFalse adds a condition with Status=False, Reason=Pending and a specified message.
func AddFalse(obj GetSet, conditionType ConditionType, conditionReason ConditionReason, conditionMessage ConditionMessage) {
	add(obj, metav1.ConditionFalse, conditionType, conditionReason, conditionMessage)
}

// SetSummaryOption configures how SetSummary aggregates the conditions of an object.
type SetSummaryOption func(*setSummaryOptions)

type setSummaryOptions struct {
	excluded map[string]struct{}
}

// ExcludeFromSummary keeps the given conditions out of the Ready summary, so they report on their
// own without holding Ready back. Use it for a condition that is reported for visibility while
// nothing depends on it yet, and drop the option once something does.
func ExcludeFromSummary(conditionTypes ...ConditionType) SetSummaryOption {
	return func(options *setSummaryOptions) {
		if options.excluded == nil {
			options.excluded = make(map[string]struct{}, len(conditionTypes))
		}
		for _, conditionType := range conditionTypes {
			options.excluded[string(conditionType)] = struct{}{}
		}
	}
}

// AddUnknown adds a condition with Status=Unknown and a specified reason/message.
func AddUnknown(obj GetSet, conditionType ConditionType, conditionReason ConditionReason, conditionMessage ConditionMessage) {
	add(obj, metav1.ConditionUnknown, conditionType, conditionReason, conditionMessage)
}

// SetSummary sets the overall controller condition and add a summary to the message.
// If we have:
// - only ready conditions, the reason is Success.
// - unready conditions, the reason will be Pending.
// - failed conditions, the reason is Failure.
// - one of the conditions is in deletion, the reason is AwaitingDeletion
// Conditions passed to ExcludeFromSummary are ignored entirely.
func SetSummary(obj GetSet, opts ...SetSummaryOption) {
	conditions := obj.GetConditions()

	options := &setSummaryOptions{}
	for _, opt := range opts {
		opt(options)
	}

	// Check if any non-Ready condition is stale
	hasStaleConditions := false
	currentGen := obj.GetGeneration()
	notReadyConditions := []string{}
	summaryReason := ReasonPending
	for _, condition := range conditions {
		if condition.Type == string(TypeReady) {
			continue
		}
		// Excluded before the staleness check as well, so an excluded condition cannot make Ready
		// report that reconciliation is still in progress either.
		if _, excluded := options.excluded[condition.Type]; excluded {
			continue
		}
		if condition.Status == metav1.ConditionTrue {
			continue
		}
		if condition.ObservedGeneration != currentGen {
			hasStaleConditions = true
			continue
		}
		summaryReason = highestSeverityReason(summaryReason, ConditionReason(condition.Reason))
		notReadyConditions = append(notReadyConditions, condition.Type)
	}

	if len(notReadyConditions) == 0 && !hasStaleConditions {
		AddTrue(obj, TypeReady)
		return
	}

	message := ReadyConditionMessage(MessageNotReady, notReadyConditions)
	if hasStaleConditions && message == "" {
		message = "Reconciliation is in progress"
	}
	AddFalse(obj, TypeReady, summaryReason, ConditionMessage(message))
}

// reasonSeverity gives a severity score to order the ConditionReasons. The highest number is the most severe.
// TODO: Revisit this severity ordering.
var reasonSeverity = map[ConditionReason]int{
	ReasonAwaitingDeletion: 3,
	ReasonFailure:          2,
	ReasonRetrying:         1,
	ReasonRetryRequested:   1,
	ReasonPending:          1,
}

// highestSeverityReason returns the ConditionReason with the highest severity.
// If both reasons are unrecognized, it returns ReasonPending as the default.
func highestSeverityReason(first, second ConditionReason) ConditionReason {
	firstReason, firstFound := reasonSeverity[first]
	secondReason, secondFound := reasonSeverity[second]

	if !firstFound && !secondFound {
		return ReasonPending
	}
	if !firstFound {
		return second
	}
	if !secondFound {
		return first
	}
	if firstReason > secondReason {
		return first
	}
	return second
}

func add(obj GetSet, cs metav1.ConditionStatus, ct ConditionType, cr ConditionReason, cm ConditionMessage) {
	conditions := obj.GetConditions()

	if conditions == nil {
		conditions = []metav1.Condition{}
	}

	meta.SetStatusCondition(&conditions, metav1.Condition{
		Type:               string(ct),
		Status:             cs,
		Reason:             string(cr),
		Message:            string(cm),
		ObservedGeneration: obj.GetGeneration(),
	})

	obj.SetConditions(conditions)
}

// Get returns a condition with a specific type.
func Get(obj GetSet, conditionType ConditionType) *metav1.Condition {
	conditions := obj.GetConditions()

	for _, c := range conditions {
		if c.Type == string(conditionType) {
			return &c
		}
	}
	return nil
}

func IsTrue(obj GetSet, conditionType ConditionType) bool {
	condition := Get(obj, conditionType)
	return condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == obj.GetGeneration()
}

// IsPending returns true if the condition has Reason=Pending and Status=Unknown,
// indicating a transient state that is expected to resolve on its own.
func IsPending(c *metav1.Condition) bool {
	return c.Reason == string(ReasonPending) && c.Status == metav1.ConditionUnknown
}

func JoinErrors(err error, indent int) error {
	if err == nil {
		return nil
	}

	errs, ok := err.(kerrors.Aggregate)
	if !ok {
		// If the error is not an Aggregate, wrap it in an Aggregate.
		errs = kerrors.NewAggregate([]error{err})
	}

	// Return if there are no errors to report.
	if len(errs.Errors()) == 0 {
		return nil
	}

	// Return if the only error is an empty string.
	if len(errs.Errors()) == 1 && errs.Errors()[0].Error() == "" {
		return nil
	}

	indentStr := strings.Repeat("  ", indent)
	var output string
	for i, err := range errs.Errors() {
		if strings.HasPrefix(strings.TrimSpace(err.Error()), "* ") {
			output += err.Error()
			continue
		}
		if i > 0 {
			output += "\n"
		}
		output += fmt.Sprintf("%s* %s", indentStr, err.Error())
	}
	return errors.New(output)
}

// NewCondition creates a new condition with the given parameters.
// This is a convenience builder to reduce boilerplate when creating conditions.
func NewCondition(condType, reason, message string, status metav1.ConditionStatus) metav1.Condition {
	return metav1.Condition{
		Type:    condType,
		Status:  status,
		Reason:  reason,
		Message: message,
		// NOTE: LastTransitionTime and ObservedGeneration will be set when this condition is added to an object by calling Set.
	}
}

// NewTrueCondition creates a condition with Status=True.
func NewTrueCondition(condType, reason, message string) metav1.Condition {
	return NewCondition(condType, reason, message, metav1.ConditionTrue)
}

// NewFalseCondition creates a condition with Status=False.
func NewFalseCondition(condType, reason, message string) metav1.Condition {
	return NewCondition(condType, reason, message, metav1.ConditionFalse)
}

// NewUnknownCondition creates a condition with Status=Unknown.
func NewUnknownCondition(condType, reason, message string) metav1.Condition {
	return NewCondition(condType, reason, message, metav1.ConditionUnknown)
}
