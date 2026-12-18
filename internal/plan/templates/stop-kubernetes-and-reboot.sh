# Ends Kubernetes on this node in order and then reboots it. The upgrade step of an operating system upgrade job
# writes this script to the host and runs it in a transient systemd unit once the new operating system is installed.
#
# A plain reboot stops the rke2 service in a second, but the containers it started keep running until systemd's final
# kill, when the network is already going away. The API server of a control plane node then never says goodbye: its
# address stays in the endpoints of the kubernetes Service until its lease runs out (10 to 36 seconds in the lab), and
# connections that are sent to it in that time hang instead of being refused. Here the API server is stopped on its
# own signal first, while the node is fully up: it removes its address from the endpoints and closes its connections
# itself. etcd follows and hands over its leadership if it has it. Then RKE2's own rke2-killall.sh ends what is left.
#
# The unit runs outside the pod of the upgrade step, so ending the containers does not end it. The step itself is ended
# with the other containers. Whatever fails here, the node is rebooted.

PROC="${PROC:-/proc}"
CONTROLLERS_STOP_WAIT="${CONTROLLERS_STOP_WAIT:-10}"
APISERVER_STOP_WAIT="${APISERVER_STOP_WAIT:-30}"
ETCD_STOP_WAIT="${ETCD_STOP_WAIT:-20}"
KILLALL_TIMEOUT="${KILLALL_TIMEOUT:-120}"
KILLALL_CANDIDATES="${KILLALL_CANDIDATES:-/opt/rke2/bin/rke2-killall.sh /usr/local/bin/rke2-killall.sh /usr/bin/rke2-killall.sh}"

# Prints the PIDs of the processes with the given name, as the kernel keeps it: at most 15 characters.
pids_of() {
    for comm in "$PROC"/[0-9]*/comm; do
        [ -r "$comm" ] || continue
        if [ "$(cat "$comm" 2>/dev/null)" = "$1" ]; then
            pid="${comm%/comm}"
            echo "${pid##*/}"
        fi
    done
}

# Asks the processes with the given names to end and waits for them, at most the given number of seconds.
stop_gracefully() {
    wait_s="$1"
    shift
    pids=""
    for name in "$@"; do
        pids="$pids $(pids_of "$name")"
    done
    # The lists of PIDs are split into words on purpose.
    # shellcheck disable=SC2086,SC2116
    pids=$(echo $pids)
    [ -n "$pids" ] || return 0

    echo "Stopping $* ($pids)"
    # shellcheck disable=SC2086
    kill -TERM $pids 2>/dev/null || true
    waited=0
    while :; do
        alive=""
        for pid in $pids; do
            if kill -0 "$pid" 2>/dev/null; then
                alive="$alive $pid"
            fi
        done
        if [ -z "$alive" ]; then
            echo "$* stopped after ${waited}s"
            return 0
        fi
        if [ "$waited" -ge "$wait_s" ]; then
            echo "$* did not stop within ${wait_s}s (still running:$alive); ended with the other containers"
            return 0
        fi
        sleep 1
        waited=$((waited + 1))
    done
}

# rke2 first, and with it the kubelet and containerd: nothing starts the containers again that are stopped below.
for service in rke2-server.service rke2-agent.service; do
    systemctl stop "$service" 2>/dev/null || true
done

# The controllers give up their leases while the API server still answers, the API server removes its own address
# from the endpoints while etcd still runs, and etcd goes last. kube-controller and cloud-controlle are the names of
# kube-controller-manager and cloud-controller-manager cut to 15 characters.
stop_gracefully "$CONTROLLERS_STOP_WAIT" kube-controller kube-scheduler cloud-controlle
stop_gracefully "$APISERVER_STOP_WAIT" kube-apiserver
stop_gracefully "$ETCD_STOP_WAIT" etcd

# The supported way to end the remaining containers of RKE2 and to clean up after them.
for killall in $KILLALL_CANDIDATES; do
    if [ -x "$killall" ]; then
        echo "Ending the remaining containers with $killall"
        if command -v timeout >/dev/null 2>&1; then
            timeout "$KILLALL_TIMEOUT" "$killall" >/dev/null 2>&1 || echo "$killall ended with an error; the node is rebooted anyway"
        else
            "$killall" >/dev/null 2>&1 || echo "$killall ended with an error; the node is rebooted anyway"
        fi
        break
    fi
done

echo "Rebooting into the upgraded operating system"
systemctl reboot || reboot
