// Copyright 2025 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"fmt"
	"strings"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("GenerateK8sName", func() {
	DescribeTable("should generate a valid K8s name",
		func(input []string, expectedName string) {
			generatedName := GenerateK8sName(input...)

			Expect(generatedName).To(Equal(expectedName))
			Expect(len(generatedName)).To(BeNumerically("<=", 253))
		},
		Entry("for normal names",
			[]string{"project", "component"},
			"project-component-932d1646",
		),
		Entry("for names with special characters",
			[]string{"My_Project$", "Component@Name"},
			"my-project-component-name-40314333",
		),
		Entry("for very long names",
			[]string{strings.Repeat("a", 300), "component"},
			fmt.Sprintf("%s-component-a250aee3", strings.Repeat("a", 122)),
		),
		Entry("for names starting and ending with invalid characters",
			[]string{"-invalid-start", "invalid-end-"},
			"invalid-start-invalid-end-f124257d",
		),
		Entry("for empty names",
			[]string{"", ""},
			"3973e022",
		),
		Entry("for names with only invalid characters",
			[]string{"!!!", "###"},
			"606b424e",
		),
		Entry("for names exceeding max length after sanitization",
			[]string{strings.Repeat("a", 260), strings.Repeat("b", 260)},
			fmt.Sprintf("%s-%s-654ba7cd", strings.Repeat("a", 122), strings.Repeat("b", 121)),
		),
		Entry("for names with uppercase letters",
			[]string{"ProjectName", "ComponentName"},
			"projectname-componentname-755d4ced",
		),
		Entry("for names with dots",
			[]string{"project.name", "component.name"},
			"project.name-component.name-851db5b2",
		),
		Entry("for names with underscores and spaces",
			[]string{"project_name with spaces", "component_name"},
			"project-name-with-spaces-component-name-101f1326",
		),
	)
})

var _ = Describe("MinK8sNameLength", func() {
	DescribeTable("should keep one character per part at the minimum limit",
		func(input []string, expectedName string) {
			limit := MinK8sNameLength(len(input))
			generatedName := GenerateK8sNameWithLengthLimit(limit, input...)

			Expect(generatedName).To(Equal(expectedName))
			Expect(generatedName).To(HaveLen(limit))
		},
		Entry("for a single part",
			[]string{"component"},
			"c-6985ca1f",
		),
		Entry("for multiple parts",
			[]string{"project", "component", "env"},
			"p-c-e-e1b6bdb4",
		),
	)
})

var _ = Describe("DataPlaneNamespace", func() {
	It("keeps the name existing namespaces have", func() {
		Expect(DataPlaneNamespace("default", "default", "development")).To(Equal("dp-default-default-development-f8e58905"))
	})

	It("stays within the namespace name limit", func() {
		long := strings.Repeat("x", 63)
		name := DataPlaneNamespace(long, long, long)
		Expect(len(name)).To(BeNumerically("<=", MaxNamespaceNameLength))
		Expect(name).To(HavePrefix("dp-"))
	})
})

var _ = Describe("GenerateK8sNameWithLengthLimit edge cases", func() {
	It("returns a hash without panicking when given no parts or tiny limits", func() {
		Expect(GenerateK8sNameWithLengthLimit(63)).To(HaveLen(hashLength))
		Expect(GenerateK8sNameWithLengthLimit(4, "app")).To(HaveLen(hashLength))
	})

	It("truncates multi-byte UTF-8 names on valid rune boundaries", func() {
		name := GenerateK8sNameWithLengthLimit(14, strings.Repeat("α", 20))
		Expect(utf8.ValidString(name)).To(BeTrue())
		Expect(len(name)).To(BeNumerically("<=", 14))
	})
})
