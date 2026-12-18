#!/bin/sh
# Update all / Repair packages, run by dserv-agent in its own transient unit
# (dserv-update-all). See updateall.go for why it is not the agent's child.
#
#   update-all.sh RUN_DIR
#
# RUN_DIR holds the plan the agent wrote (one directive per line):
#
#   mode update|repair
#   agent_unit <unit>     the agent's own service, restarted last
#   fetch <file> <url>    download into RUN_DIR/dl/<file> before anything stops
#   stop <service>        stopped (only if running) for the install
#   cmd <file>            RUN_DIR/cmd/<file>: a non-deb install (the dlsh zip)
#   deb <file>            installed together, in ONE apt transaction
#   post <file>           RUN_DIR/cmd/<file>: a component's postInstall line
#   migrate 1             dserv is in the batch: run its agent migration last
#   restart_agent 1       restart agent_unit last
#
# and gets back, for the agent and the panel:
#
#   phase           current step: "<name> <detail>"
#   result          "ok", or "failed <why>"; absent while running or if killed
#   stopped         services this run stopped, restarted at the end
#   not-restarted   those that did not come back
#   repaired        what dpkg --audit reported before a repair ran
#   invocation      systemd's id for this run, to find its journal
#
# Order of work, and why:
#   preflight  finish any interrupted dpkg run (dpkg --configure -a). apt
#              refuses to do anything until that is done, and it is what an
#              install killed halfway leaves behind.
#   fetch      every file, then apt-get --download-only for new system
#              dependencies. A network failure here leaves everything running.
#   stop       only what is running; only that is restarted.
#   install    the dlsh zip, then every .deb in ONE apt-get. Its dependencies
#              are already in apt's cache, and apt fetches everything before
#              dpkg starts in any case, so a dropped network fails the run
#              before anything is unpacked, never halfway through dpkg.
#              (Not --no-download: apt refuses local .deb files with it.)
#   start      what was stopped, checked with is-active.
#   agent      dserv's agent migration and/or an agent restart, last.

set -u

RUN=${1:?usage: update-all.sh RUN_DIR}
PLAN="$RUN/plan"
DL="$RUN/dl"

# Overridable for the tests only.
MIGRATE=${DSERV_AGENT_MIGRATE:-/var/lib/dserv/agent-migrate.sh}
DPKG_LOCK=${DSERV_DPKG_LOCK:-/var/lib/dpkg/lock-frontend}
LOCK_WAIT=${DSERV_LOCK_WAIT:-300}

export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l APT_LISTCHANGES_FRONTEND=none

APT_OPTS="-o DPkg::Lock::Timeout=300 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold"

STOPPED_ANY=0
REPAIRED=0

say() { echo "update-all: $*"; }

# Each status file is replaced whole (write, then rename), so a reader never
# sees half a line.
put() { printf '%s\n' "$2" > "$RUN/$1.tmp" && mv -f "$RUN/$1.tmp" "$RUN/$1"; }

phase() { put phase "$*"; say "== $*"; }

# plan KIND: the arguments of every KIND line, one per line, in order.
plan() { awk -v k="$1" '$1 == k { $1 = ""; sub(/^ +/, ""); print }' "$PLAN"; }

start_services() {
    [ "$STOPPED_ANY" = 1 ] || return 0
    STOPPED_ANY=0
    phase start
    : > "$RUN/not-restarted"
    while read -r svc; do
        [ -n "$svc" ] || continue
        systemctl start "$svc" </dev/null || say "systemctl start $svc failed"
        if systemctl is-active --quiet "$svc"; then
            say "$svc is running"
        else
            say "$svc did NOT come back (journalctl -u $svc)"
            echo "$svc" >> "$RUN/not-restarted"
        fi
    done < "$RUN/stopped"
}

finish() {
    put result "$*"
    say "result: $*"
}

# die: put back what was stopped, then report. Nothing is rolled back: apt
# has either not started, or has left dpkg in a state preflight repairs.
die() {
    say "FAILED: $*"
    start_services
    finish "failed $*"
    exit 1
}

# dpkg holds an fcntl lock on lock-frontend while anything installs. It shows
# in /proc/locks by inode; reading it takes no lock of our own.
dpkg_busy() {
    ino=$(stat -c %i "$DPKG_LOCK" 2>/dev/null) || return 1
    grep -q ":$ino " /proc/locks 2>/dev/null
}

wait_dpkg() {
    n=0
    while dpkg_busy; do
        [ "$n" = 0 ] && say "another package install is running; waiting for it"
        n=$((n + 1))
        [ "$n" -gt "$LOCK_WAIT" ] && return 1
        sleep 1
    done
    return 0
}

