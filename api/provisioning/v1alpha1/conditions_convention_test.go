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

package v1alpha1

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nvidia/doca-platform/pkg/conditions"

	. "github.com/onsi/gomega"
)

// TestConditionCatalogs checks the condition lists of every provisioning
// kind: Ready is seeded first, a seeded type is owned, a type is listed once,
// a type is one CamelCase word, and a type that is True when something is
// wrong is not seeded.
func TestConditionCatalogs(t *testing.T) {
	catalogs := []struct {
		kind   string
		seeded []conditions.ConditionType
		owned  []conditions.ConditionType
	}{
		{
			kind:   "BFB",
			seeded: BFBConditions,
			owned:  BFBOwnedConditions,
		},
		{
			kind:   "BlueFieldSoftware",
			seeded: BlueFieldSoftwareConditions,
			owned:  BlueFieldSoftwareOwnedConditions,
		},
		{
			kind:   "DPU",
			seeded: DPUConditions,
			owned:  DPUOwnedConditions,
		},
		{
			kind:   "DPUSet",
			seeded: DPUSetConditions,
			owned:  DPUSetOwnedConditions,
		},
		{
			// Two controllers write the DPUCluster. Their lists are checked
			// together, so a type that both of them list is reported.
			kind: "DPUCluster",
			seeded: slices.Concat(
				DPUClusterConditions,
				DPUClusterManagerConditions,
			),
			owned: slices.Concat(
				DPUClusterConditions,
				DPUClusterManagerOwnedConditions,
			),
		},
		{
			kind:   "DPUDevice",
			seeded: DPUDeviceConditions,
			owned:  DPUDeviceOwnedConditions,
		},
		{
			kind:   "DPUNode",
			seeded: DPUNodeConditions,
			owned:  DPUNodeOwnedConditions,
		},
		{
			kind:   "DPUNodeMaintenance",
			seeded: DPUNodeMaintenanceConditions,
			owned:  DPUNodeMaintenanceConditions,
		},
	}
	for _, catalog := range catalogs {
		t.Run(catalog.kind, func(t *testing.T) {
			g := NewWithT(t)

			g.Expect(catalog.seeded).NotTo(BeEmpty())
			g.Expect(catalog.seeded[0]).To(Equal(conditions.TypeReady),
				"Ready is seeded first")
			g.Expect(catalog.owned).To(ContainElements(catalog.seeded),
				"a seeded type is owned")
			g.Expect(duplicates(catalog.owned)).To(BeEmpty(),
				"a type is listed once")
			for _, conditionType := range catalog.owned {
				g.Expect(string(conditionType)).To(
					MatchRegexp(`^[A-Z][A-Za-z0-9]*$`),
					"a type is one CamelCase word")
			}
			for _, conditionType := range catalog.seeded {
				g.Expect(isAbnormalTrue(conditionType)).To(BeFalse(),
					"%s is True when something is wrong and is not seeded",
					conditionType)
			}
		})
	}
}

// TestDPUConditionOwnership checks that every DPUConditionType constant has a
// writer on record: the DPU controller owns it, or it is on the list of the
// types that another writer reports.
func TestDPUConditionOwnership(t *testing.T) {
	g := NewWithT(t)

	// OSInstalled, InterfaceInitialized, HostNetworkReady, FWConfigured and
	// Error are reported by the install interface. BMCDiagnostics is stored
	// by its own patch under an optimistic lock.
	notOwned := []conditions.ConditionType{
		conditions.ConditionType(DPUCondOSInstalled),
		conditions.ConditionType(DPUCondInterfaceInitialized),
		conditions.ConditionType(DPUCondHostNetworkReady),
		conditions.ConditionType(DPUCondFWConfigured),
		conditions.ConditionType(DPUCondError),
		conditions.ConditionType(DPUCondBMCDiagnostics),
	}
	for _, conditionType := range notOwned {
		g.Expect(DPUOwnedConditions).NotTo(ContainElement(conditionType),
			"%s has one writer on record", conditionType)
	}

	constants := dpuConditionConstants(t)
	g.Expect(constants).NotTo(BeEmpty())
	recorded := slices.Concat(DPUOwnedConditions, notOwned)
	for name, value := range constants {
		g.Expect(recorded).To(ContainElement(conditions.ConditionType(value)),
			"%s is not owned by the DPU controller and not on the list of "+
				"the types that another writer reports", name)
	}
}

// duplicates returns the types that are listed more than once.
func duplicates(types []conditions.ConditionType) []conditions.ConditionType {
	seen := map[conditions.ConditionType]struct{}{}
	repeated := []conditions.ConditionType{}
	for _, conditionType := range types {
		if _, ok := seen[conditionType]; ok {
			repeated = append(repeated, conditionType)
		}
		seen[conditionType] = struct{}{}
	}
	return repeated
}

// isAbnormalTrue reports whether the type is True when something is wrong, or
// is reported only while the object is deleted.
func isAbnormalTrue(conditionType conditions.ConditionType) bool {
	name := string(conditionType)
	for _, suffix := range []string{"InProgress", "Stalled", "Blocked"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	named := []conditions.ConditionType{
		conditions.ConditionType(DPUCondError),
		conditions.ConditionType(DPUCondReconfiguring),
		conditions.ConditionType(DPUCondDeleting),
		BFBCondDeleted,
		BlueFieldSoftwareCondDeleted,
	}
	return slices.Contains(named, conditionType)
}

// dpuConditionConstants returns the DPUConditionType constants of
// dpu_types.go, by name.
func dpuConditionConstants(t *testing.T) map[string]string {
	t.Helper()
	g := NewWithT(t)

	file, err := parser.ParseFile(token.NewFileSet(), "dpu_types.go", nil,
		parser.SkipObjectResolution)
	g.Expect(err).NotTo(HaveOccurred())

	constants := map[string]string{}
	for _, decl := range file.Decls {
		genDecl, ok := decl.(*ast.GenDecl)
		if !ok || genDecl.Tok != token.CONST {
			continue
		}
		for _, spec := range genDecl.Specs {
			valueSpec := spec.(*ast.ValueSpec)
			for i, name := range valueSpec.Names {
				literal, isConditionType := dpuConditionTypeLiteral(valueSpec, i)
				if !isConditionType {
					continue
				}
				g.Expect(literal).NotTo(BeNil(), "%s is not declared with one "+
					"string literal, so this test cannot read its value",
					name.Name)
				value, err := strconv.Unquote(literal.Value)
				g.Expect(err).NotTo(HaveOccurred())
				constants[name.Name] = value
			}
		}
	}
	return constants
}

// dpuConditionTypeLiteral reports whether the i-th constant of the
// declaration is a DPUConditionType, declared with the type
// (C DPUConditionType = "X") or with a conversion (C = DPUConditionType("X")),
// and returns its string literal. The literal is nil when the value is any
// other expression.
func dpuConditionTypeLiteral(spec *ast.ValueSpec, i int) (*ast.BasicLit, bool) {
	if i >= len(spec.Values) {
		return nil, false
	}
	value := spec.Values[i]
	name, typed := spec.Type.(*ast.Ident)
	if !typed || name.Name != "DPUConditionType" {
		conversion, ok := value.(*ast.CallExpr)
		if !ok || len(conversion.Args) != 1 {
			return nil, false
		}
		function, ok := conversion.Fun.(*ast.Ident)
		if !ok || function.Name != "DPUConditionType" {
			return nil, false
		}
		value = conversion.Args[0]
	}
	literal, ok := value.(*ast.BasicLit)
	if !ok || literal.Kind != token.STRING {
		return nil, true
	}
	return literal, true
}
