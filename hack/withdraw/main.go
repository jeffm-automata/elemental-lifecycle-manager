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

// Command withdraw marks a release as withdrawn in its registry, or offers it again.
//
// It sets (or removes) the annotation lifecycle.suse.com/withdrawn on the manifest of the release manifest image
// and pushes the manifest under the same tag. Layers and configuration stay as they are, so nodes and clusters
// that use the release are not affected; the digest of the manifest changes. The Lifecycle Manager refuses a
// withdrawn release as an upgrade target (admission webhook and pre-flight) and reports the reason given here.
//
//	go run ./hack/withdraw -ref registry.example.com/rke2-manifest:1.37.2-30.1 -reason "Defective: ..."
//	go run ./hack/withdraw -ref registry.example.com/rke2-manifest:1.37.2-30.1 -remove
//	go run ./hack/withdraw -ref registry.example.com/rke2-manifest:1.37.2-30.1 -show
//
// It is run by whoever publishes releases, with push rights on the repository. Credentials come from the
// default keychain (docker or podman login).
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/suse/elemental-lifecycle-manager/internal/release"
)

func main() {
	ref := flag.String("ref", "", "release manifest image, <repository>:<version>")
	reason := flag.String("reason", "", "why the release is withdrawn; one sentence, shown to whoever asks for the release")
	remove := flag.Bool("remove", false, "offer the release again: remove the annotation")
	show := flag.Bool("show", false, "only print whether the release is withdrawn; change nothing")
	flag.Parse()

	if err := run(*ref, *reason, *remove, *show); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ref, reason string, remove, show bool) error {
	colon := strings.LastIndex(ref, ":")
	if colon <= strings.LastIndex(ref, "/") || colon == len(ref)-1 {
		return fmt.Errorf("-ref must be <repository>:<version>")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if !show {
		if !remove && strings.TrimSpace(reason) == "" {
			return fmt.Errorf("-reason is required: say why the release is withdrawn")
		}

		digest, err := release.Withdraw(ctx, ref, strings.TrimSpace(reason), remove)
		if err != nil {
			return err
		}
		fmt.Printf("pushed %s@%s\n", ref, digest)
	}

	facts, err := release.ReadFacts(ctx, ref[:colon], ref[colon+1:])
	if err != nil {
		return err
	}

	if facts.Withdrawn {
		fmt.Printf("%s is WITHDRAWN: %s\n", ref, facts.WithdrawnReason)
	} else {
		fmt.Printf("%s is offered (not withdrawn)\n", ref)
	}

	return nil
}
