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
# On a worker node none of the control plane processes run: rke2 is stopped and rke2-killall.sh ends its containers.
#
# The unit runs outside the pod of the upgrade step, so ending the containers does not end it. The step itself is ended
# with the other containers. Whatever fails here, the node is rebooted.

PROC="${PROC:-/proc}"
CONTROLLERS_STOP_WAIT="${CONTROLLERS_STOP_WAIT:-10}"
APISERVER_STOP_WAIT="${APISERVER_STOP_WAIT:-30}"
APISERVER_DRAIN_WAIT="${APISERVER_DRAIN_WAIT:-5}"
APISERVER_EXIT_WAIT="${APISERVER_EXIT_WAIT:-5}"
ETCD_STOP_WAIT="${ETCD_STOP_WAIT:-20}"
KILLALL_TIMEOUT="${KILLALL_TIMEOUT:-120}"
KILLALL_CANDIDATES="${KILLALL_CANDIDATES:-/opt/rke2/bin/rke2-killall.sh /usr/local/bin/rke2-killall.sh /usr/bin/rke2-killall.sh}"

# Prints the PIDs of the processes with one of the given names, as the kernel keeps them (at most 15 characters), on
# one line. The names are read with the shell's own read: a command for every process made each look take seconds on
# a node (lab run L19: 4 to 7 seconds between two steps of the unit, 10.8 seconds of CPU for the whole unit).
pids_of() {
    found=""
    for comm in "$PROC"/[0-9]*/comm; do
        name=""
        { read -r name < "$comm"; } 2>/dev/null
        [ -n "$name" ] || continue
        for wanted in "$@"; do
            if [ "$name" = "$wanted" ]; then
                pid="${comm%/comm}"
                found="$found ${pid##*/}"
                break
            fi
        done
    done
    echo "${found# }"
}

# Prints those of the given PIDs whose processes still run, on one line.
alive_of() {
    found=""
    for pid in "$@"; do
        if kill -0 "$pid" 2>/dev/null; then
            found="$found $pid"
        fi
    done
    echo "${found# }"
}

# Asks the processes with the given names to end and waits for them, at most the given number of seconds.
stop_gracefully() {
    wait_s="$1"
    shift
    pids=$(pids_of "$@")
    [ -n "$pids" ] || return 0

    echo "Stopping $* ($pids)"
    # shellcheck disable=SC2086
    kill -TERM $pids 2>/dev/null || true
    waited=0
    while :; do
        # The lists of PIDs are split into words on purpose.
        # shellcheck disable=SC2086
        alive=$(alive_of $pids)
        if [ -z "$alive" ]; then
            echo "$* stopped after ${waited}s"
            return 0
        fi
        if [ "$waited" -ge "$wait_s" ]; then
            echo "$* did not stop within ${wait_s}s (still running: $alive); ended with the other containers"
            return 0
        fi
        sleep 1
        waited=$((waited + 1))
    done
}

# Prints the port of the API server with the given PID: its --secure-port, 6443 if it has none.
apiserver_port() {
    port=$(tr '\0' '\n' < "$PROC/$1/cmdline" 2>/dev/null | sed -n 's/^--secure-port=\([0-9][0-9]*\)$/\1/p' | head -n 1)
    echo "${port:-6443}"
}

# Says whether a socket of the node listens on the given TCP port. The API server runs in the network of the host.
listening_on() {
    hex=$(printf '%04X' "$1")
    for table in "$PROC/net/tcp" "$PROC/net/tcp6"; do
        [ -r "$table" ] || continue
        while read -r _ local _ state _; do
            if [ "$state" = "0A" ] && [ "${local##*:}" = "$hex" ]; then
                return 0
            fi
        done < "$table"
    done
    return 1
}

