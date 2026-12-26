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
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Fetch is one read of a reference at one endpoint.
type Fetch func(ref name.Reference, opts ...remote.Option) error

// Options returns the go-containerregistry options for an endpoint: its credential, its TLS setting, the platform of
// the Lifecycle Manager and the context.
func (e Endpoint) Options(ctx context.Context) ([]remote.Option, error) {
	auth, err := e.Authenticator()
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if e.InsecureSkipVerify {
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{}
		}
		transport.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // G402: set for this registry in the cluster's registries.yaml
	}
	return []remote.Option{
		remote.WithAuth(auth),
		remote.WithTransport(transport),
		remote.WithPlatform(v1.Platform{OS: runtime.GOOS, Architecture: runtime.GOARCH}),
		remote.WithContext(ctx),
	}, nil
}

// Try reads the reference at its endpoints in their order (see Config.Endpoints) until one read succeeds. The error
// names every endpoint tried and why it failed. A nil Config tries the reference's own registry only.
func (c *Config) Try(ctx context.Context, reference string, fetch Fetch) (Endpoint, error) {
	endpoints, err := c.Endpoints(reference)
	if err != nil {
		return Endpoint{}, err
	}
	var failures []string
	var last error
	for _, ep := range endpoints {
		if ctx.Err() != nil {
			break
		}
		opts, err := ep.Options(ctx)
		if err == nil {
			err = fetch(ep.Ref, opts...)
		}
		if err == nil {
			return ep, nil
		}
		last = err
		failures = append(failures, fmt.Sprintf("%s: %v", ep, err))
	}
	if len(endpoints) == 1 && last != nil {
		// Without a mirror the error is the one the caller always got.
		return Endpoint{}, last
	}
	if ctx.Err() != nil && last == nil {
		return Endpoint{}, ctx.Err()
	}
	return Endpoint{}, errors.New(strings.Join(failures, "; "))
}
