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

package ha_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/suse/elemental-lifecycle-manager/internal/ha"
)

func TestLeaderElectionIsOffWithoutTheFlag(t *testing.T) {
	opts := ctrl.Options{}
	ha.LeaderElection(&opts, false)
	if opts.LeaderElection || opts.LeaderElectionReleaseOnCancel || opts.GracefulShutdownTimeout != nil || opts.LeaseDuration != nil {
		t.Fatalf("leader election set up without --leader-elect: %+v", opts)
	}
	if opts.LeaderElectionID != ha.LeaderElectionID {
		t.Fatalf("lease name %q, want %q", opts.LeaderElectionID, ha.LeaderElectionID)
	}
}

func TestLeaderElectionStepsDownWhenStopped(t *testing.T) {
	opts := ctrl.Options{}
	ha.LeaderElection(&opts, true)
	if !opts.LeaderElection || !opts.LeaderElectionReleaseOnCancel {
		t.Fatalf("leader election or release on cancel off: %+v", opts)
	}
	// The scaffold's name: a replica of an earlier version holds the same Lease.
	if opts.LeaderElectionID != "aeabae07.suse.com" {
		t.Fatalf("lease name %q changed", opts.LeaderElectionID)
	}
	// The chart gives a pod 10 s after its preStop hook; the Lease has to be given up within them.
	if opts.GracefulShutdownTimeout == nil || *opts.GracefulShutdownTimeout >= 10*time.Second {
		t.Fatalf("graceful shutdown %v does not fit into the pod's 10 s", opts.GracefulShutdownTimeout)
	}
}

// L74: a leader that cannot renew for 10 s (controller-runtime's default) ends its process and takes its webhook
// server with it; a kube-apiserver stopped for an OS upgrade stalled the leader's API calls longer than that.
func TestLeaderRidesOutAnAPIStall(t *testing.T) {
	opts := ctrl.Options{}
	ha.LeaderElection(&opts, true)
	if opts.LeaseDuration == nil || opts.RenewDeadline == nil || opts.RetryPeriod == nil {
		t.Fatalf("lease timings left to the defaults: %+v", opts)
	}
	if *opts.RenewDeadline < 30*time.Second {
		t.Fatalf("renew deadline %v: a leader gives up during an API stall of that length", *opts.RenewDeadline)
	}
	// The other replica may take the Lease only after the leader has stopped acting on it, with room for clock skew.
	if *opts.LeaseDuration-*opts.RenewDeadline < 10*time.Second {
		t.Fatalf("lease duration %v leaves less than 10 s over the renew deadline %v", *opts.LeaseDuration, *opts.RenewDeadline)
	}
	// A stopping leader releases the Lease; the next replica sees that within one retry period.
	if *opts.RetryPeriod > 2*time.Second {
		t.Fatalf("retry period %v makes a rollout hand-over slower than before", *opts.RetryPeriod)
	}
}

func TestReadyWithoutWebhookDoesNotStartTheServer(t *testing.T) {
	called := false
	check := ha.ReadyCheck(func() webhook.Server { called = true; return nil }, false)
	if err := check(nil); err != nil {
		t.Fatalf("ready check without webhook: %v", err)
	}
	if called {
		t.Fatal("the webhook server was asked for with the webhook off; the manager would start it without a certificate")
	}
}

func TestReadyFollowsTheWebhookServer(t *testing.T) {
	server := newWebhookServer(t)
	check := ha.ReadyCheck(func() webhook.Server { return server }, true)
	if err := check(nil); err == nil {
		t.Fatal("ready before the webhook server was started")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- server.Start(ctx) }()
	waitFor(t, 10*time.Second, "the webhook server to answer", func() bool { return check(nil) == nil })

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("webhook server: %v", err)
	}
	waitFor(t, 10*time.Second, "the stopped webhook server to be not ready", func() bool { return check(nil) != nil })
}