preflight() {
    phase preflight
    wait_dpkg || die "another package install held the dpkg lock for ${LOCK_WAIT}s"

    audit=$(dpkg --audit 2>&1 </dev/null)
    broken=$(apt-get check 2>&1 </dev/null) && broken=""
    if [ -z "$audit" ] && [ -z "$broken" ]; then
        say "package system is consistent"
        return 0
    fi

    phase repair
    [ -n "$audit" ] && { say "dpkg reports unfinished work:"; printf '%s\n' "$audit"; }
    [ -n "$broken" ] && { say "apt-get check reports:"; printf '%s\n' "$broken"; }

    say "dpkg --configure -a"
    dpkg --configure -a </dev/null || die "dpkg --configure -a failed"

    # -f install settles broken dependencies, and may do it by REMOVING a
    # package -- ours among them, since apt knows no source for them. Never
    # unattended.
    sim=$(apt-get -s -f install 2>&1 </dev/null)
    if printf '%s\n' "$sim" | grep -q '^Remv '; then
        printf '%s\n' "$sim" | grep '^Remv '
        die "apt-get -f install would remove packages; repair by hand"
    fi
    say "apt-get -f install"
    # shellcheck disable=SC2086
    apt-get -y $APT_OPTS -f install </dev/null || die "apt-get -f install failed"

    put repaired "${audit:-$broken}"
    REPAIRED=1
    left=$(dpkg --audit 2>&1 </dev/null)
    [ -z "$left" ] || die "dpkg still reports unfinished work: $(printf '%s' "$left" | head -n 1)"
    say "repaired"
}

fetch_all() {
    mkdir -p "$DL"
    n=$(plan fetch | wc -l | tr -d ' ')
    i=0
    while read -r kind f url; do
        [ "$kind" = fetch ] || continue
        i=$((i + 1))
        phase fetch "$i/$n $f"
        curl -fsSL --retry 3 --connect-timeout 20 -o "$DL/$f.part" "$url" </dev/null ||
            die "could not download $f"
        case "$f" in
            *.deb) dpkg-deb --info "$DL/$f.part" >/dev/null 2>&1 </dev/null ||
                       die "$f is not a valid package" ;;
        esac
        mv -f "$DL/$f.part" "$DL/$f"
    done < "$PLAN"

    DEBS=""
    for f in $(plan deb); do DEBS="$DEBS $DL/$f"; done
    [ -n "$DEBS" ] || return 0

    # New system dependencies, fetched now while nothing is stopped. An
    # update that fails (an unreachable mirror) is not fatal on its own:
    # --download-only below is what says whether apt has what it needs.
    phase fetch "system dependencies"
    apt-get update </dev/null || say "apt-get update failed; using the lists already here"
    # shellcheck disable=SC2086
    apt-get install -y --download-only $APT_OPTS $DEBS </dev/null ||
        die "apt cannot get what these packages depend on (offline?)"
}

stop_services() {
    : > "$RUN/stopped"
    svcs=$(plan stop)
    [ -n "$svcs" ] || return 0
    phase stop
    for svc in $svcs; do
        if [ "$(systemctl show -p LoadState --value "$svc" 2>/dev/null)" != loaded ]; then
            say "$svc: no such unit here"
            continue
        fi
        if ! systemctl is-active --quiet "$svc"; then
            say "$svc is not running; leaving it stopped"
            continue
        fi
        STOPPED_ANY=1
        systemctl stop "$svc" </dev/null || die "could not stop $svc"
        systemctl is-active --quiet "$svc" && die "$svc is still active after systemctl stop"
        echo "$svc" >> "$RUN/stopped"
        say "stopped $svc"
    done
}

install_all() {
    for f in $(plan cmd); do
        phase install "$f"
        sh -e "$RUN/cmd/$f" </dev/null || die "install step $f failed"
    done
    if [ -n "$DEBS" ]; then
        phase install "$(plan deb | wc -l | tr -d ' ') packages"
        # shellcheck disable=SC2086
        apt-get install -y $APT_OPTS $DEBS </dev/null || die "apt-get install failed"
    fi
    for f in $(plan post); do
        phase post "$f"
        sh "$RUN/cmd/$f" </dev/null || say "post-install $f failed (continuing)"
    done
}

agent_last() {
    unit=$(plan agent_unit)
    ran=""
    if { [ "$(plan migrate)" = 1 ] || [ "$REPAIRED" = 1 ]; } && [ -f "$MIGRATE" ]; then
        # Not scheduled: dserv's postinst saw this unit running and left it to
        # us, so it cannot fire in the middle of the transaction. The
        # migration brings the agent in step with this dserv (a no-op when the
        # batch already did) and restarts dserv-agent. After a repair too: the
        # repair may have been what finally ran a dserv postinst.
        phase agent migration
        sh "$MIGRATE" </dev/null || say "agent migration reported a failure"
        ran=dserv-agent
    fi
    if [ "$(plan restart_agent)" = 1 ] && [ -n "$unit" ] && [ "${unit%.service}" != "$ran" ]; then
        phase agent restart
        systemctl restart "$unit" </dev/null || say "could not restart $unit"
    fi
}

# --- main -----------------------------------------------------------------

[ -f "$PLAN" ] || { echo "no plan at $PLAN" >&2; exit 2; }
rm -f "$RUN/result" "$RUN/repaired" "$RUN/not-restarted"
[ -n "${INVOCATION_ID:-}" ] && put invocation "$INVOCATION_ID"

preflight

if [ "$(plan mode)" = repair ]; then
    agent_last
    finish ok
    exit 0
fi

DEBS=""
fetch_all
stop_services
install_all
start_services
agent_last

if [ -s "$RUN/not-restarted" ]; then
    finish "failed installed, but did not restart: $(tr '\n' ' ' < "$RUN/not-restarted")"
    exit 1
fi
finish ok
