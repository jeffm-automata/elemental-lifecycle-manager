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

package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	"k8s.io/client-go/discovery"
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	helmv1 "github.com/k3s-io/helm-controller/pkg/apis/helm.cattle.io/v1"
	upgradecattlev1 "github.com/rancher/system-upgrade-controller/pkg/apis/upgrade.cattle.io/v1"
	lifecyclev1alpha1 "github.com/suse/elemental-lifecycle-manager/api/v1alpha1"
	"github.com/suse/elemental-lifecycle-manager/internal/controller"
	"github.com/suse/elemental-lifecycle-manager/internal/helm"
	"github.com/suse/elemental-lifecycle-manager/internal/nodeprobe"
	"github.com/suse/elemental-lifecycle-manager/internal/plan"
	"github.com/suse/elemental-lifecycle-manager/internal/preflight"
	"github.com/suse/elemental-lifecycle-manager/internal/registries"
	"github.com/suse/elemental-lifecycle-manager/internal/release"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade"
	"github.com/suse/elemental-lifecycle-manager/internal/upgrade/reconcilers"
	webhookv1alpha1 "github.com/suse/elemental-lifecycle-manager/internal/webhook/v1alpha1"
	// +kubebuilder:scaffold:imports
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(lifecyclev1alpha1.AddToScheme(scheme))
	utilruntime.Must(upgradecattlev1.AddToScheme(scheme))
	utilruntime.Must(helmv1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

// nolint:gocyclo
func main() {
	// The same binary is the probe that a plan runs on every node, see internal/nodeprobe.
	if len(os.Args) > 1 && os.Args[1] == nodeprobe.Subcommand {
		nodeprobe.Run("/host")
		return
	}
	// C60: the chart's init container hands the nodes' registries file to the Lifecycle Manager's user.
	if len(os.Args) == 6 && os.Args[1] == registries.CopySubcommand {
		uid, errU := strconv.Atoi(os.Args[4])
		gid, errG := strconv.Atoi(os.Args[5])
		if errU != nil || errG != nil {
			fmt.Fprintln(os.Stderr, "usage: manager copy-registries <source> <destination> <uid> <gid>")
			os.Exit(2)
		}
		if err := registries.Copy(os.Args[2], os.Args[3], uid, gid); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	var metricsAddr string
	var metricsCertPath, metricsCertName, metricsCertKey string
	var webhookCertPath, webhookCertName, webhookCertKey string
	var enableLeaderElection bool
	var probeAddr string
	var secureMetrics bool
	var enableHTTP2 bool
	var tlsOpts []func(*tls.Config)
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0", "The address the metrics endpoint binds to. "+
		"Use :8443 for HTTPS or :8080 for HTTP, or leave as 0 to disable the metrics service.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.BoolVar(&secureMetrics, "metrics-secure", true,
		"If set, the metrics endpoint is served securely via HTTPS. Use --metrics-secure=false to use HTTP instead.")
	flag.StringVar(&webhookCertPath, "webhook-cert-path", "", "The directory that contains the webhook certificate.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt", "The name of the webhook certificate file.")
	flag.StringVar(&webhookCertKey, "webhook-cert-key", "tls.key", "The name of the webhook key file.")
	flag.StringVar(&metricsCertPath, "metrics-cert-path", "",
		"The directory that contains the metrics server certificate.")
	flag.StringVar(&metricsCertName, "metrics-cert-name", "tls.crt", "The name of the metrics server certificate file.")
	flag.StringVar(&metricsCertKey, "metrics-cert-key", "tls.key", "The name of the metrics server key file.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// if the enable-http2 flag is false (the default), http/2 should be disabled
	// due to its vulnerabilities. More specifically, disabling http/2 will
	// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("Disabling HTTP/2")
		c.NextProtos = []string{"http/1.1"}
	}

	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, disableHTTP2)
	}

	// Initial webhook TLS options
	webhookTLSOpts := tlsOpts
	webhookServerOptions := webhook.Options{
		TLSOpts: webhookTLSOpts,
	}

	if len(webhookCertPath) > 0 {
		setupLog.Info("Initializing webhook certificate watcher using provided certificates",
			"webhook-cert-path", webhookCertPath, "webhook-cert-name", webhookCertName, "webhook-cert-key", webhookCertKey)

		webhookServerOptions.CertDir = webhookCertPath
		webhookServerOptions.CertName = webhookCertName
		webhookServerOptions.KeyName = webhookCertKey
	}

	webhookServer := webhook.NewServer(webhookServerOptions)

	metricsServerOptions := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}

	if secureMetrics {
		metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	if len(metricsCertPath) > 0 {
		setupLog.Info("Initializing metrics certificate watcher using provided certificates",
			"metrics-cert-path", metricsCertPath, "metrics-cert-name", metricsCertName, "metrics-cert-key", metricsCertKey)

		metricsServerOptions.CertDir = metricsCertPath
		metricsServerOptions.CertName = metricsCertName
		metricsServerOptions.KeyName = metricsCertKey
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsServerOptions,
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "aeabae07.suse.com",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		setupLog.Error(err, "Failed to start manager")
		os.Exit(1)
	}

	k8sClient := mgr.GetClient()
	helmClient, err := helm.NewClient()
	if err != nil {
		setupLog.Error(err, "unable to create helm client")
		os.Exit(1)
	}

	discoveryClient, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to setup discovery client")
		os.Exit(1)
	}

	serverVersion, err := discoveryClient.ServerVersion()
	if err != nil {
		setupLog.Error(err, "unable to parse server version")
		os.Exit(1)
	}

	var packagedComponentsHandler reconcilers.KubernetesPackagedComponentsHandler
	switch {
	// Hardening for when the controller supports Kubernetes distributions other than RKE2
	case strings.Contains(serverVersion.GitVersion, "rke2"):
		packagedComponentsHandler = reconcilers.NewRKE2PackagedComponentsHandler(k8sClient, helmClient, nil)
	}

	sucPlanReconciler := reconcilers.NewSUCPlanReconciler(k8sClient)
	// Attempts of upgrade jobs that ended without success are read from the pods of the plans while they exist
	// and kept in the status of the Release. The role lets the Lifecycle Manager list pods, not watch them.
	attempts := &reconcilers.AttemptLog{}
	sucPlanReconciler.PodReader = mgr.GetAPIReader()
	sucPlanReconciler.Attempts = attempts
	// A node that fell back from its trial boot is made schedulable again once its upgrade job is stopped, unless
	// ELEMENTAL_OS_TRIAL_UNCORDON_FALLBACK=false (C59).
	uncordonFallback, err := plan.ParseUncordonFallback(os.Getenv)
	if err != nil {
		setupLog.Error(err, "the uncordon setting of fallen-back nodes is ignored, the default is used")
	}
	sucPlanReconciler.UncordonFallback = uncordonFallback
	// The system-upgrade-controller is moved off a node, through the eviction API, before an OS plan takes that node,
	// unless ELEMENTAL_MOVE_UPGRADE_CONTROLLER=false (L58). Its own drain never evicts it (lab run L57).
	moveUpgradeController, err := reconcilers.ParseMoveUpgradeController(os.Getenv)
	if err != nil {
		setupLog.Error(err, "the setting for moving the system-upgrade-controller is ignored, the default is used")
	}
	sucPlanReconciler.MoveUpgradeController = moveUpgradeController
	// The nodes that one step of a plan takes are cordoned together before the first is drained, unless
	// ELEMENTAL_CORDON_STEP=false (lab run L62: a pod evicted from the first worker of a step was placed on the second,
	// cordoned 2 s later, and stopped by its reboot without an eviction).
	cordonStep, err := reconcilers.ParseCordonStep(os.Getenv)
	if err != nil {
		setupLog.Error(err, "the setting for cordoning the nodes of a step together is ignored, the default is used")
	}

	// The reason of a failed chart upgrade is read from the log of the Helm job.
	jobFailures, err := helm.NewJobFailures()
	if err != nil {
		setupLog.Error(err, "unable to create the reader of Helm job failures")
		os.Exit(1)
	}

	lcmHelmReconciler := reconcilers.NewLCMHelmReconciler(k8sClient, helmClient)
	priorityHelmReconciler := reconcilers.NewPriorityHelmReconciler(k8sClient, helmClient)
	standardHelmReconciler := reconcilers.NewStandardHelmReconciler(k8sClient, helmClient)
	for _, r := range []*reconcilers.HelmReconciler{lcmHelmReconciler, priorityHelmReconciler, standardHelmReconciler} {
		r.JobFailure = jobFailures.Read
	}

	// One pass per node is opt-in: without the variable nothing changes.
	onePassUpgrade, _ := strconv.ParseBool(os.Getenv("ELEMENTAL_UPGRADE_ONE_PASS"))
	if onePassUpgrade {
		setupLog.Info("In place upgrades bring a node to the operating system and Kubernetes version of a release in one pass")
	}

	// The checks before an upgrade are on unless they are switched off.
	agentHandoff, err := plan.ParseHandoffSelector(os.Getenv("ELEMENTAL_AGENT_HANDOFF"))
	if err != nil {
		setupLog.Error(err, "ELEMENTAL_AGENT_HANDOFF is ignored, the default selector is used")
		agentHandoff, _ = plan.ParseHandoffSelector("")
	}
	agentHandoffTimeout, err := plan.ParseHandoffTimeout(os.Getenv("ELEMENTAL_AGENT_HANDOFF_TIMEOUT"))
	if err != nil {
		setupLog.Error(err, "ELEMENTAL_AGENT_HANDOFF_TIMEOUT is ignored")
		agentHandoffTimeout = plan.DefaultHandoffTimeout
	}
	if agentHandoff == nil {
		setupLog.Info("A node that is cordoned and not drained keeps all its pods until its upgrade job reboots it")
	} else {
		setupLog.Info("Pods are evicted from a node that is cordoned and not drained before its upgrade job reboots it",
			"selector", metav1.FormatLabelSelector(agentHandoff), "timeout", agentHandoffTimeout.String())
	}

	var preflightRunner controller.PreflightRunner
	var checker *preflight.Checker
	if enabled, err := strconv.ParseBool(os.Getenv("ELEMENTAL_PREFLIGHT")); err != nil || enabled {
		checker = &preflight.Checker{
			Client:         mgr.GetClient(),
			ReadFacts:      release.ReadFacts,
			ImageReachable: release.ImageReachable,
		}
		if gib, err := strconv.ParseFloat(os.Getenv("ELEMENTAL_PREFLIGHT_MIN_FREE_DISK_GIB"), 64); err == nil && gib > 0 {
			checker.MinFreeDiskBytes = int64(gib * float64(1<<30))
		}
		if checker.NodeFilesystem, err = preflight.NewKubeletFilesystemReader(mgr.GetConfig()); err != nil {
			setupLog.Error(err, "the free disk space of the nodes will not be read before an upgrade")
			checker.NodeFilesystem = nil
		}
		preflightRunner = checker
	} else {
		setupLog.Info("The checks before an upgrade are switched off")
	}

	osReconciler := reconcilers.NewOSReconciler(k8sClient, sucPlanReconciler)
	osReconciler.PackagedComponents = packagedComponentsHandler
	// Without the image of this process the nodes can not be asked, and every node is visited as before.
	osReconciler.ProbeImage = os.Getenv("LCM_IMAGE")
	// How many nodes pull the OS image in advance at the same time. Unset or not a positive number: the plan's default.
	if n, err := reconcilers.ParsePrePullConcurrency(os.Getenv("ELEMENTAL_PREPULL_CONCURRENCY")); err != nil {
		setupLog.Error(err, "ELEMENTAL_PREPULL_CONCURRENCY is ignored")
	} else if n > 0 {
		osReconciler.PrePullConcurrency = n
		setupLog.Info("The OS image is pulled in advance on a limited number of nodes at a time", "concurrency", n)
	}
	// How long the control plane plan waits, at most, for the control plane nodes to have the OS image.
	// Unset: the default.
	if d, err := reconcilers.ParsePrePullWait(os.Getenv("ELEMENTAL_PREPULL_WAIT")); err != nil {
		setupLog.Error(err, "ELEMENTAL_PREPULL_WAIT is ignored")
		osReconciler.PrePullWait = reconcilers.DefaultPrePullWait
	} else {
		osReconciler.PrePullWait = d
		if d == 0 {
			setupLog.Info("The control plane plan does not wait for the OS image to be pulled in advance")
		}
	}
	// The role of the Lifecycle Manager lets it list pods, not watch them: no cache.
	osReconciler.PodReader = mgr.GetAPIReader()
	if checker != nil && osReconciler.ProbeImage != "" {
		// The first Release of a cluster: the checks ask the nodes which release they were installed from, with the
		// probe the operating system phase uses (one probe for both).
		checker.AskNodes = func(ctx context.Context, rel *lifecyclev1alpha1.Release,
			nodes []corev1.Node) (map[string]nodeprobe.Result, []string, bool, error) {
			key := types.NamespacedName{Name: rel.Name, Namespace: rel.Namespace}
			return osReconciler.AskNodes(ctx, key, rel.Spec.Version, nodes)
		}
	}
	kubernetesReconciler := reconcilers.NewKubernetesReconciler(k8sClient, sucPlanReconciler, packagedComponentsHandler)
	if cordonStep {
		cordoner := &reconcilers.StepCordoner{Client: k8sClient}
		osReconciler.CordonStep = cordoner
		kubernetesReconciler.CordonStep = cordoner
	} else {
		setupLog.Info("The nodes of a step of an upgrade plan are cordoned by their own jobs, one after the other")
	}
	// Replicas of some Deployments (by default the Rancher cluster agent, which does not exist without Rancher) are
	// kept from all running on the node that is upgraded. "none" switches it off.
	if spreader := newSpreader(k8sClient, mgr.GetAPIReader()); spreader != nil {
		osReconciler.Spread = spreader
		kubernetesReconciler.Spread = spreader
	}
	// Standing plans are only needed while nobody asks a new machine what it runs.
	kubernetesReconciler.RemovePlansWhenDone = osReconciler.ProbeImage != ""
	// The OS plans upgrade with the tool's trial boot unless it is switched off (C58). A node whose new snapshot does
	// not become healthy falls back to the snapshot it ran before by itself, and the upgrade stops there.
	osUpgrade, err := plan.ParseOSTrial(os.Getenv)
	if err != nil {
		setupLog.Error(err, "the trial boot settings are ignored, the defaults are used")
		osUpgrade = plan.OSUpgrade{Trial: true}
	}
	if osUpgrade.Trial {
		setupLog.Info("OS upgrades boot the new snapshot on trial where the tool of the OS image can, "+
			"and keep it once the node is Ready",
			"timeoutSeconds", osUpgrade.TrialTimeout, "stableSeconds", osUpgrade.TrialStable,
			"ownHealthCheck", osUpgrade.TrialHealth != "")
	} else {
		setupLog.Info("OS upgrades boot the new snapshot without a trial (ELEMENTAL_OS_TRIAL=false)")
	}

	// The Replace strategy counts a node as replaced only when it also runs the image of the release (L49).
	if osReconciler.ProbeImage != "" {
		kubernetesReconciler.Ask = osReconciler.AskNodes
	}

	if err := (&controller.ReleaseReconciler{
		Client:              mgr.GetClient(),
		Scheme:              mgr.GetScheme(),
		RetrieveManifest:    release.RetrieveManifest,
		AutoUpgradeHandler:  lcmHelmReconciler,
		ChartVersion:        os.Getenv("LCM_CHART_VERSION"),
		HelmClient:          helmClient,
		Recorder:            mgr.GetEventRecorder("elemental-lifecycle-manager"),
		OnePassUpgrade:      onePassUpgrade,
		AgentHandoff:        agentHandoff,
		AgentHandoffTimeout: agentHandoffTimeout,
		OSUpgrade:           osUpgrade,
		Preflight:           preflightRunner,
		NodesAsked:          osReconciler.ProbeImage != "",
		Attempts:            attempts,
		Pipeline: upgrade.NewPipeline(
			priorityHelmReconciler,
			osReconciler,
			kubernetesReconciler,
			standardHelmReconciler,
		),
		RawManifests: make(map[string][]byte),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "Failed to create controller", "controller", "Release")
		os.Exit(1)
	}
	// nolint:goconst
	if os.Getenv("ENABLE_WEBHOOKS") != "false" {
		if err := webhookv1alpha1.SetupWebhookWithManager(mgr, nil); err != nil {
			setupLog.Error(err, "Failed to create webhook", "webhook", "Release")
			os.Exit(1)
		}
	}
	// +kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "Failed to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("Starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "Failed to run manager")
		os.Exit(1)
	}
}

