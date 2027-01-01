# forkmount

A shared folder for virtax machines that forks when a machine is forked.

virtax copies a running machine with its memory and its disks. A folder that several machines share is neither: it lives on
a file server, and a file server knows nothing of points. Start a machine from a point and its programs wake up with open
files, cached pages and half-done writes that belong to a folder which has since moved on, and what they write next lands
in the folder that the first machine still uses.

With forkmount, a machine started from a point has the folder exactly as its memory remembers it, on a branch of its own.
Its programs go on in the middle of a write and notice nothing. The machines that were not forked notice nothing either.
Later, what the fork did can be looked at, and merged back or thrown away.

```
$ forkmount ctl list
volume team: 16.1 MiB of 4096.0 MiB
BRANCH  NAME  MADE FROM   VERSION  FILES  SIZE        MADE                 MACHINES
1       main  -           59286    59     1208.0 KiB  2026-12-27 03:12:34  mch_4f01 mch_52fb
3       -     1 at 26985  41184    59     1076.0 KiB  2026-12-27 03:13:36  mch_7a5b        <- started from a point of mch_52fb

$ forkmount ctl diff team 3
added    /from-c
changed  /note

$ forkmount ctl merge team 3 main
```

This is from a real cluster, with the machine ids cut short, the list of what is kept for points and the files of the
test program left out, and a remark added at the end of a line.

[docs/demo.mp4](docs/demo.mp4) shows it on a real cluster in less than three minutes. [test/virtax/demo.sh](test/virtax/demo.sh)
is what types there.

## What is new

- **No moment is a bad one to capture.** Programs may be in the middle of anything: a write that was sent and not answered,
  a rename that happened and nobody was told of, a lock that is waited for. Every operation is done exactly once in the first
  machine and exactly once in each fork. There is no "flush and pause first", and the guest does not have to help: that is
  true at whichever instruction the machine stopped.
- **The folder is branched at the version that the machine has seen**, not at "now". Every answer carries the number of the
  folder's version, and the highest one is in the guest's memory. So the point itself says which version it belongs to.
- **A fork cannot pretend to be the machine it was copied from.** It has the same memory, so it says the same things. The
  server asks virtax who has the address that calls (`WhoIs`), and never the caller.
- **Forking costs nothing that grows with the folder.** A branch is one pointer into a tree that never changes in place.
- **Groups.** Machines that work together can be forked together, and their forks share one new folder with their locks.
- **Real sharing.** Between the machines of a branch each operation is seen by all others when it returns, with no time-outs
  on caches. `flock` and `fcntl` locks work between machines, so SQLite does.

It is about 10,000 lines of Go, more than a quarter of them tests, with no dependency outside the standard library: the
FUSE protocol, the gRPC that virtax's sockets speak, the store and its log are all in here.

## Run it

You need a virtax cluster (0.1.29 and 0.1.22 are what it is tested on) and an image of this repository that its workers can fetch:

```sh
docker build -t REGISTRY/forkmount . && docker push REGISTRY/forkmount
```

Add both halves to `cluster.toml`, and apply it with `virtax-install up cluster.toml`:

```toml
[[cluster.host_services]]          # keeps the folders, on the worker
name = "forkmount"
at = "10.64.255.211"
image = "REGISTRY/forkmount"
config = { volumes = { team = { limit_mib = 4096 } } }

[[cluster.guest_services]]         # mounts them, in the machines
name = "forkmount"
image = "REGISTRY/forkmount"
command = ["/forkmount", "guest"]
hooks = ["before-capture", "after-start-from-point", "after-wake"]
```

Then give a machine the folder:

```sh
vx machine create "$DISK" --net eth0="$NET" --service forkmount \
    --config 'forkmount={"volume":"team","mount":"/shared","server":"10.64.255.211"}'
```

Its image needs nothing for it. Forks inherit all this; just start them:

```sh
POINT=$(vx machine capture "$MACHINE" --json | jq -r .id)
vx point wait "$POINT"
vx machine create "$COPY_OF_THE_POINTS_BOOT_DISK" --point "$POINT" --net eth0="$NET"
```

On the worker, `sudo /var/lib/virtax/services/host/forkmount/files/forkmount ctl help` lists what the operator can do.

The folders are in the directory that virtax gives the service for its data, `/var/lib/virtax/services/host/forkmount/data`.
Before 0.1.26 virtax had none, and they were one level up. After an upgrade from there forkmount does not start with empty
folders: it stops, and its log says what to move where. 0.1.25 gives a service no place for its files, so leave it out.

### All of it on a machine that you throw away

