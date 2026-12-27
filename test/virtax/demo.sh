#!/usr/bin/env bash
# What the video shows. Every line of it is typed by this script and answered by a real cluster:
#
#   test/virtax/up.sh && source .virtax/env && test/virtax/record.py results/demo.cast test/virtax/demo.sh
set -euo pipefail
cd "$(dirname "$0")/../.."
source test/virtax/lib.sh
t=demo$RANDOM

typed() { # PROMPT TEXT
    local i
    printf '\e[1;32m%s\e[0m ' "$1"
    for ((i = 0; i < ${#2}; i++)); do printf %s "${2:i:1}"; sleep 0.02; done
    sleep 0.3
    echo
}
note() { # LINE...
    echo
    for line in "$@"; do printf '\e[1;33m# %s\e[0m\n' "$line"; done
    sleep $((1 + $#))
}
on() { typed "$1\$" "$3"; inside "$2" sh -c "$3"; sleep 1; } # NAME MACHINE COMMAND
host() { # COMMAND, which may fail: a merge that is refused does
    typed 'host$' "$1"
    set +eo pipefail
    eval "$1"
    set -eo pipefail
    sleep 1
}
page() { sleep 2; printf '\e[2J\e[H'; }
forkmount() { sudo /var/lib/virtax/services/host/forkmount/files/forkmount "$@"; }

# Not part of the video: the network and the first two machines.
network=$(vx network create --name "$t" --json | id)
NET=$network
A=$(start "$t-a" .)
B=$(start "$t-b")
for _ in $(seq 60); do inside "$B" grep -q " /shared " /proc/mounts && break; sleep 0.5; done
right "$A" >/dev/null
# shellcheck disable=SC2016
inside "$B" sh -c 'cat >/shared/count.py <<END
import sqlite3
db = sqlite3.connect("/shared/db", timeout=60, isolation_level=None)
for _ in range(500):
    db.execute("BEGIN IMMEDIATE")
    db.execute("UPDATE t SET n = n + 1")
    db.execute("COMMIT")
print("500 times done, and n is", db.execute("SELECT n FROM t").fetchone()[0])
END
python3 -c "import sqlite3; sqlite3.connect(\"/shared/db\").executescript(\"CREATE TABLE t (n); INSERT INTO t VALUES (0)\")"'

printf '\e[2J\e[H'
note "forkmount: a shared folder for virtax machines that forks when a machine is forked." \
    "This is a real cluster, virtax ${VIRTAX_VERSION:-0.1.22}, on a runner of GitHub." \
    "Two machines, a and b, have the folder /shared."
on b "$B" 'echo written by b > /shared/note'
on a "$A" 'cat /shared/note'
note "Locks work between machines, so SQLite does. Both count in one database at the same time:"
on a "$A" 'cat /shared/count.py'
typed 'a$' 'python3 /shared/count.py &'
inside "$A" python3 /shared/count.py &
on b "$B" 'python3 /shared/count.py'
wait $!

page
note "In a, a program writes, renames and removes files in it without a pause." \
    "It remembers every byte, and stops at the first one that is wrong. This is how many operations it has done:"
on a "$A" 'cat /run/ledger; sleep 1; cat /run/ledger'

page
note "Capture a in the middle of that. The program is not told, and nothing is flushed first."
host 'P=$(vx machine capture $A --json | jq -r .id); vx point wait $P >/dev/null; echo $P'
note "b goes on, and changes the folder after the capture."
on b "$B" 'echo written later > /shared/later'
note "Start another machine from the point: c, with the memory of a."
host 'BOOT=$(vx point get $P --json | jq -r ".disks[0].disk")'
host 'DISK=$(vx disk copy $BOOT --json | jq -r .id); vx disk wait $DISK >/dev/null'
host 'C=$(vx machine create $DISK --point $P --net eth0=$NET --wait --json | jq -r .id); echo $C'
right "$C" >/dev/null

page
note "The program goes on in both, from the same instruction, and finds all that it remembers."
on a "$A" 'cat /run/ledger; sleep 1; cat /run/ledger'
on c "$C" 'cat /run/ledger; sleep 1; cat /run/ledger'
note "c has a branch of the folder, made at the very version that its memory had seen."
host 'forkmount ctl list'
page
note "c does not see what came after the capture, and nobody sees what it does."
on c "$C" 'ls -m /shared'
on c "$C" 'echo written by the fork | tee /shared/note > /shared/from-c'
on b "$B" 'ls -m /shared'
on b "$B" 'cat /shared/note'
note "Kill the server while both write. They wait until it is back, and go on."
host 'sudo pkill -9 -f "forkmount serv[e]"'
right "$A" >/dev/null
right "$C" >/dev/null
on a "$A" 'cat /run/ledger; sleep 1; cat /run/ledger'
on c "$C" 'cat /run/ledger; sleep 1; cat /run/ledger'
page
finish "$A"
finish "$C"
FORK=$(branch_of "$C")
note "Both programs were told to end. They looked at every byte once more, and all were right."
on a "$A" 'cat /run/ledger'
on c "$C" 'cat /run/ledger'

note "What did the fork do, beside its program's own files?"
host 'forkmount ctl diff team $FORK | grep -v writer'
page
note "Bring it back. Both programs wrote the same logs, so the merge says so and changes nothing..."
host 'forkmount ctl merge team $FORK main 2>&1 | head -n 4'
note "...until it is told whose to take."
host 'forkmount ctl merge --prefer-branch team $FORK main | tail -n 1'
on b "$B" 'cat /shared/note /shared/from-c /shared/later'
note "github.com/ZonaHu/forkmount" "The tests run on a real cluster like this one, on every push."
sleep 3
