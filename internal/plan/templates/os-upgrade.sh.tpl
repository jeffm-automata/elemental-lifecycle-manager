set -e

HOST="${HOST:-/host}"
DEPLOYMENT="${DEPLOYMENT:-$HOST/etc/elemental/deployment.yaml}"
RELEASE_MARKER="${RELEASE_MARKER:-$HOST/etc/elemental/release.yaml}"
OS_IMAGE="{{ .OSImage }}"
OS_IMAGE_REPO="{{ .OSImageRepo }}"
OS_VERSION="{{ .OSImageVersion }}"
INCOMING="$OS_IMAGE_REPO:$OS_VERSION"
CURRENT=$(grep -F "uri: oci://$OS_IMAGE_REPO" "$DEPLOYMENT" 2>/dev/null || true)
SOURCE=$(grep -F "uri: " "$DEPLOYMENT" 2>/dev/null || true)

# Trial boot (plan environment ELEMENTAL_OS_TRIAL): the tool boots the new snapshot once and keeps it only when the
# node is healthy again (its kubelet answers and the API server reports it Ready); otherwise its boot assessment
# reboots the node into the snapshot it ran before, without help. The settings come from the plan; a tool that cannot
# boot on trial upgrades as before.
TRIAL="${ELEMENTAL_OS_TRIAL:-false}"
TRIAL_TIMEOUT="${ELEMENTAL_OS_TRIAL_TIMEOUT:-900}"
TRIAL_STABLE="${ELEMENTAL_OS_TRIAL_STABLE:-60}"
TRIAL_STATE="${TRIAL_STATE:-$HOST/var/lib/elemental/boot-assessment/state.json}"
TRIAL_DIR="${TRIAL_DIR:-/var/lib/elemental/lcm-trial}"
TRIAL_RECORD="${TRIAL_RECORD:-$HOST$TRIAL_DIR/target}"
TRIAL_POLL="${TRIAL_POLL:-10}"
TRIAL_CMDLINE="${TRIAL_CMDLINE:-/proc/cmdline}"
TOOL="${TOOL:-elemental3ctl}"
TERMINATION_LOG="${TERMINATION_LOG:-/dev/termination-log}"
NODE_NAME="${SYSTEM_UPGRADE_NODE_NAME:-}"
TRIAL_RETRIED="${TRIAL_RETRIED:-$HOST$TRIAL_DIR/retried}"
KUBELET_KUBECONFIG="${KUBELET_KUBECONFIG:-/var/lib/rancher/rke2/agent/kubelet.kubeconfig}"

# trial_field <name>: a string or number field of the boot assessment state, empty when there is none.
trial_field() {
    sed -n 's/^[[:space:]]*"'"$1"'":[[:space:]]*"\{0,1\}\([^",]*\)"\{0,1\},\{0,1\}[[:space:]]*$/\1/p' "$TRIAL_STATE" 2>/dev/null | head -n 1
}

# trial_cause: why the boot assessment gave the trial up.
trial_cause() {
    sed -n 's/^[[:space:]]*"\(cause\|failure\)":[[:space:]]*"\(.*\)",\{0,1\}[[:space:]]*$/\2/p' "$TRIAL_STATE" 2>/dev/null | head -n 1
}

# booted_snapshot: the snapshot the node runs, from the root subvolume on the kernel command line.
booted_snapshot() {
    sed -n 's/.*@\/\.snapshots\/\([0-9][0-9]*\)\/snapshot.*/\1/p' "$TRIAL_CMDLINE" 2>/dev/null | head -n 1
}

# wait_trial_confirmed: on a node that runs the target OS image on trial, wait until its boot assessment has
# confirmed it, so that the next node is not taken out before this one is known to be healthy.
wait_trial_confirmed() {
    [ "$TRIAL" = true ] || return 0
    waited=0
    while [ "$(trial_field state)" = trial ] && [ "$(trial_field trialSnapshot)" = "$(booted_snapshot)" ]; do
        if [ "$waited" -eq 0 ]; then
            echo "The node runs OS image $OS_VERSION on trial (snapshot $(trial_field trialSnapshot)). Waiting until its boot assessment confirms it."
        fi
        if [ "$waited" -ge $((TRIAL_TIMEOUT + 300)) ]; then
            echo "ERROR: the trial boot of OS image $OS_VERSION is not confirmed after $waited seconds."
            return 1
        fi
        sleep "$TRIAL_POLL"
        waited=$((waited + TRIAL_POLL))
    done
    if [ "$waited" -gt 0 ]; then
        echo "The trial boot of OS image $OS_VERSION has ended: $(trial_field state)."
    fi
    return 0
}

