# Elemental Lifecycle Manager Upgrade Process

![Workflow diagram](images/lcm-general-upgrade-process.png)

Elemental Lifecycle Manager (LCM) introduces a new `Release` custom resource that describes the desired state of an environment after upgrade.

Once a `Release` resource is deployed or updated, LCM parses it and retrieves the referenced [release manifest](https://github.com/SUSE/elemental/blob/main/docs/release-manifest.md). This manifest defines the desired upgrade state of the environment. LCM stores a copy of said manifest in a local cache, for future reference.

After parsing the desired environment state, LCM begins the upgrade process, which consists of the following upgrade phases:

1. Operating system (SLES)
2. Kubernetes distribution (RKE2)
3. Additional components (Helm charts)

For each upgrade phase, LCM orchestrates the workflow and delegates execution to either the [System Upgrade Controller](https://github.com/rancher/system-upgrade-controller/tree/master) or the [Helm Controller](https://github.com/k3s-io/helm-controller). This allows LCM to reuse proven Kubernetes controllers while providing a standardized single entry point for the full environment upgrade process.

Below you can find further information on the intricacies of each upgrade phase.

## Operating System Upgrade Phase

![OS upgrade phase](images/lcm-os-upgrade-process.png)

> NOTE: By default, LCM drains nodes during an operating system upgrade when the corresponding node group has more than one instance. To disable node draining entirely, set `spec.disableDrain` to `true` on the [`Release`](release-api.md#spec) resource.

For this phase, LCM proceeds to create [SUC Plans](https://github.com/rancher/system-upgrade-controller/tree/master#api-documentation) for the `control-plane` and `worker` node upgrades. These plans specify the operations that each SUC created workload must perform, as well as the nodes on which they should be applied. 

On a cluster with more than one `control-plane` node, LCM deploys both `SUC Plans` at the **same time**: the operating system of a `worker` node does not depend on that of the `control-plane` nodes, and the Kubernetes API stays available because `control-plane` nodes are upgraded one at a time. One `control-plane` node and one `worker` node (or as many as `spec.workerConcurrency` allows) are then upgraded in parallel.

On a cluster with a single `control-plane` node, LCM deploys the `SUC Plans` in **sequence**, where the `worker` node plan is **only** deployed if the `control-plane` node plan has been marked as completed. The Kubernetes API of such a cluster is unavailable while its `control-plane` node reboots, and a `worker` node could not be drained during that time.

After each plan is deployed, SUC creates the corresponding upgrade workloads for the targeted node group. Each workload handles a single node, and SUC creates the workloads of a plan **sequentially**, ensuring that nodes within the group are upgraded one at a time. For `worker` nodes, the number of nodes upgraded at the same time can be raised by setting `spec.workerConcurrency` on the [`Release`](release-api.md#worker-concurrency) resource. Each created workload uses the [SUSE/elemental](https://github.com/SUSE/elemental/tree/main) tool stack to perform the necessary upgrade steps.

Before a node is cordoned and drained, its workload pulls the operating system image of the desired release in a preparation step. The time it takes to download the image is therefore not part of the time during which the node is unavailable for its regular workloads.

So that the nodes do not each wait for the image when their turn comes, LCM also creates a third `SUC Plan`, `elemental-os-prepull-<version>`, together with the first upgrade plan. It runs on up to five nodes at the same time, neither cordons nor drains a node and does nothing but pull the operating system image. The upgrade plans do not wait for it: a node that has not pulled the image when its turn comes pulls it in its own preparation step.

Each workload has to finish within 45 minutes. This covers everything it does on its node: pulling the operating system image, the drain, which may take up to 15 minutes, the upgrade, the reboot and the confirmation that the node runs the new image.

A workload does not upgrade a node that already runs the operating system image of the desired release. It determines this from the files that the [SUSE/elemental](https://github.com/SUSE/elemental/tree/main) tool stack keeps in `/etc/elemental` on the node:

* A node that was upgraded before records the image it was upgraded to as `sourceOS` in `deployment.yaml`.
* A freshly installed node only records that it was installed from installer media. For such a node the workload reads the release marker `release.yaml`, which `elemental3 customize` adds to the images it builds. The node is left alone only if `osImage` in the marker is exactly the operating system image reference of the release manifest. The marker is ignored once `deployment.yaml` refers to an OCI image.

In any other case, including a missing or unreadable release marker, the node is upgraded.

A successful node operating system upgrade is indicated by the node rebooting and becoming available again. Once this happens, SUC creates the workload for the next node. The operating system upgrade phase is marked as `Completed` only after all `control-plane` and `worker` workloads complete successfully.

### One pass per node (optional)

By default every node is visited twice: once in this phase and once in the Kubernetes upgrade phase, and it is cordoned and drained both times. With the chart value `onePassUpgrade: true` (environment variable `ELEMENTAL_UPGRADE_ONE_PASS=true` of the LCM deployment) a node is brought to the operating system **and** the Kubernetes version of the release in one visit, as long as at least one node does not run that Kubernetes version yet:

* The preparation step of each workload runs from the [rancher/rke2-upgrade](https://github.com/rancher/rke2-upgrade/tree/master) image of the desired Kubernetes version. Before the node is cordoned, it copies the new `rke2` binary next to the one in use (`<path>.elemental-staged`), records that in `/run/elemental-onepass` and asks the node to pull the operating system image. A `worker` node only stages the binary if all `control-plane` nodes report the desired Kubernetes version. Nothing that is in use is changed in this step.
* After the operating system upgrade has succeeded, and right before the reboot, the workload moves the staged binary into place. The binary that was in use is kept as `<path>.elemental-previous`. The node then reboots once and starts the desired Kubernetes version on the new operating system.
* The `worker` plan is **only** deployed after the `control-plane` plan has completed **and every `control-plane` node is ready and schedulable**, whatever the number of `control-plane` nodes: a `worker` node must not run a newer Kubernetes version than the control plane.
* The Kubernetes upgrade phase that follows finds all nodes at the desired Kubernetes version, creates no `SUC Plans` and proceeds with the packaged components validation. The state of the packaged components that it compares against is recorded before the first node is upgraded.

A node that is not rebooted in this phase, because it already runs the operating system image of the release, keeps its Kubernetes version: what was staged for it is removed. The same holds for a `worker` node that found a `control-plane` node on another Kubernetes version, and for a node that has a newer `rke2` than the release. The Kubernetes upgrade phase then creates its `SUC Plans` as described below, but **only for the nodes that do not report the desired Kubernetes version**: the node selector of each plan leaves out the nodes that do (`kubernetes.io/hostname NotIn ...`), so a node that was upgraded in one visit is not cordoned and drained a second time. Without the option the plans select all nodes, as before.

A release that only changes the operating system gets the plans and the order of the default (the option has no effect when all nodes report the Kubernetes version of the release). A release that only changes Kubernetes is upgraded in two rounds, as with the default: the workload of this phase finds the operating system on the target, removes what it staged and does not reboot, and the Kubernetes upgrade phase upgrades the nodes.

#### What happens when something fails

| Where | State of the node | What LCM and SUC do |
|---|---|---|
| The preparation step fails (before the cordon) | untouched and schedulable | the pod is retried by its job |
| The operating system upgrade fails | cordoned, previous operating system, previous Kubernetes version, running; nothing is left staged | the workload ends with an error **without a reboot and without touching the `rke2` binary**; the next pod of the job starts with the preparation step again. When the job fails for good the node stays cordoned, as it does without the option, and the phase reports `Still cordoned: <node>` |
| The staged binary is missing or changed, or it cannot be put in place | as above; the new operating system snapshot exists and is used by the next reboot | as above; the next pod stages again and upgrades the operating system again |
| The pod is lost between the installation of the binary and the reboot | cordoned, previous operating system; the new binary is in place but the running `rke2` is the previous one | the next pod finds the binary in place, stages nothing, upgrades the operating system again and reboots |
| The node does not come back, or `rke2` does not start on it | `NotReady` and cordoned | the job cannot finish and fails at its deadline; the plan is retried as any failed plan. **No other node is touched**: the plan upgrades one node at a time and the `worker` plan does not exist before the `control-plane` plan has completed and all `control-plane` nodes are ready and schedulable. The previous binary is `<path>.elemental-previous` |

The workload never reports success after it has asked for the reboot: the job of a node completes when a later pod finds the node on the operating system of the release, and that pod can only run on a node that is back and ready. SUC therefore makes a node schedulable, and takes the next node, only after the node before it has returned.

LCM keeps no state of its own about an upgrade. A process that starts in the middle of one (after a restart, or because it was moved by a drain) and a `Release` that is created again after it was deleted find the `SUC Plans` and the nodes as they are: existing plans are neither changed nor created again, so SUC runs no job on a node that it has upgraded. While a `Release` is deleted, SUC finishes the plans that exist; no further plan is created.

When a `Release` is changed while it is applied, the plans of the version before may still be at work on a node. With the option, nothing of the new version is started while such a plan has a job that has not ended (`Applied` reports `Waiting for plans of another version to finish on their nodes: ...`); plans of another version that are not at work, a failed plan with no job left running included, are deleted. Without this, a second `control-plane` plan beside the first could take two `control-plane` nodes out at the same time, and deleting a plan that is at work would leave its node cordoned.

The operating system snapshots of a node do not contain the `rke2` binary. A node that falls back to its previous snapshot after the reboot therefore runs the previous operating system with the new Kubernetes version; the next pod of its job upgrades the operating system again.

## Kubernetes Upgrade Phase

![Kubernetes upgrade phase](images/lcm-k8s-upgrade-process.png)

> NOTE: By default, LCM drains nodes during a Kubernetes upgrade when the corresponding node group has more than one instance. To disable node draining entirely, set `spec.disableDrain` to `true` on the [`Release`](release-api.md#spec) resource.

This phase happens in two stages:

1. Kubernetes version upgrade
2. Kubernetes packaged components upgrade validation

If all nodes of the cluster already run the Kubernetes version of the desired release, and no `SUC Plans` for that version exist, LCM does not create any. No upgrade workloads are scheduled and no node is cordoned or drained; once all nodes are ready and schedulable, LCM proceeds directly with the packaged components validation. This is the case when a release changes other components but keeps the Kubernetes version.

Otherwise, for the Kubernetes version upgrade, LCM proceeds to create [SUC Plans](https://github.com/rancher/system-upgrade-controller/tree/master#api-documentation) for the `control-plane` and `worker` node upgrades. These plans specify the operations that each SUC created workload must perform, as well as the nodes on which they should be applied. 

LCM deploys the aforementioned `SUC Plans` in **sequence**, where the `worker` node plan is **only** deployed if the `control-plane` node plan has been marked as completed, signaling that all `control-plane` nodes are successfully upgraded.

After each plan is deployed, SUC creates the corresponding upgrade workloads for the targeted node group. Each workload handles a single node, and SUC creates them **sequentially**, ensuring that nodes within the group are upgraded one at a time. For `worker` nodes, the number of nodes upgraded at the same time can be raised by setting `spec.workerConcurrency` on the [`Release`](release-api.md#worker-concurrency) resource. Each created workload uses the [rancher/rke2-upgrade](https://github.com/rancher/rke2-upgrade/tree/master) tool stack to perform the necessary upgrade steps.

Each workload has to finish within 30 minutes, which includes a drain of up to 15 minutes.

While the node-level upgrades are running, the `Helm Controller` creates workloads that upgrade the Kubernetes packaged components to the versions expected by the desired Kubernetes release. These packaged components are core Kubernetes components shipped with the distribution and required for the cluster to function.

To reliably determine that the Kubernetes upgrade phase has completed successfully, LCM verifies that each of these components has been upgraded and is available. LCM does this by monitoring the workloads created by the `Helm Controller` and marking the phase as `Completed` only when the Kubernetes version has been upgraded on all nodes and all Kubernetes related packaged components are available. This prevents LCM from moving to the next upgrade phase before the Kubernetes upgrade has fully finished.

## Additional Components Upgrade Phase

![Helm upgrade phase](images/lcm-helm-upgrade-process.png)

> NOTE: As of this moment LCM supports upgrading only additional components deployed via Helm charts.

LCM upgrades a Helm chart by locating the corresponding `HelmChart` resource on the cluster and updating its contents. If no `HelmChart` resource exists but a Helm release is present, LCM creates a `HelmChart` resource for that release.

When a `HelmChart` resource is created or updated, the `Helm Controller` creates a workload to apply the requested chart changes. LCM monitors this workload and marks the chart as upgraded **only after** the workload completes successfully.

LCM repeats this process for each Helm chart that is both defined in the release manifest and present on the cluster. Charts from the `core platform` manifest are upgraded **before** charts from the `solution` release manifest. Declared chart dependencies are **always** upgraded first. Charts that are defined in the release manifest but missing from the cluster are skipped. Charts that are already running at the desired version are not upgraded.

This phase is marked as `Completed` only after all Helm charts defined in the release manifest have been successfully upgraded or skipped.

## Changing the configuration of a component without an upgrade

The values of a Helm chart of the release can be changed while the release stays the same: edit `spec.componentConfiguration` of a `Release` whose version is applied (`spec.version` equals `status.version`) and do not change anything else. The validating webhook accepts such an update when no upgrade is in progress; a change of any other field still needs an increment of the version.

LCM then reconciles the Helm charts only:

* The operating system and Kubernetes phases do not run. Their conditions are `True` with the reason `VersionApplied`. No SUC Plan is created, changed or deleted, and no node is cordoned, drained or rebooted.
* A chart is updated only when its values (or the Secret that its values come from) differ from what its `HelmChart` resource holds. Charts whose configuration did not change are not touched, and neither are charts that are not installed.
* The version of a chart never changes. A chart that is installed at another version than the one in the release manifest is left as it is; if the `Release` configures that chart, the phase fails and says so.
* The `HelmChart` resource of a chart that is updated this way gets the failure policy `retry`, unless its policy is `abort` (or the cluster's `Helm Controller` does not know `retry` yet). `reinstall` is replaced as well: the schema of the resource fills it in when nothing is stated, so it can not be told from the default. The default of the `Helm Controller` (`reinstall`) uninstalls a chart whose upgrade has failed; values that a chart does not accept must not take the chart away.
* Applying the same configuration again changes nothing.

Values that a chart does not accept fail the Helm job. The `Helm Controller` retries such a job for a very long time, and the `Release` can not be edited while an upgrade is in progress. For a change of the configuration LCM therefore reports the chart as failed after two failed attempts of its job (a failed pod of the job, or a restart of the job's container after an error: the pods of the `Helm Controller` restart their container in place, and the job itself then counts no failure), with the last error that Helm printed in the job's log: `HelmChartsUpgraded` (or `PriorityHelmChartsUpgraded`, `LCMUpgraded`) and `Applied` become `False` with the reason `Failed`. A chart can also accept its values and render something that the API server refuses. Helm then records a failed revision of the release, and with the failure policy `retry` the job of the `Helm Controller` ends without an error and is started again every minute. LCM reports that case from what Helm recorded: the chart is failed while the latest revision of its release is failed with the values that its `HelmChart` resource states. From that state the `Release` can be edited again: correct the values, or go on to a later release version, which is applied like any other upgrade. LCM keeps looking at the job; if it succeeds after all, the conditions become `True`.

## The first Release of a cluster

A cluster that has never had a `Release` applied has no applied version to compare a target with. Before such an upgrade starts, the checks before the upgrade (`status.preflight`, check `InstalledRelease`) ask the nodes, with the node probe of the operating system phase, which release they were installed from: the release marker `/etc/elemental/release.yaml` of a node that still runs its installation names the release manifest. A target of another line (another manifest repository name) or older than the release a node was installed from is refused there with the reason, before anything is changed; deleting the `Release` gives the upgrade up. A node that does not answer within the probe's time, or that has been upgraded before, is not judged. The admission webhook refuses a downgrade of the Kubernetes version and a skipped Kubernetes minor version already when the `Release` is written.

