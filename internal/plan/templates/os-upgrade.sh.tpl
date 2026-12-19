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

{{ if .OnePass }}# A failure before the reboot leaves the node on its operating system and on its Kubernetes version, and
# leaves nothing staged: the next attempt of the job starts with its prepare step again.
if ! {{ if .FetchRemote }}USE_LOCAL_IMAGES=false {{ end }}upgrader "$INCOMING"; then
    echo "ERROR: the OS upgrade failed. The Kubernetes binary of the node is not touched and the node is not rebooted."
    discard_staged_kubernetes "The next attempt stages it again."
    exit 1
fi

if ! install_staged_kubernetes; then
    discard_staged_kubernetes "The next attempt stages it again."
    exit 1
fi

reboot_node
{{ else }}if ! {{ if .FetchRemote }}USE_LOCAL_IMAGES=false {{ end }}upgrader "$INCOMING"; then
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