// Two replicas against one API server: exactly one runs the controllers, both serve the webhook and are ready, and
// the other takes over at once when the leader is stopped.
func TestTwoReplicasOneLeaderBothReady(t *testing.T) {
	assets := os.Getenv("KUBEBUILDER_ASSETS")
	if assets == "" {
		t.Skip("KUBEBUILDER_ASSETS is not set (envtest)")
	}
	env := &envtest.Environment{BinaryAssetsDirectory: assets}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("starting envtest: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })

	a := startReplica(t, cfg, "a")
	b := startReplica(t, cfg, "b")

	waitFor(t, 30*time.Second, "both replicas to be ready", func() bool { return a.ready() == nil && b.ready() == nil })
	waitFor(t, 30*time.Second, "a leader", func() bool { return a.leading() || b.leading() })
	// Long enough for a second leader to appear if the election did not work (retry period 2 s).
	time.Sleep(5 * time.Second)
	if a.leading() == b.leading() {
		t.Fatalf("leading: a=%v b=%v, want exactly one", a.leading(), b.leading())
	}
	if a.ready() != nil || b.ready() != nil {
		t.Fatalf("a replica that does not lead must stay ready: a=%v b=%v", a.ready(), b.ready())
	}

	leader, follower := a, b
	if b.leading() {
		leader, follower = b, a
	}
	stopped := time.Now()
	leader.stop(t)
	// Without the release on cancel the follower waits for the lease to run out (60 s) and its next retry.
	waitFor(t, 10*time.Second, "the other replica to take over", follower.leading)
	t.Logf("takeover after %s", time.Since(stopped).Round(100*time.Millisecond))
	if follower.ready() != nil {
		t.Fatalf("the new leader is not ready: %v", follower.ready())
	}
	follower.stop(t)
}

type replica struct {
	mu      sync.Mutex
	running bool
	check   func() error
	cancel  context.CancelFunc
	done    chan error
}

func (r *replica) leading() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running
}

func (r *replica) ready() error { return r.check() }

func (r *replica) stop(t *testing.T) {
	t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatalf("manager: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the manager did not stop")
	}
}

func startReplica(t *testing.T, cfg *rest.Config, name string) *replica {
	t.Helper()
	server := newWebhookServer(t)
	opts := ctrl.Options{
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress:  "0",
		WebhookServer:           server,
		LeaderElectionNamespace: "default",
	}
	ha.LeaderElection(&opts, true)
	mgr, err := ctrl.NewManager(cfg, opts)
	if err != nil {
		t.Fatalf("replica %s: %v", name, err)
	}

	r := &replica{done: make(chan error, 1)}
	// A runnable without NeedLeaderElection runs in the elected replica only, like the controllers.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		r.mu.Lock()
		r.running = true
		r.mu.Unlock()
		<-ctx.Done()
		r.mu.Lock()
		r.running = false
		r.mu.Unlock()
		return nil
	})); err != nil {
		t.Fatalf("replica %s: %v", name, err)
	}
	checker := ha.ReadyCheck(mgr.GetWebhookServer, true)
	r.check = func() error { return checker(nil) }

	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() { r.done <- mgr.Start(ctx) }()
	t.Cleanup(cancel)
	return r
}

// newWebhookServer returns a webhook server on a free local port with a self-signed certificate.
func newWebhookServer(t *testing.T) webhook.Server {
	t.Helper()
	dir := t.TempDir()
	writeCertificate(t, dir)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("finding a free port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatalf("freeing port: %v", err)
	}

	return webhook.NewServer(webhook.Options{Host: "127.0.0.1", Port: port, CertDir: dir})
}

func writeCertificate(t *testing.T, dir string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, filepath.Join(dir, "tls.crt"), "CERTIFICATE", der)
	writePEM(t, filepath.Join(dir, "tls.key"), "EC PRIVATE KEY", keyDER)
}

func writePEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", limit, what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