# Stops the API server. On SIGTERM it runs its shutdown hooks, which remove its address from the endpoints of the
# kubernetes Service, and then stops listening. After that it does not end by itself for up to a minute: it waits for
# its HTTP server to shut down, at most --request-timeout (60s by default, RKE2 does not set it), and open watches keep
# that server busy, since kube-apiserver does not end watches on shutdown unless
# --shutdown-watch-termination-grace-period is set. The lab saw "did not stop within 30s" on every control plane node.
#
# So the wait watches what matters: the listener. Once it is gone the API server gets a few seconds for the requests it
# is serving, and then a second SIGTERM, on which kube-apiserver exits at once. Its open connections are closed then,
# as they would be a minute later, and their clients go to the other API servers. etcd is stopped after it.
#
# Without a listener to watch (the port cannot be read), the wait is for the process to end, as for the others.
stop_apiserver() {
    pids=$(pids_of kube-apiserver)
    [ -n "$pids" ] || return 0

    port=""
    for pid in $pids; do
        candidate=$(apiserver_port "$pid")
        if listening_on "$candidate"; then
            port="$candidate"
            break
        fi
    done

    echo "Stopping kube-apiserver ($pids)"
    # shellcheck disable=SC2086
    kill -TERM $pids 2>/dev/null || true

    waited=0
    while :; do
        # The lists of PIDs are split into words on purpose.
        # shellcheck disable=SC2086
        alive=$(alive_of $pids)
        if [ -z "$alive" ]; then
            echo "kube-apiserver stopped after ${waited}s"
            return 0
        fi
        if [ -n "$port" ] && ! listening_on "$port"; then
            echo "kube-apiserver stopped listening on port $port after ${waited}s; its shutdown hooks have run"
            break
        fi
        if [ "$waited" -ge "$APISERVER_STOP_WAIT" ]; then
            if [ -n "$port" ]; then
                echo "kube-apiserver still listens on port $port after ${APISERVER_STOP_WAIT}s"
            else
                echo "kube-apiserver did not stop within ${APISERVER_STOP_WAIT}s"
            fi
            break
        fi
        sleep 1
        waited=$((waited + 1))
    done

    # The requests in flight get a few seconds. The watches are not waited for: they would hold it for a minute.
    if [ -n "$port" ] && ! listening_on "$port"; then
        drained=0
        while [ "$drained" -lt "$APISERVER_DRAIN_WAIT" ]; do
            # The lists of PIDs are split into words on purpose.
            # shellcheck disable=SC2086
            alive=$(alive_of $pids)
            if [ -z "$alive" ]; then
                echo "kube-apiserver stopped after $((waited + drained))s"
                return 0
            fi
            sleep 1
            drained=$((drained + 1))
        done
        waited=$((waited + drained))
    fi

    # The lists of PIDs are split into words on purpose.
    # shellcheck disable=SC2086
    alive=$(alive_of $pids)
    if [ -z "$alive" ]; then
        echo "kube-apiserver stopped after ${waited}s"
        return 0
    fi
    echo "kube-apiserver still running after ${waited}s ($alive); a second SIGTERM ends it without waiting for its open watches"
    # shellcheck disable=SC2086
    kill -TERM $alive 2>/dev/null || true
    ended=0
    while :; do
        # The lists of PIDs are split into words on purpose.
        # shellcheck disable=SC2086
        alive=$(alive_of $alive)
        if [ -z "$alive" ]; then
            echo "kube-apiserver stopped after $((waited + ended))s"
            return 0
        fi
        if [ "$ended" -ge "$APISERVER_EXIT_WAIT" ]; then
            echo "kube-apiserver did not stop within $((waited + ended))s (still running: $alive); ended with the other containers"
            return 0
        fi
        sleep 1
        ended=$((ended + 1))
    done
}

# rke2 first. Its kubelet and containerd end with it (RKE2 starts them with a parent-death signal), so nothing starts
# again the containers that are stopped below; the containers themselves keep running until they are stopped.
for service in rke2-server.service rke2-agent.service; do
    systemctl stop "$service" 2>/dev/null || true
done

# The controllers give up their leases while the API server still answers, the API server removes its own address
# from the endpoints while etcd still runs, and etcd goes last. kube-controller and cloud-controlle are the names of
# kube-controller-manager and cloud-controller-manager cut to 15 characters.
stop_gracefully "$CONTROLLERS_STOP_WAIT" kube-controller kube-scheduler cloud-controlle
stop_apiserver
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