# trial_retry_request: the retry request that the Lifecycle Manager wrote into the annotation {{ .TrialRetryAnnotation }}
# of this node when somebody asked for the upgrade of a fallen-back node to be tried again. It is read with the node's
# own credentials in the host's mount namespace (a node may read its own Node object). Empty when there is none or it
# cannot be read: the node is then not upgraded again.
trial_retry_request() {
    printf '%s' "$NODE_NAME" | grep -qx '[a-z0-9][a-z0-9.-]*' || return 0
    nsenter --target 1 --mount -- /var/lib/rancher/rke2/bin/kubectl --kubeconfig "$KUBELET_KUBECONFIG" --request-timeout=20s \
        get node "$NODE_NAME" -o "jsonpath={.metadata.annotations.{{ .TrialRetryJSONPath }}}" 2>/dev/null || true
}

# check_trial_fallback: a node that was upgraded to the target OS image with a trial boot and runs the snapshot it
# ran before has fallen back. It is not upgraded again: the step says so and ends with its own exit code, which the
# Lifecycle Manager reports with the node and the phase, and the upgrade stops there.
#
# The one exception is a retry on request: a finished fallback (state rolled-back) whose node carries a retry request
# that this node has not taken yet is upgraded once more, with a new trial boot. The request taken is kept on the node,
# so the same request does not start a second retry after a second fallback.
check_trial_fallback() {
    [ -f "$TRIAL_RECORD" ] || return 0
    RECORDED_IMAGE=""
    RECORDED_SNAPSHOT=""
    read -r RECORDED_IMAGE RECORDED_SNAPSHOT < "$TRIAL_RECORD" || true
    [ "$RECORDED_IMAGE" = "$INCOMING" ] && [ -n "$RECORDED_SNAPSHOT" ] || return 0
    [ "$(trial_field trialSnapshot)" = "$RECORDED_SNAPSHOT" ] || return 0
    case "$(trial_field state)" in
        rolled-back) ;;
        trial) [ -n "$(booted_snapshot)" ] && [ "$(booted_snapshot)" != "$RECORDED_SNAPSHOT" ] || return 0 ;;
        *) return 0 ;;
    esac
    if [ "$(trial_field state)" = rolled-back ]; then
        RETRY="$(trial_retry_request)"
        if [ -n "$RETRY" ] && [ "$RETRY" != "$(cat "$TRIAL_RETRIED" 2>/dev/null)" ]; then
            printf '%s' "$RETRY" > "$TRIAL_RETRIED" && rm -f "$TRIAL_RECORD" || return 1
            echo "The node fell back from the trial boot of OS image $INCOMING (snapshot $RECORDED_SNAPSHOT) before. The upgrade is tried again on request ($RETRY), with a new trial boot."
            return 0
        fi
    fi
    CAUSE="$(trial_cause)"
    MESSAGE="$TRIAL_FALLBACK_PREFIX node ${NODE_NAME:-$(cat "$HOST/etc/hostname" 2>/dev/null)} fell back from the trial boot of OS image $INCOMING (snapshot $RECORDED_SNAPSHOT) to snapshot $(booted_snapshot) in phase OS: ${CAUSE:-the boot assessment recorded no cause}. The node runs its previous operating system and is not upgraded again; the upgrade stops here."
    echo "ERROR: $MESSAGE"
    printf '%s' "$MESSAGE" > "$TERMINATION_LOG" 2>/dev/null || true
    exit {{ .TrialFallbackExitCode }}
}
TRIAL_FALLBACK_PREFIX="{{ .TrialFallbackPrefix }}"

# trial_health: the health check of the trial boot, run by the boot assessment on the node (/bin/sh -c): Kubernetes
# runs, the kubelet answers, and the API server reports the node Ready, read with the node's own credentials.
trial_health() {
    if [ -n "${ELEMENTAL_OS_TRIAL_HEALTH:-}" ]; then
        printf '%s' "$ELEMENTAL_OS_TRIAL_HEALTH"
        return 0
    fi
    printf '%s' "{ systemctl is-active --quiet rke2-server.service || systemctl is-active --quiet rke2-agent.service; } && curl -sf -m 5 http://127.0.0.1:10248/healthz >/dev/null && /var/lib/rancher/rke2/bin/kubectl --kubeconfig /var/lib/rancher/rke2/agent/kubelet.kubeconfig --request-timeout=20s get node $NODE_NAME -o jsonpath='{.status.conditions[?(@.type==\"Ready\")].status}' | grep -qx True"
}

