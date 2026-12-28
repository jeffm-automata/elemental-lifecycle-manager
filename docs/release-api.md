# Release API

The `Release` resource is the single point of entry for environment upgrades. It defines the desired state of an environment and provides upgrade-specific configuration. Elemental Lifecycle Manager (LCM) reconciles the cluster to match the state described by this resource.


## Constraints

When defining a `Release` resource, LCM enforces the following constraints:

* Only one `Release` resource can exist on a cluster.
* Updates of an existing `Release` resource are only allowed when **no** upgrade is currently in progress.
* Downgrades of an existing `Release` resource `spec.version` field are not allowed.
* An update that keeps the version that is applied (`spec.version` equals `status.version`) may change `spec.componentConfiguration` and nothing else. Every other change must come with an increment of the version.

## Spec

```yaml
# Release resource example
apiVersion: lifecycle.suse.com/v1alpha1
kind: Release
metadata:
  name: release-example
spec:
  version: "1.0.0"
  registry: "registry.example.org/project/release-manifest"
  disableDrain: true
  workerConcurrency: 2
  upgradeStrategy: InPlace
  componentConfiguration:
    helm:
    - chart: example
      values:
        replicaCount: 1
        resources:
          requests:
            cpu: 250m
            memory: 250Mi
      valuesFrom:
        secretRef:
          name: example-values-secret
          keys:
          - "values-example-chart"
```

