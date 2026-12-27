# shellcheck shell=bash
# What run.sh and demo.sh have in common. It needs what up.sh wrote to .virtax/env.

now() { date +%s%N; }
ms() { echo $((($(now) - $1) / 1000000)); }
id() { jq -er .id; }
say() { echo "$(date +%T) $*"; }
fail() { say "FAILED: $*" >&2; exit 1; }

inside() { # MACHINE COMMAND...
    local machine=$1
    shift
    timeout 60 vx machine exec --no-terminal "$machine" -- "$@"
}
ctl() { sudo /var/lib/virtax/services/host/forkmount/files/forkmount ctl "$@"; }
branch_of() { # MACHINE: the number of the branch that it works in
    ctl --json list | jq -er --arg m "$1" '.[0].branches[] | select(.machines | index($m)) | select(.connections > 0) | .id' | tail -n 1
}

service='forkmount={"volume":"team","mount":"/shared","server":"'$FORKMOUNT_SERVER'"}'

# start NAME [DIRECTORY]: a new machine that has the folder at /shared. With a DIRECTORY, a ledger works in that one of
# the folder. It is not the machine's own command, so that the machine goes on without it.
start() {
    local name=$1 disk
    local command='exec sleep infinity'
    [ $# = 1 ] || command="LEDGER_IN=$2 ledger /shared /run/ledger & echo \$! >/run/ledger.pid; $command"
    disk=$(vx disk from-image "$FORKMOUNT_TOOLS" --name "$name" --json | id)
    timeout 180 vx disk wait "$disk" >/dev/null
    vx machine create "$disk" --name "$name" --net "eth0=$network" --memory 512M \
        --service forkmount --config "$service" --wait --json -- sh -c "$command" | id
}

# fork POINT NAME [LABEL]: a machine started from a point, with a boot disk of its own
fork() {
    local point=$1 name=$2 boot disk
    boot=$(vx point get "$point" --json | jq -er '.disks[] | select(.name == "boot") | .disk')
    disk=$(vx disk copy "$boot" --name "$name" --json | id)
    timeout 180 vx disk wait "$disk" >/dev/null
    vx machine create "$disk" --point "$point" --name "$name" --net "eth0=$network" ${3:+--label "$3"} --wait --json | id
}

capture() { # MACHINE NAME
    local point
    point=$(vx machine capture "$1" --name "$2" --json | id)
    timeout 180 vx point wait "$point" >/dev/null
    echo "$point"
}

# right MACHINE: waits until the ledger in a machine has done more than it had, all of it right, and says how much
right() {
    local machine=$1 was='' is
    for _ in $(seq 60); do
        is=$(inside "$machine" cat /run/ledger 2>/dev/null || true)
        case $is in
        WRONG*) fail "the ledger in $machine: $is" ;;
        right*) if [ -n "$was" ] && [ "${is#right }" -gt "$was" ]; then
            echo "${is#right }"
            return
        fi
            was=${was:-${is#right }} ;;
        esac
        sleep 0.5
    done
    fail "the ledger in $machine does not go on: ${is:-nothing}"
}

# finish MACHINE: ends the ledger, which looks at everything once more
finish() {
    # shellcheck disable=SC2016
    inside "$1" sh -c 'kill $(cat /run/ledger.pid); for _ in $(seq 50); do grep -qv right /run/ledger && break; sleep 0.1; done'
    case $(inside "$1" cat /run/ledger) in
    ended*) ;;
    *) fail "the ledger in $1 ended with $(inside "$1" cat /run/ledger)" ;;
    esac
}