# trial_upgrade: the OS upgrade with a trial boot. The tool of the OS image runs in the host's mount namespace, as it
# would on the host: the trial needs the host's EFI partition, the /etc of the running snapshot (the unit that
# assesses the boot, also on the fallback) and systemd, which the 'upgrader' of the OS image does not give it.
trial_upgrade() {
    TOOL_PATH="$(command -v "$TOOL")" || return 1
    mkdir -p "$HOST$TRIAL_DIR" "$HOST/run/elemental" || return 1
    cp -f "$TOOL_PATH" "$HOST$TRIAL_DIR/elemental3ctl.new" && mv -f "$HOST$TRIAL_DIR/elemental3ctl.new" "$HOST$TRIAL_DIR/elemental3ctl" || return 1
    rm -f "$TRIAL_RECORD"
    set -- --debug upgrade --os-image "$INCOMING" --trial --trial-timeout "$TRIAL_TIMEOUT" --trial-stable "$TRIAL_STABLE" --trial-health-command "$(trial_health)"
{{ if not .FetchRemote }}    set -- "$@" --local
{{ end }}    if [ -n "${ELEMENTAL_UPGRADE_RELEASE_MANIFEST:-}" ] && "$TOOL" upgrade --help 2>/dev/null | grep -q -- '--release-manifest'; then
        set -- "$@" --release-manifest "$ELEMENTAL_UPGRADE_RELEASE_MANIFEST"
    fi
    echo "Upgrading to OS image $INCOMING with a trial boot (timeout $TRIAL_TIMEOUT s, healthy for $TRIAL_STABLE s)."
    if ! CONTAINERD_SOCK=/run/k3s/containerd/containerd.sock nsenter --target 1 --mount --uts --ipc --net -- \
        flock -w 600 /run/elemental/upgrade.lock "$TRIAL_DIR/elemental3ctl" "$@"; then
        return 1
    fi
    TRIAL_SNAPSHOT="$(trial_field trialSnapshot)"
    if [ "$(trial_field state)" != armed ] || [ -z "$TRIAL_SNAPSHOT" ]; then
        echo "ERROR: the upgrade ended, but no trial boot is armed (state '$(trial_field state)'). The node is not rebooted."
        return 1
    fi
    printf '%s %s\n' "$INCOMING" "$TRIAL_SNAPSHOT" > "$TRIAL_RECORD.new" && mv -f "$TRIAL_RECORD.new" "$TRIAL_RECORD" && sync || return 1
    echo "Snapshot $TRIAL_SNAPSHOT is booted once on trial; snapshot $(trial_field fallbackSnapshot) boots again if it does not become healthy."
}

# os_upgrade: the OS upgrade, with a trial boot when the plan asks for one and the tool of the OS image can.
os_upgrade() {
    if [ "$TRIAL" = true ]; then
        if ! printf '%s' "$NODE_NAME" | grep -qx '[a-z0-9][a-z0-9.-]*'; then
            echo "The node name '$NODE_NAME' cannot be put in the health check of a trial boot: upgrading without a trial boot."
        elif "$TOOL" upgrade --help 2>/dev/null | grep -q -- '--trial-health-command'; then
            trial_upgrade
            return $?
        else
            echo "The tool of OS image $OS_VERSION cannot boot a snapshot on trial: upgrading without a trial boot."
        fi
    fi
    {{ if .FetchRemote }}USE_LOCAL_IMAGES=false {{ end }}upgrader "$INCOMING"
}
{{ if .OnePass }}
# One pass per node: the prepare step of this job may have put the binary of the target Kubernetes
# version next to the running one. It is recorded in a marker that does not survive a reboot.
KUBERNETES_MARKER="${KUBERNETES_MARKER:-$HOST/run/elemental-onepass}"