| Field               | Description                                                              | Required |
|---------------------|--------------------------------------------------------------------------|:--------:|
| `spec.version`      | Target version of the release. Use semantic versioning, when possible.  | `true`   |
| `spec.registry`     | OCI registry from which LCM will fetch the release metadata. Metadata must be defined in the form of a [release manifest](https://github.com/SUSE/elemental/blob/main/docs/release-manifest.md).   | `true`   |
| `spec.disableDrain` | Disables node drains during upgrade phases. Defaults to `false`.        | `false`  |
| `spec.drainEveryNode` | Drains also the node of a role that has only one node (the only control plane node, the only worker), which is otherwise cordoned and not drained. Can not be combined with `spec.disableDrain`. Defaults to `false`. See [Drain](#drain). | `false`  |
| `spec.workerConcurrency` | Maximum number of worker nodes upgraded at the same time during the operating system and Kubernetes upgrade phases. Must be `1` or greater. Defaults to `1`. See [Worker Concurrency](#worker-concurrency). | `false`  |
| `spec.kubernetesNodeTimeout` | How long the Kubernetes phase waits for one node (e.g. `20m`) before it fails with that node. `0s` or unset: no limit, the phase waits as long as it takes (the default). Otherwise between `1m` and `24h`. See [Kubernetes Node Timeout](#kubernetes-node-timeout). | `false`  |
| `spec.upgradeStrategy` | How the nodes reach the operating system and Kubernetes versions of the release: `InPlace` or `Replace`. Defaults to `InPlace`. See [Upgrade Strategy](#upgrade-strategy). | `false`  |
| `spec.componentConfiguration.helm` | Provide configurations to Helm chart components specified in the release. | `false` |

### Worker Concurrency

By default LCM upgrades the nodes of a cluster one at a time. `spec.workerConcurrency` raises the number of **worker** nodes that are upgraded at the same time. Control plane nodes are always upgraded one at a time, and worker nodes are only upgraded after all control plane nodes.

When setting this field, consider the following:

* All worker nodes that are upgraded at the same time are cordoned and, unless draining is disabled, drained together. The remaining nodes must have the capacity to run the evicted workloads, and `PodDisruptionBudgets` must allow the evictions. A drain that cannot complete blocks the upgrade of that node.
* The value is applied when LCM creates the [SUC Plans](https://github.com/rancher/system-upgrade-controller/tree/master#api-documentation) for an operating system or Kubernetes version. Plans that already exist for the same version are not changed.
* A step of several nodes does not take every node that runs the ready replicas of a Deployment (two or more replicas, at least two ready, all on nodes the plan may take together). Before such a step the Lifecycle Manager evicts the newest of those replicas, through the eviction API, when a node outside the step can run it, and does not create the plan while the replacement starts (at most the spread wait, `spread.wait`, default 3 minutes; one move per Deployment). When the replica cannot be moved, when its replacement is ready on a node of the step again (the scheduler chose that node, and would again), or when the wait is over, it holds one of those nodes back from the plan (label `plan.upgrade.cattle.io/<plan>=disabled`, annotation `lifecycle.suse.com/spread-step-hold`): the plan takes its other nodes first, at its full concurrency, and the node is let go as soon as letting it go puts no Deployment at risk. This looks at every Deployment of the cluster, not only those of `spread.deployments`, and is off with `spread.deployments: none`. It never stops the plan: when only held nodes are left and none is being upgraded, one is let go, and the status of the phase names what was held and why. In lab run L61 (3 + 2 nodes, `workerConcurrency: 2`) both replicas of cluster DNS ran on the two workers, which were drained together, and cluster DNS had no ready replica for 32 s. In lab run L64 (1 + 3 nodes, `workerConcurrency: 2`: every worker in the step) the replacements of cluster DNS and of the probes came back to another worker each time, and the guard, which then moved up to three times, made three rounds of evictions before it held a node back.
* The nodes of a step of several nodes are cordoned together before the first of them is drained. The system-upgrade-controller starts one job per node, and each job cordons its own node when its pod gets there, seconds after the other (2 s in lab run L62); a pod evicted from the first node could be placed on the second in between, missed by the second node's drain, and stopped by its reboot without an eviction. For a plan that drains and takes more than one node at a time, the Lifecycle Manager therefore cordons the nodes of the coming step itself, in one pass, before the plan is created or takes them, and before the step guard above moves a replica out (annotation `lifecycle.suse.com/step-cordon: <plan>`, with the time in `lifecycle.suse.com/step-cordon-time`). The step is known in advance when the nodes the plan has still to take, with those it upgrades now, are no more than its concurrency (the worker plan of a 3 + 2 cluster with `workerConcurrency: 2`, and the last step of every plan); when more are left, the controller picks them in an order known only once it has, and they are cordoned as soon as the plan names them in `status.applying`, which is not certainly before the first drain. The job that upgrades a node makes it schedulable when it completes, and the mark is then removed. A node that the step does not take after all (held back by the step guard, the move of the system-upgrade-controller or a fallback, or not taken within 10 minutes) is made schedulable again and marked `<plan>/released`; nodes cordoned for a plan that no longer exists are made schedulable again with the next reconcile of the Release. A node that was cordoned before is left as it is. A plan that takes one node at a time, or does not drain, is not changed. Controller setting `stepCordon.enabled` (environment variable `ELEMENTAL_CORDON_STEP`, default `true`).

### Drain

By default a node is cordoned and drained before its upgrade job runs, as long as its role (control plane, worker) has more than one node. The only node of a role is cordoned and not drained, because its workloads may have nowhere else to run; its pods are stopped by the reboot. `spec.drainEveryNode: true` drains such a node as well, so that every pod a drain moves is evicted before its node reboots; the other nodes must then have room for those pods. `spec.disableDrain: true` drains no node.

A node that is cordoned and not drained still has the pods of Rancher's cluster agent (label `app=cattle-cluster-agent`) evicted before its reboot, so that the replacement runs on another node by then (controller setting `agentHandoff`, environment variables `ELEMENTAL_AGENT_HANDOFF` and `ELEMENTAL_AGENT_HANDOFF_TIMEOUT`; `none` switches it off). On a cluster without those pods nothing is evicted.

The drain of the system-upgrade-controller never evicts the controller's own pod (it leaves pods with the label `upgrade.cattle.io/controller` out of every drain), so the reboot of the node it runs on used to stop it without an eviction. During the operating system phase the Lifecycle Manager therefore upgrades that node last: it labels the node `plan.upgrade.cattle.io/<plan>=disabled` before the plan is created (annotation `lifecycle.suse.com/upgrade-controller-hold`), and once every other node of the plan is upgraded it cordons the node, evicts the controller's pod through the eviction API and lets the plan take the node only when the controller is ready on another node. "Every other node" counts over the plan's full node selector, also while the first control plane plan is still limited to the nodes that pulled the operating system image in advance, so the controller is only moved onto a node the plan has upgraded or does not take (a worker, for the control plane plan; the worker plan then moves it again before that node's turn). If the only nodes that could take it are nodes the plan has still to upgrade (kept away by a fallback), the node waits, held, and the status says so. The plan records the outcome per node in the annotation `lifecycle.suse.com/upgrade-controller-move` (a JSON list). When the controller comes to run on another node that the plan has still to take, that node is held and the controller moved off it in the same way; a node decided once is not held a second time. When no other node can run the controller (a single node, or a node selector, required node affinity or tolerations that exclude the others), nothing is held or evicted and the status of the phase says so; a move that does not end within 5 minutes lets the node go and says so as well. Controller setting `upgradeController.move` (environment variable `ELEMENTAL_MOVE_UPGRADE_CONTROLLER`, default `true`).

The step guard and the controller move hold a node with the same label. When both hold the same node (the controller runs on a node the guard holds back), the first to let go leaves the label in place and only drops its own annotation; the label goes when neither annotation names the plan any more. The controller move also holds the controller's node when the guard holds it already, so that the guard letting it go never leaves it without a hold. In lab run L64 (1 + 3 nodes, `workerConcurrency: 2`) the guard let go of the worker the controller ran on while the controller move still held it, the plan took that node with the controller on it, and the reboot stopped the controller without an eviction.

### Kubernetes Node Timeout

The Kubernetes phase waits for nodes: for every node to be ready, schedulable and on the Kubernetes version of the release once its upgrade (or, when the nodes run the version already, the operating system phase) is done, and for a node that the upgrade job of a plan is applied on while that node is not ready. Without a limit it waits for as long as that takes: in lab runs L68 and L69 RKE2 was stopped on a worker, and the phase reported "waiting" for 15 min 35 s and 10 min until the service was started again, with nothing for the user to do.

`spec.kubernetesNodeTimeout` limits the wait per node. The Lifecycle Manager records on each node that the phase waits for since when it does (annotation `lifecycle.suse.com/kubernetes-waiting-since`, removed once the phase no longer waits for the node; the time counts on through a restart or a change of leader). Once a node has kept the phase waiting for the limit, `KubernetesUpgraded` and `Applied` are `Failed`, with a message that names the node, why it is waited for, since when, and what to do. While the phase has failed nothing else is upgraded: no further plan is reconciled and the chart phase does not start; the node is left as it is (not cordoned, drained or restarted). Then:

* when the node comes back by itself (or is repaired, or is removed from the cluster), the phase goes on at its next reconcile (within 30 s) without a request, and the failure is cleared: what it reported is no longer true, and the limit stopped nothing that would have to be started again;
* a new value of the annotation `lifecycle.suse.com/retry-requested` on the Release (the same request that retries a given-up plan or a node that fell back from its trial boot) gives every node that the phase waits for the full limit again;
* as with every failed upgrade the Release can be edited, e.g. to raise the limit or set it to `0s`.

The limit does not apply with `upgradeStrategy: Replace`, where whoever replaces the nodes owns the time that takes.


`spec.upgradeStrategy` selects how the nodes of the cluster reach the operating system and Kubernetes versions of the release:

* `InPlace` (default, also when the field is not set): LCM upgrades every node in place through [SUC Plans](https://github.com/rancher/system-upgrade-controller/tree/master#api-documentation).
* `Replace`: the nodes are replaced by an external actor, e.g. a Cluster API rollout to a node image of the target release. LCM upgrades no node in place: it creates no operating system or Kubernetes Plans and deletes the ones that it created for this `Release` earlier, of any version. The operating system phase is reported as `Skipped`, and the Kubernetes phase stays `InProgress` until every node is a machine of the release: its kubelet reports the Kubernetes version of the release, and the node itself says (node probe: the release marker `/etc/elemental/release.yaml` of the node image it was created from, or the image it was deployed from) that it runs the operating system image of the release. The kubelet alone would not do: a release that changes only the operating system image keeps the Kubernetes version, and every old node would count as replaced before the first new machine exists. A node that has not answered yet does not count; an answer is kept with the UID of the node, so a later machine of the same host name is asked again. The progress of the release (`status.progress`) counts nodes the same way. Without the node probe (the Lifecycle Manager runs without `LCM_IMAGE`) the kubelet version is all that is compared. The LCM and Helm chart phases run as usual.

> WARNING: Choose the strategy before triggering an upgrade. Switching the strategy while an in-place upgrade is running deletes Plans whose jobs may be in flight and can leave a node cordoned.

### Component Configurations

Component configuration is applied with a release version upgrade, and it can be changed afterwards **without a new version**: edit `spec.componentConfiguration` of a `Release` whose version is applied and leave `spec.version` as it is. See [Changing the configuration of a component without an upgrade](workflow.md#changing-the-configuration-of-a-component-without-an-upgrade).

#### Helm

> NOTE: The `[*]` prefix refers to an entry in the `spec.componentConfiguration.helm` configuration list.

| Field                           | Description                                                              | Required |
|---------------------------------|--------------------------------------------------------------------------|:--------:|
| `[*].chart`                     | Reference to the chart in the release that will be configured.           | `true`   |
| `[*].priorityUpgrade`           | Overrides the upgrade priority of the referenced chart.                  | `false`  |
| `[*].values`                    | Custom Helm values configuration provided inline.                        | `false`  |
| `[*].valuesFrom.secretRef`      | Apply Helm values configuration provided from a Kubernetes Secret.       | `false`  |
| `[*].valuesFrom.secretRef.name` | Name of the secret from which to retrieve custom helm chart values. **The secret must be located in the `kube-system` namespace.** | `true` |
| `[*].valuesFrom.secretRef.keys` | Data entries containing the desired values as seen in the Secret.        | `true`   |

> NOTE: `[*].valuesFrom` takes precedence over `[*].values` definitions.

### Private registry

The registry setting of a cluster is its RKE2 `registries.yaml` (mirrors and configs), the file the nodes' container
runtime pulls every image with: the images of the charts, the Kubernetes upgrade image (`rancher/rke2-upgrade`) and
the OS image, which the OS plans run as their container and the tool upgrades from (containerd's copy, `--local`).
The Lifecycle Manager uses the same file for what it fetches itself:

- the release manifest image (`spec.registry:spec.version`), and the facts that the admission webhook and the
  pre-flight checks read (the OS image is checked as reachable through the mirror);
- the charts of the release: the Helm Controller does not read `registries.yaml`, so a chart that a mirror has is
  taken from the mirror (`spec.chart` = its OCI reference there, `spec.plainHTTP` and `spec.insecureSkipTLSVerify` as
  the file says, `spec.dockerRegistrySecret` = a Secret `elemental-registry-<host>` in `kube-system` with the
  mirror's credential; annotation `lifecycle.suse.com/chart-mirror`). A chart that no mirror has comes from its
  repository as before. Layout in the mirror: a chart of an OCI repository keeps its path
  (`oci://registry.suse.com/edge/charts/metallb` -> `<mirror>/edge/charts/metallb`), a chart of an HTTP repository is
  `<mirror>/charts/<repository name>/<chart>`; the tag is the version with `+` written as `_`.
  This holds for every chart the Lifecycle Manager upgrades, also one whose version and values a release does not
  change: such a HelmChart is pointed at the mirror once (its job runs again, at the same version) and then left
  alone; it goes back to its repository when the setting has no mirror any more. The `system-upgrade-controller`
  chart is an exception while Rancher manages the cluster: Rancher installs its own controller, and the Lifecycle
  Manager leaves the release's HelmChart to it (annotation `helmcharts.helm.cattle.io/unmanaged`), source included.
- charts embedded by the node image (`spec.chartContent`, from `elemental3 customize --embed-charts` or `--airgap`):
  the Helm Controller installs that archive whenever it is set. The Lifecycle Manager removes it when it moves the
  chart to a new version or to a mirror, and keeps it when only the values change and no mirror has the chart.

Mirror endpoints are tried in their order, then the registry itself, as containerd does; the `rewrite` rules apply.
An endpoint with a path, and a CA file or client certificate of `configs`, are not used by the Lifecycle Manager.
The chart reads the nodes' file by default (`registries.fromNode`: an init container copies
`/etc/rancher/rke2/registries.yaml` into a memory volume for the Lifecycle Manager's user) or a Secret
(`registries.secretName`, key `registries.yaml`). The file is read again at every use.

## Status

| Field               | Description                                                                             |
|---------------------|-----------------------------------------------------------------------------------------|
| `status.version`    | The last release version to which the environment state was successfully upgraded.      | 
| `spec.conditions`   | Information about the state of the currently running upgrade process.                   | 
| `spec.disableDrain` | The latest resource generation observed by the controller. Meant for internal use only. |
| `status.trialFallbacks` | Nodes that fell back from the trial boot of their new operating system to the snapshot they ran before: node, phase, plan, what the node reported, when. Such a node fails its phase and the upgrade stops there (see "Trial boot of the OS upgrade"). |

### Trial boot of the OS upgrade

Where the tool of the release's OS image can boot a snapshot on trial (`elemental3ctl upgrade --trial`), the OS plans
upgrade a node with it: the new snapshot is booted once and kept only when the node is healthy again (the rke2
service is active, the kubelet answers and the API server reports the node Ready); otherwise the tool's boot
assessment reboots the node into the snapshot it ran before, without help. The upgrade job of a node that runs the
target on trial waits until the trial is confirmed, so the next node is taken only then. The job of a node that fell
back does not upgrade it again: it ends with exit code 3 and a termination message that starts with
`ELEMENTAL-TRIAL-FALLBACK:`; the Lifecycle Manager names the node and the phase in `status.trialFallbacks`, fails the
phase and does not retry the plan. Chart values `osTrial.enabled` (default true), `osTrial.timeout` (900 s),
`osTrial.stable` (60 s), `osTrial.healthCommand`. A tool that cannot boot on trial upgrades as before.

Once a node has fallen back, nothing cordons, drains or upgrades it again for this release: the Lifecycle Manager
records it on the plan (annotation `lifecycle.suse.com/trial-fallbacks`), gives the node the label
`plan.upgrade.cattle.io/<plan>=disabled` (the system-upgrade-controller then skips the node for that plan; the plan's
spec and hash do not change, so the nodes done are not visited again) and removes the node's job with its pods. The
pods that this removal kills (a container ending with exit code 137 or 143, or a pod failing as a whole while it is
removed, after the fallback) are not listed in `status.failedAttempts`: they are the stop, not attempts. The
nodes of the plan that are not upgraded and not being upgraded get the same label (named in the plan's annotation
`lifecycle.suse.com/trial-held-nodes`), so the plan takes no further node; a node being upgraded is left to finish. A node held because the system-upgrade-controller runs on it stays held: the controller is not moved off it until a retry is requested. With
the chart value `osTrial.uncordonFallback` (default true) the node is made schedulable again once no pod of its job runs
on it, once; with false it stays cordoned. A new value of the annotation `lifecycle.suse.com/retry-requested` on the
Release tries the upgrade of the fallen-back nodes again: each gets the value in its annotation
`lifecycle.suse.com/trial-retry`, the labels of the fallen-back and the held nodes are removed, the record is cleared and `status.trialFallbacks` forgets the
node. The node's upgrade step reads that annotation with the node's own credentials and upgrades the node once more,
with a new trial boot; it takes each value once, so a second fallback stops the upgrade again until the next request.
The Lifecycle Manager needs `patch` on nodes and `delete` on jobs for this.

The OS plans also pass the release manifest of the Release to the tool (`ELEMENTAL_UPGRADE_RELEASE_MANIFEST`); a tool
that knows `upgrade --release-manifest` records it in the release marker (`/etc/elemental/release.yaml`) of the new
snapshot, so an upgraded node still tells which release it runs (node probe, pre-flight check `InstalledRelease`).