`test/virtax/up.sh` makes a cluster of one node on the host that it runs on, with forkmount in it, and `test/virtax/run.sh`
tries everything this page says, with a program that remembers what has to be in the folder and stops at the first byte that is
not. They run on GitHub's own runners, which have KVM: see [the workflow](.github/workflows/virtax.yml), or fork this
repository and start it.

```sh
test/virtax/up.sh && source .virtax/env && test/virtax/run.sh
```

### Config

| host service | |
| --- | --- |
| `volumes.NAME.limit_mib` | how much room the volume has on the worker's disk |
| `volumes.NAME.read_only` | nobody changes it |
| `volumes.NAME.recent_versions` | how many versions are kept for captures that nobody announced (4096) |
| `window_seconds` | how long after an announced capture all versions are kept, if no machine is started from the point sooner (15; virtax captures at most 10 after it said so) |
| `port` | 7411 |

| guest service | |
| --- | --- |
| `volume`, `mount`, `server` | what, where, and from whom |
| `read_only` | this machine changes nothing |

The label `forkmount.branch=NAME` has a machine join a branch by its name, `main` for example, in place of one of its own.

### Fork several machines together

```sh
forkmount ctl freeze team main try-1        # holds changes back, and makes the branch try-1
# capture each machine
forkmount ctl thaw team
# start each point with --label forkmount.branch=try-1
```

## How it is tested

- `internal/client`: a machine is copied at any step of the client's code, copies are copied again, connections break in the
  middle of a message, and the server restarts. Each program compares every answer with what it must be.
- `internal/store`: the host's power fails at every kind of moment, with writes that reached the disk in any order.
- `internal/fs`: random operations against a plain model of a file system, and merges against a plain model of merging.
- `internal/fuse`, `cmd/forkmount`: real mounts in Linux's kernel: several machines at once, forks under load, `kill -9` of the
  server in the middle of writes, SQLite from many processes.
- `test/virtax/run.sh`: a real virtax cluster, on every push.

`go test ./...` runs what needs no root. `test/linux.sh ./internal/fuse` runs a package as root in a container.

The first run on a real cluster passed, and its log showed what no test had looked at: a busy machine left 46,358 versions
of the folder behind for one point. Now the first machine started from the point tells the server which moment it was, and
3 to 6 versions stay. [docs/design.md](docs/design.md) has the argument why no other machine from that point can need more.

## How fast it is

`bench` in a machine with 512 MiB, on GitHub's runner, where virtax itself runs in a virtual machine. Medians of one run;
others, on other runners, took up to three times as long, on both sides of the table.

| | the machine's own disk | forkmount |
| --- | --- | --- |
| `stat` | 0.001 ms | 0.69 ms |
| read 4 KiB, cached | < 0.001 ms | 0.13 ms |
| open, read and close 4 KiB | 0.005 ms | 1.25 ms |
| make, write and close 4 KiB | 0.035 ms | 1.36 ms |
| append 100 bytes | 0.001 ms | 0.14 ms |
| append 100 bytes and `fsync` | 0.26 ms | 0.68 ms |
| write 256 MiB | 267 MiB/s | 248 MiB/s |
| read them, not in the machine's cache | the host has them cached | 717 MiB/s |
| make small files, 8 at a time | 33,299 /s | 1,091 /s |

So it is for folders that machines work in together, and not for a build with a hundred thousand small files: that is what
a machine's own disk is for, which virtax forks already.

## What it does not do

- **One worker.** The folders are on one worker's disk, and only its machines reach them. virtax runs one host service per
  worker, and nothing here copies between them.
- A read through `mmap` can see old pages of a file that another machine changes. `read()` never does.
- Every `open`, `stat` and `read` asks the server, because no lease can be trusted when a machine may be asleep for a month.
  The pages themselves stay cached.
- While the server is away, programs wait, as with a hard NFS mount. `kill` still works.
- `fsync` reaches the server's disk; `sync` and `syncfs` do not.
- Names and attributes of all files are held in the server's memory.
- virtax deletes a host service's directory when the service is taken out of `cluster.toml`, and the folders with it.
- virtax does not tell a service that a point is gone, so what is kept for one stays until `forkmount ctl forget`. That is
  little once a machine was started from it. Before, it is all that its machine saw in 15 seconds: about 5 KiB of memory
  for each change, and the data that was written over.
- A capture is normally announced by virtax, and then what its forks need is on the disk before it happens. For one that was
  not announced, the versions are in memory: when the server restarts before the fork first connects, the fork gets an error
  for everything it does in the folder. It never gets other data.

[docs/design.md](docs/design.md) says how it works and why.

## Made with

This was written with Claude, Anthropic's AI model, during the virtax holiday hackathon: design, code, tests and text.

MIT license.
