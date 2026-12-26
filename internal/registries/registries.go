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

// Package registries lets the Lifecycle Manager fetch what a release names through the registry setting of the
// cluster: the RKE2 registries.yaml of its nodes (mirrors and configs). The nodes' container runtime already pulls
// every image through it: the images of the charts, the Kubernetes upgrade image and the OS image, which the OS
// plans run as their container and the tool upgrades from (containerd's copy). What the Lifecycle Manager fetches
// itself did not: the release manifest image, the facts that the admission webhook and the pre-flight checks read,
// and the charts that the Helm Controller pulls from the repository the release names. With one private registry
// set as a mirror, these now go through it too.
//
// The rules follow RKE2 (containerd):
//   - mirrors are keyed by registry host ("docker.io", "registry.suse.com:443") or "*" for every registry without an
//     entry of its own; the endpoints of the entry are tried in their order, then the registry itself (containerd
//     always falls back to the default endpoint);
//   - "rewrite" maps a regular expression on the repository to its replacement, for the mirror endpoints only;
//   - configs are keyed by the host (and port) of an endpoint or registry: auth (username and password, auth, or
//     identity token) and tls.insecure_skip_verify. A CA file or a client certificate names a file on the node that
//     the Lifecycle Manager does not read; such an endpoint is used with the system's trust store.
//   - an endpoint with a path (containerd's override_path) is not used by the Lifecycle Manager: it is skipped.
package registries

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"go.yaml.in/yaml/v3"
)

// FileEnv names the environment variable with the path of the registries file the Lifecycle Manager reads. The chart
// sets it when it mounts the nodes' file (or a Secret with one). Unset or empty: no registry setting, every
// reference is fetched from its own registry as before.
const FileEnv = "ELEMENTAL_REGISTRIES_FILE"

// Wildcard is the key of the mirror entry for every registry without one of its own.
const Wildcard = "*"

// Config is a parsed registries.yaml.
type Config struct {
	Mirrors map[string]Mirror     `yaml:"mirrors"`
	Configs map[string]HostConfig `yaml:"configs"`
}

// Mirror is one entry of the mirrors section.
type Mirror struct {
	Endpoints []string          `yaml:"endpoint"`
	Rewrites  map[string]string `yaml:"rewrite"`
}

// HostConfig is one entry of the configs section.
type HostConfig struct {
	Auth *Auth `yaml:"auth"`
	TLS  *TLS  `yaml:"tls"`
}

// Auth holds the credentials of a registry host.
type Auth struct {
	Username      string `yaml:"username"`
	Password      string `yaml:"password"`
	Auth          string `yaml:"auth"`
	IdentityToken string `yaml:"identity_token"`
}

// TLS holds the TLS settings of a registry host that the Lifecycle Manager uses.
type TLS struct {
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify"`
	CAFile             string `yaml:"ca_file"`
	CertFile           string `yaml:"cert_file"`
	KeyFile            string `yaml:"key_file"`
}

// Endpoint is one place to fetch a reference from, in the order they are tried.
type Endpoint struct {
	// Ref is the reference at this endpoint (registry host, rewritten repository, same tag or digest).
	Ref name.Reference
	// Host is the host (and port) of the endpoint; the key of its configs entry.
	Host string
	// Mirror says that the endpoint is a mirror, not the registry the reference names.
	Mirror bool
	// PlainHTTP says that the endpoint speaks HTTP without TLS.
	PlainHTTP bool
	// InsecureSkipVerify says that the endpoint's certificate is not verified.
	InsecureSkipVerify bool
	// Auth is the configured credential of the endpoint's host, nil when there is none.
	Auth *Auth
}

// Load reads the registries file at path. A path that is empty or a file that does not exist is no setting (nil, nil).
func Load(path string) (*Config, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading registries file %s: %w", path, err)
	}
	return Parse(data)
}

// FromEnv loads the file that FileEnv names. It is read again at every call, so that a change of the nodes' file
// is seen without a restart.
func FromEnv() (*Config, error) {
	return Load(os.Getenv(FileEnv))
}

// Parse parses the content of a registries.yaml. Empty content is a setting that names nothing.
func Parse(data []byte) (*Config, error) {
	c := &Config{}
	if err := yaml.Unmarshal(data, c); err != nil {
		return nil, fmt.Errorf("parsing registries file: %w", err)
	}
	return c, nil
}

// HasMirrors reports whether the setting names any mirror.
func (c *Config) HasMirrors() bool {
	return c != nil && len(c.Mirrors) > 0
}

// mirrorFor returns the mirror entry of a registry host, or the wildcard entry.
func (c *Config) mirrorFor(host string) (Mirror, bool) {
	if c == nil {
		return Mirror{}, false
	}
	if m, ok := c.Mirrors[host]; ok {
		return m, true
	}
	// docker.io is also known as index.docker.io; RKE2 keys it as docker.io.
	if host == name.DefaultRegistry {
		if m, ok := c.Mirrors["docker.io"]; ok {
			return m, true
		}
	}
	m, ok := c.Mirrors[Wildcard]
	return m, ok
}

func (c *Config) hostConfig(host string) HostConfig {
	if c == nil {
		return HostConfig{}
	}
	if hc, ok := c.Configs[host]; ok {
		return hc
	}
	if host == name.DefaultRegistry {
		return c.Configs["docker.io"]
	}
	return HostConfig{}
}

