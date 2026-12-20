/*
Copyright © 2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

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

package plan

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ = Describe("Node scope of the pre-pull plan and of the control plane plan", func() {
	const (
		excluded = "done1"
		third    = "cp3"
	)

	It("narrows the pre-pull plan to the control plane nodes once, and widens it again, keeping the excluded nodes out", func() {
		p := OSPrePull("r", "registry.example.com/os:v1", "v1", "1.0.0", "")
		ExcludeNodes(p, []string{excluded})
		before := len(p.Spec.NodeSelector.MatchExpressions)

		Expect(IsControlPlaneFirst(p)).To(BeFalse())
		ControlPlaneFirst(p)
		ControlPlaneFirst(p)
		Expect(IsControlPlaneFirst(p)).To(BeTrue())
		Expect(p.Spec.NodeSelector.MatchExpressions).To(HaveLen(before + 1))

		Expect(AllNodes(p)).To(BeTrue())
		Expect(AllNodes(p)).To(BeFalse())
		Expect(IsControlPlaneFirst(p)).To(BeFalse())
		Expect(p.Spec.NodeSelector.MatchExpressions).To(HaveLen(before))
		Expect(p.Spec.NodeSelector.MatchExpressions).To(ContainElement(metav1.LabelSelectorRequirement{
			Key: hostnameLabel, Operator: metav1.LabelSelectorOpNotIn, Values: []string{excluded},
		}))
	})

	It("does not treat the control plane selector of the control plane plan as the pre-pull narrowing", func() {
		p, err := OSControlPlane("r", "registry.example.com/os:v1", "v1", "1.0.0", true)
		Expect(err).NotTo(HaveOccurred())
		// The control plane plan selects with the same requirement; AllNodes is only ever applied to the pre-pull plan.
		Expect(IsControlPlaneFirst(p)).To(BeTrue())
	})

	It("limits a plan to some hostnames, replaces the limit, and removes it", func() {
		p, err := OSControlPlane("r", "registry.example.com/os:v1", "v1", "1.0.0", true)
		Expect(err).NotTo(HaveOccurred())
		ExcludeNodes(p, []string{excluded})

		_, limited := OnlyNodesOf(p)
		Expect(limited).To(BeFalse())
		Expect(AnyNodes(p)).To(BeFalse())

		OnlyNodes(p, []string{"cp2"})
		OnlyNodes(p, []string{third, "cp1", third})
		hostnames, limited := OnlyNodesOf(p)
		Expect(limited).To(BeTrue())
		Expect(hostnames).To(Equal([]string{"cp1", third}))
		Expect(p.Spec.NodeSelector.MatchExpressions).To(HaveLen(3))

		Expect(AnyNodes(p)).To(BeTrue())
		_, limited = OnlyNodesOf(p)
		Expect(limited).To(BeFalse())
		Expect(p.Spec.NodeSelector.MatchExpressions).To(HaveLen(2))
	})
})
