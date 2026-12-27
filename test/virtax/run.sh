#!/usr/bin/env bash
# What forkmount promises, tried on a real virtax cluster: test/virtax/up.sh && source .virtax/env && test/virtax/run.sh
set -euo pipefail
cd "$(dirname "$0")/../.."
source test/virtax/lib.sh
mkdir -p results
t=t$RANDOM
network=$(vx network create --name "$t" --json | id)

say "two machines have one folder"
a=$(start "$t-a" .)
b=$(start "$t-b")
for _ in $(seq 60); do inside "$b" grep -q " /shared " /proc/mounts && break; sleep 0.5; done
right "$a" >/dev/null
inside "$b" sh -c 'echo from b >/shared/note'
[ "$(inside "$a" cat /shared/note)" = "from b" ] || fail "a does not have what b wrote"
inside "$a" sh -c 'flock /shared/lock sleep 3' &
sleep 1
if inside "$b" flock -n /shared/lock true; then fail "b has a lock that a has"; fi
wait $!
inside "$b" flock -w 5 /shared/lock true || fail "the lock is not free again"
inside "$b" python3 -c 'import sqlite3; sqlite3.connect("/shared/db").executescript("CREATE TABLE t (n); INSERT INTO t VALUES (0)")'
count='import sqlite3
db = sqlite3.connect("/shared/db", timeout=60, isolation_level=None)
for _ in range(50):
    db.execute("BEGIN IMMEDIATE"); db.execute("UPDATE t SET n = n + 1"); db.execute("COMMIT")'
inside "$a" python3 -c "$count" &
inside "$b" python3 -c "$count"
wait $!
n=$(inside "$a" python3 -c 'import sqlite3; print(sqlite3.connect("/shared/db").execute("SELECT n FROM t").fetchone()[0])')
[ "$n" = 100 ] || fail "two machines counted to 100 in one SQLite database, and it says $n"
main=$(branch_of "$a")
[ "$(branch_of "$b")" = "$main" ] || fail "they are not in the same branch"

say "a is captured while it works, and started again from the point, beside itself"
before=$(right "$a")
point=$(capture "$a" "$t-p1")
c=$(fork "$point" "$t-c")
inside "$b" sh -c 'echo after the capture >/shared/later'
after_a=$(right "$a")
after_c=$(right "$c")
say "the program had done $before operations; now the first is at $after_a and the fork at $after_c"
forked=$(branch_of "$c")
[ "$forked" != "$main" ] || fail "the fork works in the same branch"
if inside "$c" test -e /shared/later; then fail "the fork sees what was written after the capture"; fi
inside "$c" sh -c 'echo from the fork >/shared/note; echo new >/shared/made-by-the-fork'
[ "$(inside "$b" cat /shared/note)" = "from b" ] || fail "b sees what the fork wrote"

say "the host service is killed, and nobody in the machines notices more than a pause"
for _ in 1 2 3; do
    sudo pkill -9 -f 'forkmount serv[e]' || fail "it does not run"
    right "$a" >/dev/null
    right "$c" >/dev/null
done

say "a fork of the fork, and one that comes long after the capture"
point2=$(capture "$c" "$t-p2")
d=$(fork "$point2" "$t-d")
right "$d" >/dev/null
sleep 35 # the server now keeps only what the point has seen
late=$(fork "$point" "$t-late")
right "$late" >/dev/null
[ "$(inside "$late" cat /shared/note)" = "from b" ] || fail "the late fork does not have what was there at the capture"
if inside "$late" test -e /shared/made-by-the-fork; then fail "the late fork sees what the other fork made"; fi
right "$c" >/dev/null
right "$a" >/dev/null

say "a machine is hibernated and woken"
vx machine hibernate "$d" --wait >/dev/null
sleep 5
vx machine wake "$d" --wait >/dev/null
right "$d" >/dev/null

say "what the fork did comes back"
finish "$c"
ctl diff team "$forked" | grep -v writer | tee results/diff
grep -q "changed.*/note" results/diff && grep -q "added.*/made-by-the-fork" results/diff || fail "the diff is not what the fork did"
finish "$a"
if ctl merge team "$forked" main >results/merge 2>&1; then fail "both changed the ledger, and it was merged without a word"; fi
grep -m 3 both results/merge
inside "$c" sh -c 'rm -r /shared/writer*' # the fork gives up its ledger; what it says of it is a conflict still
ctl merge --prefer-branch team "$forked" main >results/merge
[ "$(inside "$b" cat /shared/note)" = "from the fork" ] || fail "b does not have the fork's note after the merge"
[ "$(inside "$b" cat /shared/later)" = "after the capture" ] || fail "the merge took away what b wrote"

say "two machines that work together are forked together"
e=$(start "$t-e" e)
f=$(start "$t-f" f)
right "$e" >/dev/null
right "$f" >/dev/null
ctl freeze team main "$t-group"
pe=$(vx machine capture "$e" --name "$t-pe" --json | id)
pf=$(vx machine capture "$f" --name "$t-pf" --json | id)
timeout 180 vx point wait "$pe" >/dev/null
timeout 180 vx point wait "$pf" >/dev/null
ctl thaw team
e2=$(fork "$pe" "$t-e2" "forkmount.branch=$t-group")
f2=$(fork "$pf" "$t-f2" "forkmount.branch=$t-group")
right "$e2" >/dev/null
right "$f2" >/dev/null
right "$e" >/dev/null
inside "$e2" sh -c 'echo hello >/shared/between-us'
[ "$(inside "$f2" cat /shared/between-us)" = hello ] || fail "the forks do not have one folder"
if inside "$e" test -e /shared/between-us; then fail "the first ones see it"; fi

ctl list | tee results/list
# Of what is kept for a point most is given up when the first machine is started from it. d was hibernated, not forked.
kept=$(ctl --json list | jq --arg d "$d" '[.[0].holds[] | select(.machine != $d) | .versions] | max')
[ "$kept" -le 1000 ] || fail "$kept versions are kept for one point"
say "measures"
for x in "$e" "$f" "$e2" "$f2" "$late" "$d"; do vx machine stop "$x" --force --wait >/dev/null; done
{
    echo "the server's memory after all this: $(sudo pgrep -f 'forkmount serv[e]' | xargs ps -o rss= -p | awk '{ printf "%d MiB", $1 / 1024 }')"
    echo
    echo "a machine's own disk"
    inside "$b" bench /
    echo
    echo "the folder"
    inside "$b" bench /shared
} | tee results/bench
say "ALL OF IT HOLDS"
