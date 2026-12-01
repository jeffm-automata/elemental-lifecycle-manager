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

package upgrade

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
)

type namedHandler struct {
	phase Phase
	ran   *[]Phase
}

func (h namedHandler) Phase() Phase { return h.phase }

func (h namedHandler) Reconcile(context.Context, *Config) (*PhaseStatus, error) {
	*h.ran = append(*h.ran, h.phase)
	return &PhaseStatus{State: lifecyclev1alpha1.UpgradeSucceeded}, nil
}

var _ = Describe("Pipeline", func() {
	var (
		ran      []Phase
		pipeline *Pipeline
	)

	BeforeEach(func() {
		ran = nil
		pipeline = NewPipeline(
			namedHandler{PhasePriorityHelmCharts, &ran},
			namedHandler{PhaseOS, &ran},
			namedHandler{PhaseKubernetes, &ran},
			namedHandler{PhaseHelmCharts, &ran},
		)
	})

	It("runs every phase in order for an upgrade", func() {
		result, err := pipeline.Reconcile(context.Background(), &Config{})

		Expect(err).NotTo(HaveOccurred())
		Expect(ran).To(Equal([]Phase{PhasePriorityHelmCharts, PhaseOS, PhaseKubernetes, PhaseHelmCharts}))
		Expect(result.PhaseStates).To(HaveLen(4))
		Expect(result.AllComplete()).To(BeTrue())
	})

	It("leaves out the phases that visit nodes when only the components are reconciled, and reports nothing for them", func() {
		result, err := pipeline.Reconcile(context.Background(), &Config{ComponentsOnly: true})

		Expect(err).NotTo(HaveOccurred())
		Expect(ran).To(Equal([]Phase{PhasePriorityHelmCharts, PhaseHelmCharts}))
		Expect(result.PhaseStates).To(HaveLen(2))
		Expect(result.PhaseStates).NotTo(HaveKey(PhaseOS))
		Expect(result.PhaseStates).NotTo(HaveKey(PhaseKubernetes))
		Expect(result.AllComplete()).To(BeTrue())
	})

	It("knows which phases visit nodes", func() {
		Expect(PhaseOS.VisitsNodes()).To(BeTrue())
		Expect(PhaseKubernetes.VisitsNodes()).To(BeTrue())
		Expect(PhaseLCM.VisitsNodes()).To(BeFalse())
		Expect(PhasePriorityHelmCharts.VisitsNodes()).To(BeFalse())
		Expect(PhaseHelmCharts.VisitsNodes()).To(BeFalse())
	})
})
