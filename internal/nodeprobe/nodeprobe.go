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

// Package nodeprobe answers one question about a node without changing it: from which operating system image
// was the system that is running deployed?
//
// The controller cannot see that through the Kubernetes API: two builds of the same operating system report the
// same node information. Until now only the upgrade job knew, and the upgrade job runs in the operating system
// image of the release (a pull of more than a gigabyte) after the node has been cordoned. For a node that is on
// the release already, e.g. every node of a cluster created from the node image of that release, that visit
// changes nothing and still costs minutes per node.
//
// The probe is the same binary as the Lifecycle Manager, run once per node by a plan that neither cordons nor
// drains. It reads two files of the host and writes the answer where the kubelet reports it: the termination
// message of its container.
package nodeprobe

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	// Subcommand is the first argument that makes the Lifecycle Manager binary run the probe instead of the controller.
	Subcommand = "probe-node"

	deploymentFile  = "etc/elemental/deployment.yaml"
	releaseMarker   = "etc/elemental/release.yaml"
	terminationFile = "/dev/termination-log"
)

// Result is what a node says about the system it runs.
type Result struct {
	// OSImage is the operating system image that the running system was deployed from, without a scheme,
	// e.g. "registry.example.com/os:16.1-79.18". Empty when the node does not say.
	OSImage string `json:"osImage"`
	// Source says where OSImage was read: "deployment" (the system was deployed from an OCI image, i.e. it was
	// upgraded at least once) or "marker" (a freshly installed system: the release marker that the image
	// build recorded). Empty when OSImage is.
	Source string `json:"source,omitempty"`
	// ReleaseManifest is the release manifest that the release marker of the running system names, without a
	// scheme, e.g. "registry.example.com/rke2-manifest:1.37.2-42.1": the release the system was built from.
	// Empty when the marker does not exist or names none. It tells which release a node was installed from as long
	// as Source is "marker", that is until its first upgrade.
	ReleaseManifest string `json:"releaseManifest,omitempty"`
	// MarkerCurrent says that the release marker of an upgraded node (Source "deployment") names the image of its
	// deployment: the tool that upgraded it recorded the release it installed (elemental3ctl upgrade
	// --release-manifest), so the marker describes the running snapshot. Older tools drop the marker at an upgrade.
	MarkerCurrent bool `json:"markerCurrent,omitempty"`
	// Error says why nothing could be read. A node that does not answer is upgraded as before.
	Error string `json:"error,omitempty"`
	// NodeUID is the UID of the Node object that gave the answer. The probe does not know it: the Lifecycle Manager
	// sets it when it keeps the answer, so that the answer of a machine is not taken for a later machine of the same
	// name. Empty in answers kept before it existed.
	NodeUID string `json:"nodeUID,omitempty"`
}

var (
	uriLine    = regexp.MustCompile(`(?m)^\s*uri:\s*["']?([^"'\s]+)["']?\s*$`)
	markerLine = regexp.MustCompile(`(?m)^osImage:\s*["']?([^"'\s]+)["']?\s*$`)
	// manifestLine is the release manifest in the release marker.
	manifestLine = regexp.MustCompile(`(?m)^releaseManifest:\s*["']?([^"'\s]+)["']?\s*$`)
)

// Read reads the answer below the given root of the host's filesystem. It follows the rule of the upgrade job
// (templates/os-upgrade.sh.tpl): a deployment that refers to an OCI image tells the image; a deployment
// that does not (a fresh installation from a raw image) leaves it to the release marker.
//
// The release manifest that the marker names is reported in every case in which the marker can be read.
func Read(hostRoot string) Result {
	marker, markerErr := os.ReadFile(filepath.Join(hostRoot, releaseMarker))
	manifest, markerImage := "", ""
	if markerErr == nil {
		if match := manifestLine.FindStringSubmatch(string(marker)); match != nil {
			manifest = strings.TrimPrefix(match[1], "oci://")
		}
		if match := markerLine.FindStringSubmatch(string(marker)); match != nil {
			markerImage = strings.TrimPrefix(match[1], "oci://")
		}
	}

	deployment, err := os.ReadFile(filepath.Join(hostRoot, deploymentFile))
	if err != nil {
		return Result{Error: fmt.Sprintf("reading %s: %v", deploymentFile, err), ReleaseManifest: manifest}
	}

	for _, match := range uriLine.FindAllStringSubmatch(string(deployment), -1) {
		if image, ok := strings.CutPrefix(match[1], "oci://"); ok {
			return Result{OSImage: image, Source: "deployment", ReleaseManifest: manifest, MarkerCurrent: SameImage(markerImage, image)}
		}
	}

	if markerErr != nil {
		return Result{Error: fmt.Sprintf("the system was not deployed from an OCI image and %s can not be read: %v", releaseMarker, markerErr)}
	}

	if match := markerLine.FindStringSubmatch(string(marker)); match != nil {
		return Result{OSImage: strings.TrimPrefix(match[1], "oci://"), Source: "marker", ReleaseManifest: manifest}
	}

	return Result{Error: releaseMarker + " names no operating system image", ReleaseManifest: manifest}
}

// InstalledFrom returns the release manifest repository and the version that the running system of a node was made
// from, when its answer tells: the node still runs its installation (Source "marker") and the marker names a
// manifest, or the node was upgraded by a tool that recorded the release it installed (the marker names the image of
// the deployment). A marker that names another image than the deployment describes an earlier snapshot and tells
// nothing.
func (r Result) InstalledFrom() (repository, version string, ok bool) {
	if r.Error != "" || r.ReleaseManifest == "" {
		return "", "", false
	}
	if r.Source != "marker" && (r.Source != "deployment" || !r.MarkerCurrent) {
		return "", "", false
	}

	ref := strings.TrimPrefix(r.ReleaseManifest, "oci://")
	if at := strings.Index(ref, "@"); at >= 0 {
		ref = ref[:at]
	}
	slash := strings.LastIndex(ref, "/")
	colon := strings.LastIndex(ref, ":")
	if colon <= slash || colon == len(ref)-1 {
		return "", "", false
	}

	return ref[:colon], ref[colon+1:], true
}

// Run is the probe as the plan starts it: it writes the answer as the termination message of the container
// and to the standard output. It never fails: a node that can not answer says so.
func Run(hostRoot string) {
	data, _ := json.Marshal(Read(hostRoot))
	fmt.Println(string(data))
	_ = os.WriteFile(terminationFile, data, 0o644) //nolint:gosec // read by the kubelet
}

// Parse reads a termination message written by Run.
func Parse(message string) (Result, bool) {
	var result Result
	if strings.TrimSpace(message) == "" || json.Unmarshal([]byte(message), &result) != nil {
		return Result{}, false
	}
	return result, true
}

// SameImage reports whether two operating system image references name the same image. The release manifest and
// the node may spell the reference with or without the "oci://" scheme.
func SameImage(a, b string) bool {
	a, b = strings.TrimPrefix(strings.TrimSpace(a), "oci://"), strings.TrimPrefix(strings.TrimSpace(b), "oci://")
	return a != "" && a == b
}
