# Monitoring and Troubleshooting the Upgrade Process

LCM reports the current state of an in-progress upgrade in the `status.conditions` list of the `Release` resource. Each entry represents a phase that LCM tracks to determine whether the upgrade has completed successfully.

Conditions follow the Kubernetes [condition structure](https://kubernetes.io/docs/concepts/workloads/pods/pod-condition/#structure-of-a-pod-condition) and use the `reason` field to describe their current state:

| Reason       | Meaning |
|--------------|---------|
| `Pending`    | The phase has not started yet. |
| `InProgress` | The phase is currently running. |
| `Skipped`    | The phase is not required for this upgrade. |
| `Failed`     | The phase failed. This causes the overall upgrade to fail. |
| `Succeeded`  | The phase completed successfully. |

The table below summarizes the conditions LCM reports during an upgrade:

| Condition Type       | Description |
|----------------------|-------------|
| `LCMUpgraded`        | Tracks the LCM upgrade phase which upgrades the Helm charts for LCM itself and its CRDs if found in the manifest under upgrade |
| `ManifestResolved`   | Indicates whether LCM retrieved and resolved the [release manifest](https://github.com/SUSE/elemental/blob/main/docs/release-manifest.md) for the requested version. |
| `PriorityHelmChartsUpgraded`   | Tracks the upgrade of Helm charts marked with the [priorityUpgrade](./release-api.md#helm) field. |
| `OSUpgraded`         | Tracks the operating system upgrade phase, including the related System Upgrade Controller Plans for `control-plane` and `worker` nodes. |
| `KubernetesUpgraded` | Tracks the Kubernetes upgrade phase, including related System Upgrade Controller Plans and the availability of packaged Kubernetes components after node upgrades complete. |
| `HelmChartsUpgraded` | Tracks the Helm chart upgrade phase for additional chart components defined in the release manifest. |
| `Applied`            | Summarizes the overall upgrade state. It becomes `True` only after the manifest is resolved and all upgrade phases have either succeeded or been skipped. |

Whenever a condition changes to `Failed`, or fails for a different reason, LCM also emits a `Warning` event with the reason `UpgradeFailed` on the `Release` resource. The event carries the type and the message of the failed condition.

## Troubleshooting Failed Conditions

This section provides troubleshooting steps for each `Release` condition when it reports as `Failed` or stays `InProgress` longer than expected.

### Lifecycle Manager Upgrade

Condition type: `LCMUpgraded`

If this phase fails or stops progressing, inspect the following resources:


| Resource                | Namespace                 | Name        | Description |
|-------------------------|---------------------------|-------------|------------- |
| Helm Chart Pod | `kube-system` | `helm-install-<chart-name>` | Inspect the Pod logs for Helm chart errors. |
| LCM Pod | `elemental-system` | LCM Pod name | Inspect LCM's logs for LCM charts upgrade reconciliation errors. |

### Release Manifest Retrieval

Condition type: `ManifestResolved`

If this phase fails or stops progressing, inspect the following resources:

| Resource                           | Namespace     | Name                     | Description |
|------------------------------------|---------------|--------------------------|-------------|
| Manifest Cache ConfigMap           | LCM namespace | `release-manifest-cache` | Use it to confirm whether the release manifest was retrieved and cached. |
| LCM Pod                            | LCM namespace | LCM Pod name             | Inspect LCM's logs for errors while retrieving, parsing, or caching the release manifest. |

### Priority Helm Chart Upgrade

Condition type: `PriorityHelmChartsUpgraded`

If this phase fails or stops progressing, inspect the following resources:


| Resource                | Namespace                 | Name        | Description |
|-------------------------|---------------------------|-------------|------------- |
| Helm Chart Pod          | `kube-system`             | `helm-install-<chart-name>` | Inspect the Pod logs for Helm chart errors. |
| LCM Pod                 | `elemental-system`        | LCM Pod name | Inspect LCM's logs for any reconciliation errors. |

### Operating System Upgrade

Condition type: `OSUpgraded`

If this phase fails or stops progressing, inspect the following resources:

| Resource                | Namespace                 | Name        | Description |
|-------------------------|---------------------------|-------------|-------------|
| SUC Plan                | `cattle-system`           | The `OSUpgraded` condition message will indicate the exact SUC Plan name | Inspect the Plan status and events for errors. | 
| SUC Plan Job            | `cattle-system`           | `apply-<suc-plan-name>-on-<node-name>` | Inspect the Job status and events for errors. |
| SUC Plan Pod            | `cattle-system`           | `apply-<suc-plan-name>-on-<node-name>` | Inspect the Pod logs for errors from the [SUSE/elemental](https://github.com/SUSE/elemental) tool set. |
| LCM Pod                 | LCM namespace             | LCM Pod name | Inspect LCM's logs for operating system upgrade reconciliation errors. |

### Failed Node Upgrades

Applies to the `OSUpgraded` and `KubernetesUpgraded` conditions.

When the upgrade workload of a node fails, the System Upgrade Controller marks the SUC Plan as failed and does not start another workload for that node. The condition of the phase then reports `Failed`, and its message contains what the SUC Plan reports: the failed Job, the node and the reason, for example `DeadlineExceeded` when the workload did not finish in [time](./workflow.md#operating-system-upgrade-phase). No other node of the same SUC Plan is upgraded in the meantime.

The node of a failed workload was cordoned before its upgrade and **remains cordoned**. The condition message lists these nodes after `Still cordoned:`. LCM does not make them schedulable again, since it cannot tell in which state the failed upgrade has left them. Nodes that have been removed from the cluster since are listed after `No longer part of the cluster:`.

The Job of the failed workload and its Pods are kept for a limited time (15 minutes by default) by the System Upgrade Controller, inspect them before they are removed.

LCM retries a failed SUC Plan up to 3 times:

1. While the failed Job exists, the condition stays `Failed` and its message ends with `Retry <n> of 3 follows once the failed job has been removed`.
2. Once the System Upgrade Controller has removed the failed Job, LCM requests the retry. The condition changes to `InProgress` with a message starting with `Retry <n> of 3 in progress after:`, followed by the failure that is being retried. A node that was upgraded before its workload failed, for example because it took too long to reboot, is recognized as upgraded by the retry and made schedulable again.
3. If the retry fails as well, the condition goes back to `Failed`.

After the third failed retry the message ends with `Giving up after 3 retries` and the upgrade stops until the cause is fixed. The retries are counted in the `lifecycle.suse.com/retries` annotation of the SUC Plan. To have LCM retry a SUC Plan that it gave up on, remove that annotation:

```sh
kubectl annotate plans.upgrade.cattle.io -n cattle-system <suc-plan-name> lifecycle.suse.com/retries-
```

### Kubernetes Upgrade

Condition type: `KubernetesUpgraded`

If this phase fails or stops progressing, inspect the following resources:

| Resource                          | Namespace                 | Name        | Description | 
|-----------------------------------|---------------------------|-------------|-------------|
| SUC Plan                          | `cattle-system`           | The `KubernetesUpgraded` condition message will indicate the exact SUC Plan name | Inspect the Plan status and events for errors. |
| SUC Plan Job                      | `cattle-system`           | `apply-<suc-plan-name>-on-<node-name>` | Inspect the Job status and events for errors. |
| SUC Plan Pod                      | `cattle-system`           | `apply-<suc-plan-name>-on-<node-name>` | Inspect the Pod logs for errors from the [rancher/rke2-upgrade](https://github.com/rancher/rke2-upgrade/tree/master) tool set. |
| Kubernetes Packaged Component Pod | `kube-system`             | `helm-install-rke2-<component>` | Inspect the Pod logs for packaged component errors. |
| LCM Pod                           | LCM namespace             | LCM Pod name | Inspect LCM's logs for Kubernetes upgrade reconciliation errors. |

While the condition waits for nodes to be ready and schedulable on the target version (`waiting for them to be ready and schedulable` or `waiting for node upgrade verification`), its message ends with each node it waits for and why: `not ready`, `cordoned`, or the Kubernetes version the node runs. Look at that node: the phase continues by itself once the node is ready, schedulable and on the version. By default the phase has no time limit. With `spec.kubernetesNodeTimeout` set, the condition becomes `Failed` once one node has kept it waiting for that time (`The Kubernetes phase waited longer than its limit of ... for: <node> (<why>; waited for since <time>)`); nothing else is upgraded then. Repair or remove the node and the phase goes on by itself, or set a new value of the annotation `lifecycle.suse.com/retry-requested` on the Release to wait the limit again, e.g. `kubectl annotate release <name> -n <namespace> --overwrite lifecycle.suse.com/retry-requested=$(date -u +%Y-%m-%dT%H:%M:%SZ)`. See [Kubernetes Node Timeout](release-api.md#kubernetes-node-timeout).

### Additional Helm Charts Upgrade

Condition type: `HelmChartsUpgraded`

If this phase fails or stops progressing, inspect the following resources:

| Resource                      | Namespace                 | Name        | Description | 
|-------------------------------|---------------------------|-------------|-------------|
| Helm Chart Pod                | `kube-system`             | `helm-install-<chart-name>` | Inspect the Pod logs for Helm chart errors. |
| LCM Pod                       | LCM namespace             | LCM Pod name | Inspect LCM's logs for Helm chart upgrade reconciliation errors. |

When the job of a chart has failed, the message of the condition ends with the last error that Helm printed in the log of the job's newest failed Pod, if LCM could read it. The condition fails after two failed attempts of the job, while the job is still retried, after a change of the component configuration alone (the OS and Kubernetes conditions have the reason `VersionApplied`) and in an upgrade to a new release alike: the Release can be edited again once the upgrade has failed, so correct `spec.componentConfiguration`, and the chart is upgraded with the corrected values. Should the job succeed after all, the condition succeeds with it.