// Endpoints returns the places to fetch the reference from, in the order to try them: the mirror endpoints (with the
// repository rewritten), then the registry the reference names. Without a setting it is the reference alone.
func (c *Config) Endpoints(reference string) ([]Endpoint, error) {
	reference = strings.TrimPrefix(reference, "oci://")
	ref, err := name.ParseReference(reference)
	if err != nil {
		return nil, fmt.Errorf("parsing image reference %s: %w", reference, err)
	}
	registry := ref.Context().RegistryStr()
	repository := ref.Context().RepositoryStr()

	var out []Endpoint
	if m, ok := c.mirrorFor(registry); ok {
		for _, raw := range m.Endpoints {
			ep, ok := c.mirrorEndpoint(raw, repository, ref, m.Rewrites)
			if ok {
				out = append(out, ep)
			}
		}
	}

	own := c.hostConfig(registry)
	upstream := Endpoint{Ref: ref, Host: registry, Auth: own.Auth}
	if own.TLS != nil {
		upstream.InsecureSkipVerify = own.TLS.InsecureSkipVerify
	}
	if !containsHost(out, registry) {
		out = append(out, upstream)
	}
	return out, nil
}

func containsHost(endpoints []Endpoint, host string) bool {
	for _, e := range endpoints {
		if e.Host == host && !e.Mirror {
			return true
		}
	}
	return false
}

// mirrorEndpoint turns one endpoint URL of a mirror entry into the reference to fetch there. An endpoint that is not
// a URL with a host, or that has a path, is skipped.
func (c *Config) mirrorEndpoint(raw, repository string, ref name.Reference, rewrites map[string]string) (Endpoint, bool) {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return Endpoint{}, false
	}
	if p := strings.Trim(u.Path, "/"); p != "" && p != "v2" {
		return Endpoint{}, false
	}
	plain := u.Scheme == "http"

	repository = rewrite(repository, rewrites)
	opts := []name.Option{name.StrictValidation}
	if plain {
		opts = append(opts, name.Insecure)
	}
	repo, err := name.NewRepository(u.Host+"/"+repository, opts...)
	if err != nil {
		return Endpoint{}, false
	}
	var at name.Reference
	switch r := ref.(type) {
	case name.Digest:
		at = repo.Digest(r.DigestStr())
	case name.Tag:
		at = repo.Tag(r.TagStr())
	default:
		return Endpoint{}, false
	}

	hc := c.hostConfig(u.Host)
	ep := Endpoint{Ref: at, Host: u.Host, Mirror: true, PlainHTTP: plain, Auth: hc.Auth}
	if hc.TLS != nil {
		ep.InsecureSkipVerify = hc.TLS.InsecureSkipVerify
	}
	return ep, true
}

// rewrite applies the first rewrite rule (in the order of their expressions) that matches the repository.
func rewrite(repository string, rules map[string]string) string {
	keys := make([]string, 0, len(rules))
	for k := range rules {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, expr := range keys {
		re, err := regexp.Compile(expr)
		if err != nil || !re.MatchString(repository) {
			continue
		}
		return re.ReplaceAllString(repository, rules[expr])
	}
	return repository
}

// Authenticator returns the credential of an endpoint for go-containerregistry: the configured one, else the default
// keychain (as before the registry setting).
func (e Endpoint) Authenticator() (authn.Authenticator, error) {
	if e.Auth == nil {
		return authn.DefaultKeychain.Resolve(e.Ref.Context())
	}
	cfg := authn.AuthConfig{Username: e.Auth.Username, Password: e.Auth.Password, IdentityToken: e.Auth.IdentityToken}
	if e.Auth.Auth != "" && cfg.Username == "" {
		decoded, err := base64.StdEncoding.DecodeString(e.Auth.Auth)
		if err != nil {
			return nil, fmt.Errorf("auth of registry %s is not base64: %w", e.Host, err)
		}
		user, pass, ok := strings.Cut(string(decoded), ":")
		if !ok {
			return nil, fmt.Errorf("auth of registry %s is not user:password", e.Host)
		}
		cfg.Username, cfg.Password = user, pass
	}
	return authn.FromConfig(cfg), nil
}

// String names the endpoint for messages, without credentials.
func (e Endpoint) String() string {
	if e.Mirror {
		return "mirror " + e.Ref.Name()
	}
	return e.Ref.Name()
}

// CopySubcommand is the subcommand of the manager binary that the chart's init container runs to hand the nodes'
// registries file to the Lifecycle Manager: the file is root's and mode 0600 on the node, the Lifecycle Manager runs
// as an unprivileged user.
const CopySubcommand = "copy-registries"

// Copy writes the registries file src to dst, owned by uid:gid with mode 0400, after checking that it parses. A src
// that does not exist writes nothing: the node has no registry setting.
func Copy(src, dst string, uid, gid int) error {
	data, err := os.ReadFile(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s: %w", src, err)
	}
	if _, err := Parse(data); err != nil {
		return fmt.Errorf("%s: %w", src, err)
	}
	tmp := dst + ".new"
	if err := os.WriteFile(tmp, data, 0o400); err != nil {
		return fmt.Errorf("writing %s: %w", tmp, err)
	}
	if err := os.Chown(tmp, uid, gid); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("handing %s to %d:%d: %w", tmp, uid, gid, err)
	}
	return os.Rename(tmp, dst)
}
