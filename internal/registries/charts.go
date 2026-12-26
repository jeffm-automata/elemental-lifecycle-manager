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

package registries

import (
	"net/url"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
)

// HTTPChartsPrefix is the repository prefix under which a mirror holds the charts of a release that come from an
// HTTP(S) chart repository: <mirror>/charts/<repository name>/<chart>:<version>, with the repository name the
// release gives it. An OCI chart repository keeps its own path in the mirror, as an image does. This is the layout
// that `release mirror` of the Elemental tool writes.
const HTTPChartsPrefix = "charts"

// ChartTag is the tag of a chart version in an OCI registry: Helm writes '+' as '_'.
func ChartTag(version string) string {
	return strings.ReplaceAll(version, "+", "_")
}

// ChartMirrors returns the places in the mirrors where a chart of the release may be, in the order to try them. Each
// Ref is the chart's OCI reference there (repository and tag). Empty when no mirror applies to the repository: the
// chart then comes from its repository as before.
//
//   - repository oci://host/path: the mirror endpoints of host (or "*"); the reference is <endpoint>/<path>/<chart>
//     with the mirror's rewrite rules applied, as for an image;
//   - repository http(s)://host/...: the mirror endpoints of host (or "*"); the reference is
//     <endpoint>/charts/<repository name>/<chart>. Rewrite rules do not apply.
func (c *Config) ChartMirrors(repository *url.URL, repositoryName, chart, version string) []Endpoint {
	if !c.HasMirrors() || repository == nil || chart == "" || version == "" {
		return nil
	}
	tag := ChartTag(version)

	switch repository.Scheme {
	case "oci":
		reference := strings.TrimSuffix(repository.Host+repository.Path, "/") + "/" + chart + ":" + tag
		endpoints, err := c.Endpoints(reference)
		if err != nil {
			return nil
		}
		var out []Endpoint
		for _, ep := range endpoints {
			if ep.Mirror {
				out = append(out, ep)
			}
		}
		return out
	case "http", "https":
		if repositoryName == "" {
			return nil
		}
		m, ok := c.mirrorFor(repository.Host)
		if !ok {
			return nil
		}
		ref, err := name.ParseReference(HTTPChartsPrefix + "/" + repositoryName + "/" + chart + ":" + tag)
		if err != nil {
			return nil
		}
		var out []Endpoint
		for _, raw := range m.Endpoints {
			if ep, ok := c.mirrorEndpoint(raw, HTTPChartsPrefix+"/"+repositoryName+"/"+chart, ref, nil); ok {
				out = append(out, ep)
			}
		}
		return out
	default:
		return nil
	}
}

// OCIChart splits a chart's reference in a mirror into what a HelmChart resource takes: spec.chart is
// oci://<registry>/<repository> and spec.version the chart version.
func OCIChart(ep Endpoint) string {
	return "oci://" + ep.Ref.Context().RegistryStr() + "/" + ep.Ref.Context().RepositoryStr()
}