# Removes what the prepare step has staged. A node that is not rebooted keeps its Kubernetes version.
discard_staged_kubernetes() {
    [ -e "$KUBERNETES_MARKER" ] || return 0
    STAGED_BIN=""
    STAGED_VERSION=""
    read -r STAGED_BIN STAGED_SIZE STAGED_VERSION < "$KUBERNETES_MARKER" || true
    if [ -n "$STAGED_BIN" ]; then
        rm -f "$HOST$STAGED_BIN.elemental-staged"
    fi
    rm -f "$KUBERNETES_MARKER"
    echo "Kubernetes $STAGED_VERSION was staged, but the node is not rebooted. $1"
}

# Puts the staged binary in place of the running one, so that the reboot into the new operating
# system starts the target Kubernetes version. The running process keeps the old binary until then.
install_staged_kubernetes() {
    if [ ! -s "$KUBERNETES_MARKER" ]; then
        echo "No Kubernetes binary is staged. The node keeps its Kubernetes version."
        return 0
    fi

    STAGED_BIN=""
    STAGED_SIZE=""
    STAGED_VERSION=""
    read -r STAGED_BIN STAGED_SIZE STAGED_VERSION < "$KUBERNETES_MARKER" || true
    TARGET_BIN="$HOST$STAGED_BIN"
    STAGED="$TARGET_BIN.elemental-staged"
    if [ -z "$STAGED_BIN" ] || [ ! -f "$STAGED" ] || [ ! -f "$TARGET_BIN" ]; then
        echo "ERROR: the staged Kubernetes binary for '$STAGED_BIN' is missing. The node is not rebooted."
        return 1
    fi

    if [ "$(wc -c < "$STAGED" | tr -d ' ')" != "$STAGED_SIZE" ]; then
        echo "ERROR: the staged Kubernetes binary $STAGED_BIN.elemental-staged is not the one that was staged. The node is not rebooted."
        return 1
    fi

    # A step that fails here leaves the binary in use as it is: the job fails and its next attempt starts over.
    UNITS="$(dirname "$TARGET_BIN")/../lib/systemd/system"
    if [ -d "$UNITS" ]; then
        for component in server agent; do
            if ! grep -sq '^HOME=' "$UNITS/rke2-$component.env"; then
                if ! printf '\nHOME=/root\n' >> "$UNITS/rke2-$component.env"; then
                    echo "ERROR: $UNITS/rke2-$component.env could not be written. The node is not rebooted."
                    return 1
                fi
            fi
        done
    fi

    # The staged binary takes the SELinux label of the binary it replaces, as that binary is labelled now: the OS upgrade
    # that has just ended may have relabelled the Kubernetes directory, and it labels the staged file by its own name, as
    # an ordinary program. Without this the node would start rke2 outside the domain that the policy has for it.
    if [ -e "$HOST/sys/fs/selinux/enforce" ]; then
        if ! chcon --reference="$TARGET_BIN" "$STAGED"; then
            echo "ERROR: the staged Kubernetes binary could not be given the SELinux label of $STAGED_BIN. The node is not rebooted."
            return 1
        fi
    fi

    # The binary that is replaced stays on the node: the operating system snapshots do not contain it.
    if ! ln -f "$TARGET_BIN" "$TARGET_BIN.elemental-previous"; then
        echo "ERROR: the Kubernetes binary $STAGED_BIN could not be kept as $STAGED_BIN.elemental-previous. The node is not rebooted."
        return 1
    fi
    if ! mv -f "$STAGED" "$TARGET_BIN"; then
        echo "ERROR: the staged Kubernetes binary could not be moved to $STAGED_BIN. The node is not rebooted."
        return 1
    fi

    rm -f "$KUBERNETES_MARKER"
    sync
    echo "Kubernetes $STAGED_VERSION is installed at $STAGED_BIN. It starts with the reboot into the new operating system."
}

