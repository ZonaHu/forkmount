# Design

## The problem

A virtax disk belongs to one machine at a time. Machines that need one folder in common have to run a file
server, and a file server knows nothing of points. Start a machine from a point and its memory goes back to the
moment of the capture, but the shared folder does not:

- the page cache, open files and half-done writes in its memory belong to a folder that has since moved on;
- it believes that it is the machine it was copied from, with the same session, request numbers and locks;
- whatever it writes lands in the folder that the original machine still uses.

forkmount is a shared folder that goes with the machine. A machine started from a point sees the folder exactly as
the point's memory remembers it, and writes to a branch of its own. The machines that were not forked notice nothing.

## The rule that makes it work

The server puts every change of a volume in one order and numbers it. Every reply carries the version it was made
at. The client keeps one number in the guest's memory, `seen`: the highest version of any reply it has received,
stored *before* the reply is given to the program that waits for it.

A point captures `seen` together with everything the machine's programs know. So for a machine started from it:

1. Everything a program there has been told happened at a version <= `seen`.
2. A request without an answer may or may not be part of version `seen`. The answers to a session's changes are
   themselves part of the versioned state, so the state at `seen` says which, and what the answer was.

A branch made from the state at `seen`, to which the unanswered requests are sent again, therefore continues each
program exactly: nothing it was told is missing, and nothing it asked for happens twice. This holds at whatever
instruction the machine was captured. It does not depend on a hook having run.

## Who is asking

The client never says which machine it is. The worker does (`Hosted.WhoIs`), and also which volume the machine was
given, which it takes from the machine's own guest service config. The same session from the same machine is a machine
that woke, moved or lost its connection: it carries on where it was. The same session from another machine is a fork.

A connection could outlive its machine in one case: the machine is removed and one started from its point is given
the same address. So the server asks the worker again before it takes a request on a connection that was silent for
10 ms. No machine can be removed and another started in its place in less.

## Coherence without leases

A machine can be paused or asleep for a month, so nothing here depends on a machine answering in time. There are no
leases and no callbacks to wait for. The guest's kernel keeps file pages, and asks for the file's attributes before
each read from them. If the file's data version is not the one the pages came from, they are dropped first, also when
size and mtime are the same. A file opened with `O_APPEND` goes past the pages: the kernel would cut a line that crosses
the end of a page in two, and another machine's line could come between. The end of the file is found by the server,
which has the only order there is. Each operation takes effect at one moment between its call and its return (linearizable), except reads through mmap.

## State

`State` is one version of a folder: inodes, directory entries, extents, locks, open files, and the sessions with their
unacknowledged answers. It is made of persistent maps (treaps whose shape depends only on their contents). A change
copies a path of O(log n) nodes and shares the rest, so a branch is one pointer, however large the folder is, and two
versions are compared in the time their differences take.

File data is in one data file. Nothing in it is overwritten while a version can still reach it. Go's garbage collector
knows which space no version reaches any more, and a cleanup on the space's object gives it back.

## Which versions are kept

A point may be used long after it was made. Before a capture the worker tells the guest service, which tells the
server, which then keeps every version the session sees from there until the capture is certainly over. For a busy
machine that is tens of thousands, and only one of them, or a few, will ever be asked for. Which ones is known as soon as
the first machine is started from the point, because it says what it has seen.

Why a few: when the machine was captured, answers may have arrived that its client had not read yet. They are in the
point's memory, and each machine started from it reads some of them before its connection breaks. So two machines from
one point can say different things. The server knows a bound. Each request carries what its sender had seen, and the
server notes that number with every version it sends. Say that the capture was at T and that the first machine has seen N:

- N was sent before T, so by T the client had seen at least what it had said when N was sent;
- the client had said nothing above N by T, so nothing had arrived but what was sent before it said something above N.

Every machine from this point has seen a version between these two, and all others are given up
(`Volume.narrow`, and `TestNarrow`, which has thousands of machines from such points).

What is left is kept until it is forgotten by hand, as virtax does not tell services when a point is removed. The latest versions are kept in any case, for a capture whose hook did not get through.
What was announced is in the log and survives a restart of the server; the latest versions do not. A machine that asks
for a version that is gone gets an error on every operation, never other data.

## Merging

A branch remembers the state it was made from, so a merge has three sides, like one of git: what was there, what the
branch did, and what the other branch did since. Trees that share nodes are compared in the time their differences take.
The number of an inode is the volume-wide number of the change that made it, so a number means the same file in every
branch, and a file that was renamed on one side and written on the other becomes one file with both. A merge is one
change of the folder: machines see all of it or nothing. When both sides changed the same thing, nothing is merged and
all such things are listed, or with `--prefer-branch` the branch's side is taken.

## Durability

A change is in the log, in the operating system's hands, before it is answered: it survives the end of the server's
process. `fsync` puts it on the disk. After a crash of the host the log is read up to its first bad record. Data written
since the last sync is checked against the checksum in its record. If versions that a machine has seen are lost this
way, the machine is told so.

## Groups

`forkmount ctl freeze` holds back changes to a volume while several machines are captured, so all their memories
agree on one version. Machines started from those points with the label `forkmount.branch=NAME` share one branch, with
their locks. The same label with `main` lets machines made from a template join the folder itself.