// newSpreader returns the Spreader of the OS and Kubernetes phases from ELEMENTAL_SPREAD_DEPLOYMENTS and
// ELEMENTAL_SPREAD_WAIT, or nil when it is switched off. Pods are listed without a cache: the role of the Lifecycle
// Manager lets it list pods, not watch them.
func newSpreader(c client.Client, podReader client.Reader) *reconcilers.Spreader {
	deployments, err := reconcilers.ParseSpreadDeployments(os.Getenv("ELEMENTAL_SPREAD_DEPLOYMENTS"))
	if err != nil {
		setupLog.Error(err, "ELEMENTAL_SPREAD_DEPLOYMENTS is ignored")
		deployments = reconcilers.DefaultSpreadDeployments
	}
	wait, err := reconcilers.ParseSpreadWait(os.Getenv("ELEMENTAL_SPREAD_WAIT"))
	if err != nil {
		setupLog.Error(err, "ELEMENTAL_SPREAD_WAIT is ignored")
		wait = reconcilers.DefaultSpreadWait
	}
	if strings.TrimSpace(os.Getenv("ELEMENTAL_SPREAD_DEPLOYMENTS")) == "none" {
		setupLog.Info("Replicas are not spread over the nodes during upgrades")
		return nil
	}
	setupLog.Info("Replicas are kept from all running on the node that is upgraded",
		"deployments", deployments, "label", reconcilers.SpreadLabel, "wait", wait.String())
	return &reconcilers.Spreader{Client: c, PodReader: podReader, Deployments: deployments, Wait: wait}
}