{{ end }}
# The node is rebooted by a transient systemd unit on the host that first ends Kubernetes in order, while the network is
# still up: the API server of a control plane node then leaves the endpoints of the kubernetes Service at once, instead
# of staying in them while the node goes down. This holds for both kinds of OS plan: the one that upgrades the OS only
# (a release with the same Kubernetes version) and the one-pass plan. The unit runs outside the pod of this step and
# ends this step with the other containers. When the script cannot be written or the unit cannot be started, the node
# is rebooted directly.
REBOOT_SCRIPT="${REBOOT_SCRIPT:-/run/elemental-upgrade-reboot.sh}"
REBOOT_UNIT="${REBOOT_UNIT:-elemental-upgrade-reboot}"
reboot_node() {
    if cat > "$HOST$REBOOT_SCRIPT" <<'ELEMENTAL_STOP_AND_REBOOT'
{{ .StopAndRebootScript }}ELEMENTAL_STOP_AND_REBOOT
    then
        if chroot /host systemd-run --quiet --no-block --collect --unit="$REBOOT_UNIT" \
            --description="Elemental upgrade: stop Kubernetes and reboot" /bin/sh "$REBOOT_SCRIPT"; then
            echo "The node is rebooted by the systemd unit $REBOOT_UNIT, which stops Kubernetes first."
            return 0
        fi
    fi
    echo "The systemd unit that stops Kubernetes before the reboot could not be started. The node is rebooted directly."
    chroot /host reboot
}

if [ -n "$CURRENT" ]; then
	# Extract the prefix (e.g. "uri: oci://") before the OS_IMAGE_REPO,
	# so that it can be stripped in the next step.
    prefix=${CURRENT%%"$OS_IMAGE_REPO"*}
	CURRENT=${CURRENT#"$prefix"}
    if [ "$CURRENT" = "$INCOMING" ]; then
        echo "Active OS image is already at correct version $OS_VERSION. Upgrade has been performed."
        if ! wait_trial_confirmed; then
{{ if .OnePass }}            discard_staged_kubernetes "It is left to the next attempt."
{{ end }}            exit 1
        fi
{{ if .OnePass }}        discard_staged_kubernetes "It is left to the Kubernetes upgrade phase."
{{ end }}        exit 0
    fi
fi

# On fresh systems, we have a sourceOS specified with raw (e.g. raw://../squashfs.img) data
# instead of from an OCI image, so the deployment does not tell which OS image the system runs.
# Images built by 'elemental3 customize' record that in a release marker, which names the
# OS image exactly as the release manifest that the image was built from does.
#
# The marker describes the installation only, so it is ignored as soon as the deployment refers
# to an OCI image. Without a marker, or with one that names any other image, we assume that the
# system has to be upgraded.
case "$SOURCE" in
    "" | *"uri: oci://"*) ;;
    *)
        INSTALLED=$(sed -n 's/^osImage:[[:space:]]*\(.*[^[:space:]]\)[[:space:]]*$/\1/p' "$RELEASE_MARKER" 2>/dev/null | head -n 1)
        if [ -n "$INSTALLED" ] && [ "$INSTALLED" = "$OS_IMAGE" ]; then
            echo "System was installed from OS image $OS_IMAGE. No upgrade needed."
{{ if .OnePass }}            discard_staged_kubernetes "It is left to the Kubernetes upgrade phase."
{{ end }}            exit 0
        fi
        ;;
esac

# A node that fell back from the trial boot of this OS image is not upgraded again.
if [ "$TRIAL" = true ]; then
{{ if .OnePass }}    trap 'discard_staged_kubernetes "The node fell back from its trial boot."' EXIT
{{ end }}    if ! check_trial_fallback; then
        echo "ERROR: the retry request could not be recorded on the node. The node is not upgraded."
        exit 1
    fi
{{ if .OnePass }}    trap - EXIT
{{ end }}fi

{{ if .OnePass }}# A failure before the reboot leaves the node on its operating system and on its Kubernetes version, and
# leaves nothing staged: the next attempt of the job starts with its prepare step again.
if ! os_upgrade; then
    echo "ERROR: the OS upgrade failed. The Kubernetes binary of the node is not touched and the node is not rebooted."
    discard_staged_kubernetes "The next attempt stages it again."
    exit 1
fi

if ! install_staged_kubernetes; then
    discard_staged_kubernetes "The next attempt stages it again."
    exit 1
fi

reboot_node
{{ else }}if ! os_upgrade; then
    echo "ERROR: the OS upgrade failed. The node is not rebooted."
    exit 1
fi

reboot_node
{{ end }}
# This step must not report success: the job is done when a later pod finds the node on the target operating
# system, which it can only do once the node is back and ready. A step that ended here before the node went
# down would let the next node be taken out while this one is still restarting.
sleep "${REBOOT_WAIT:-900}" || true
echo "ERROR: the node was asked to reboot but is still up after ${REBOOT_WAIT:-900} seconds."
exit 1
