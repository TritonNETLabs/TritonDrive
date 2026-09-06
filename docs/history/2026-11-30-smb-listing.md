# 2026-11-30 — SMB listings: share requests answered from memory

ADR-0039. The speed bench left one thing open (`2026-11-29-speed-fixes.md`):
listing 10,000 files took 27 s over the Linux SMB client, against 1.9 s
over NFS 4.

## Where the time went

An experiment in the SMB tests (smbclient listing 10,000 files, the grants
in memory, every FUSE operation counted and timed) took 5.6 to 6.4 s over
three runs, about 600 µs a file:

- Samba makes three requests of the mount for each file: a lookup, then
  `user.DOSATTRIB` and the list of extended attributes. Each took 100 to
  160 µs; Samba and the kernel took the other 210 µs.
- 115 µs of each request went to finding the node's path again
  (`Volume.PathIn`): the inode, its names, then every folder above it, a
  query each.
- 26% of the CPU was SQLite re-preparing the inode query, prepared once
  as ADR-0016 has it. SQLite 3.54 re-prepares a statement whenever a
  parameter in a term its plan does not look up by is bound to 0 or 1
  after another value, or the other way round, weighing it as a possible
  true or false. The first volume's root is inode 1, and finding a path
  reads the root after its folders. A benchmark reading the root and a
  file in turn: 18.7 µs a read, against 4.1 µs for two files. The name
  lookup's comment already recorded the same slowdown, "four times slower
  when lookups alternated between directories", without its cause.
- On a real node each request also read the user and their grants from the
  system database and opened their shares' volumes: the bench's smbclient
  listing took 8.0 s where the experiment took 6.4.

The kernel client is slower still for another reason: reading the folder
takes longer than its one-second attribute cache, so it asks for every
file's attributes again.

## What was built

- **The inode query** finds the inode's first name with subqueries, so its
  only parameter is one the plan looks up by: 4.2 µs a read whatever the
  order.
- **A path in one read** (`meta.Store.NamesUp`): a recursive query walks up
  from each of an inode's names to the root; `PathIn`, `PathsOf` and
  `PathOf` use it for the live volume, and walk up as before where it does
  not settle the path. 7.5 µs, against 17.4 µs walking up three folders.
  The store conformance suite tests it.
- **The control plane keeps its answers to share requests until anything
  changes** (`server/access.go`): SMB users by id, grants by user, shares
  for Samba's root lookups, NFS clients' grants. Every system database
  write, volume change and pool change empties it, and an answer read while
  a change was being made is not kept. `TestShareAccessChangesAtOnce`
  checks that each kind of change reaches the next request; without the
  hook in `Server.update` it fails, and so does `TestNFSShares`.
- **AGENTS.md rule 11** now says adapters never cache grants and the
  control plane keeps its answers only until the next change.

## A flaky test, found on the way

`TestLocksThroughTheMount` failed once in the shares suite. The kernel
tells the mount a file closed -- and the mount drops its locks -- after
the closing process has gone, and the test read the file at once. Alone it
passed 20 of 20, on this change and on the commit before; with every CPU
busy beside it, the commit before failed 10 of 20 and this change 6 of 20,
at the three places a lock's release was followed straight away by
another protocol's read or lock. The test's helper now waits up to five
seconds for the locks to go; under the same load it passed 40 of 40.

## Results of the first step

The experiment: 10,000 files in 3.3 to 3.5 s instead of 5.6 to 6.4 s
(335 to 353 µs a file); a request finds its path in 31 µs instead of 105.

The bench's browsing scenarios, 27 of 27 in 14 min 34 s instead of
23 min 35 s (`20261130-074252-speed` against `20261129-211917-speed`, the
day before's; the commits since change rebalancing, limits and account
sizes, not browsing):

| Measure | Before | After |
| --- | --- | --- |
| SMB, smbclient, 10,000 files | 8.04 s | 3.58 s |
| SMB, the Linux client, 10,000 files | 27.03 s | 13.61 s |
| SMB, the Linux client, a tree of 100,000 files: `find`, `ls -lR`, `rsync --dry-run` | 91.7 to 93.5 s | 42.1 to 43.0 s |
| NFS 4.1 and 4.2, 10,000 files | 1.97 and 1.98 s | 1.26 and 1.28 s |
| NFS 3, 10,000 files | 15.31 s | 12.43 s |
| NFS 4.2, `find` over the tree | 57.89 s | 28.56 s |
| NFS 4.2 and SMB, 300 thumbnails a second time | 1.21 and 2.34 s | 0.58 and 1.43 s |

WebDAV, SFTP, S3 and the web app, which reach files by path rather than by
id, stayed within the runs' noise.

Left: the Linux SMB client took 13.6 s for 10,000 files, smbclient 3.6 s.
Reading the folder still took longer than the client's one-second
attribute cache, so it asked again about every file.

Checks: `make check` (36 packages, with the race detector); the FUSE, SMB and
NFS tests, again with the lock test's wait; the lock test 40 times under
load; the browsing scenarios 27 of 27; smoke 15 of 15.

## The second step: folders as listed

The experiment, now also mounting the share with the Linux client, as the
bench does: 13.1 to 14.0 s for 10,000 files, as on the bench. Reading the
names took 3.2 s; then, for each file, Samba made eight requests of the
mount -- four reads of `user.DOSATTRIB` (asked for with a 256-byte buffer),
two lists of the attributes, two lookups -- at 50 to 75 µs each. The mount
took 5.4 s of the 13; Samba, cifs and the kernel the rest.

What was built (the user chose answering the requests that follow a
listing from it, over turning Samba's extended attributes off):

- **`vfs.Folder`** (`Volume.ReadFolder`): a directory as one read found it,
  for one reader -- its entries, each with its extended attributes and the
  reader's rights on it, read in the same reads as the listing. It answers
  lookups and attribute reads as `Stat`, `GetXattr` and `ListXattrs`
  would, and says which changes spoil it: any to its entries or itself, any
  to a folder above it.
- **The mount keeps the folders it lists** (`fuse/folders.go`), for the
  share's grant and actor that read them, and answers its entries'
  lookups, `user.*` attribute reads and attribute lists from them. The
  watcher drops a folder at the first change that spoils it, before the
  change's call returns, the mount's own changes included; a read that a
  change overtook is not kept. Grants are checked on every request as
  before; ACLs and names in another case are read from the volume.
- **Kept until a change**, not for the kernel's one second, which was the
  first plan: kept for one second, the Linux client's listing took 10.4 to
  10.7 s, as it looks at each file one to ten seconds after reading the
  folder; kept until a change, 6.1 s. The 64 most recently used folders
  are kept, up to 100,000 entries in all, each until unused for 30 s.
- **AGENTS.md rule 23**: every change is told before its call returns. The
  folders rely on it.

Tests: `TestFolderAnswersAsTheVolume`, for five readers with different
rights, against the volume's own answers; `TestFolderSpoiled`, every kind of
change; `TestListedFolders`, through the mount: other protocols' changes
and its own, a folder above moved out of the share under a shell sitting in
it, a grant revoked under one, and two readers kept apart;
`TestFoldersKept`, which folders are kept and evicted;
`TestFoldersNeedChanges`. Without the drop on a change, without folders
above spoiling, or with readers sharing folders, `TestListedFolders` fails.

## Results of the second step

The experiment: smbclient lists 10,000 files in 1.2 to 1.4 s, the Linux
client in 6.1 s, reading the names in 1.1 to 1.2 s. The mount answers a
listed file's requests in 2 to 5 µs.

The bench's browsing scenarios, 27 of 27 in 13 min 33 s
(`20261130-091210-speed`):

| Measure | The day before | First step | Second step |
| --- | --- | --- | --- |
| SMB, smbclient, 10,000 files | 8.04 s | 3.58 s | 1.20 s |
| SMB, the Linux client, 10,000 files | 27.03 s | 13.61 s | 6.72 s |
| SMB, the Linux client, a tree of 100,000 files | 91.7 to 93.5 s | 42.1 to 43.0 s | 14.8 to 16.9 s |

Everything else stayed within the runs' noise, and the scenarios that read
a file over SMB right after another protocol changed it passed: a change
drops the folder before it returns.

Left: the Linux client still takes five times as long as smbclient. In the
experiment the mount answered its requests in 0.4 s of 6.1: the rest is the
client asking Samba about each file again, and Samba's own work and
encryption. NFS 3 takes 11.5 s for 10,000 files, where NFS 4 takes 1.3 s.

Checks: `make check` (36 packages, with the race detector), the FUSE, SMB
and NFS tests, the browsing scenarios 27 of 27, smoke 15 of 15.

## NFS 3 listings

The bench's NFS 3 client took 11.5 s to list 10,000 files, NFS 4 1.3 s. An
experiment in the NFS tests, mounting the share with Linux's NFS 3 client
and counting the server's procedures: 14.6 s, of which 668 directory reads
(428 READDIRPLUS, 240 READDIR) took 12.4 s, 18.5 ms each. The NFSv3 server
(the go-nfs fork) read the whole directory again for each page -- listed,
sorted and hashed every name -- and counted 512 bytes an entry against the
client's limit, with FSINFO preferring 8 KiB directory reads: 15 entries a
page.

What was built (the user chose keeping a listing while a client pages
through it, the directory as it was on the first page, over dropping it at
every change):

- **The handler keeps a listing while a client pages through it**
  (`adapter/nfs/listings.go`, the fork's `CachingHandler`, whose methods now
  take the request's filesystem), for the share's grant, actor and snapshot
  that read it, under its verifier. The verifier stays the hash of the
  names, so a listing read again unchanged keeps it: a client part way
  through never sees NFS3ERR_BAD_COOKIE because a listing was dropped.
- **Pages start at their cookie**, their entries counted as they are
  encoded, `dircount` included, and FSINFO prefers 64 KiB directory reads;
  1 MiB made no difference, Linux's client reading no more than that.

That listed 10,000 files in 0.90 to 0.98 s, in 24 READDIRPLUS and 20
READDIR. But on the bench, `find` over the tree took 40.8 s instead of
15.9. Measured over 20 folders of 1,000 files: `find` got one READDIRPLUS
for each folder, then the rest by READDIR, which carries no file types, and
looked up all 19,501 files, 160 µs each; on the commit before, every page
had been READDIRPLUS. Linux's client goes on with READDIRPLUS for the rest
of a directory only while replies come back well short of what it asked
for: with at most 15 or 16 entries a reply, every page was READDIRPLUS;
with 20, 24, 32, 64 or 127, or as many as fit, only the first. Two more
changes:

- **READDIRPLUS replies are filled to half of what the client asks.**
  `find` then took 0.15 s, `ls -lR` 0.15 s, and the listing 0.55 to 0.62 s.
  (The next day found the client's actual rule, a first reply of at most
  19 entries, and replaced this: `2026-12-01-nfs4-find.md`.)
- **READDIRPLUS handles come from the listing** (`EntryHandler`):
  `ToHandle` looked each entry up by its path, 30 µs each, most of a small
  reply's 500 µs.

The experiment after: NFS 3 lists 10,000 files in 0.58 to 0.62 s (NFS 4.2:
1.1 s); `find` and `ls -lR` walk 20 folders of 1,000 files in 0.14 to
0.15 s, against 3.1 and 3.2 s on the commit before.

Tests: `TestListingInPages` lists 1,500 names of many lengths over READDIR
and READDIRPLUS in pages of four sizes, every name once, in order, each
page within the client's limit; `TestListingVerifiers`: another
directory's verifier refused, a change after the first page not shown until
the next listing, a listing no longer kept read again with its verifier,
or refused once changed, and listings kept apart by reader. Starting a page
one entry late, or sharing listings between readers, fails them.

The bench's browsing scenarios at the end of the day, 27 of 27 in 11 min
0 s (`20261130-122334-speed`), against the day before's
(`20261129-211917-speed`, 23 min 35 s):

| Measure | The day before | Now |
| --- | --- | --- |
| NFS 3, 10,000 files | 15.31 s | 0.73 s |
| NFS 3, a tree of 100,000 files: `find`, `ls -lR`, `rsync --dry-run` | 17.9 to 18.5 s | 0.78 to 0.90 s |
| NFS 4.1 and 4.2, 10,000 files | 1.97 and 1.98 s | 1.26 and 1.25 s |
| NFS 4.2, `find` over the tree | 57.89 s | 27.48 s |
| SMB, smbclient, 10,000 files | 8.04 s | 1.66 s |
| SMB, the Linux client, 10,000 files | 27.03 s | 6.24 s |
| SMB, the Linux client, the tree | 91.7 to 93.5 s | 12.9 to 13.9 s |

Checks: `make check` (36 packages, with the race detector), the FUSE, SMB
and NFS tests, the browsing scenarios 27 of 27, smoke 15 of 15.

Left: NFS 4.2's `find` over the tree, 27 s against NFS 3's 0.8, and
lookups over NFS 3, 130 to 160 µs each.

## Folders lost when the grants were read again

In the bench run after the NFS change, the SMB Linux client's 10,000 files
took 12.0 s, where the runs before took 6.6 and 6.7; alone it took 6.30 to
6.35 s, three times. With the WebDAV and SFTP listings run before it, as
the full run does, 12.5 s. The mount kept its folders by the grant's
`*vfs.Volume`, and the control plane opens a grant's volume anew each time
it reads the grants again -- after any write to the system database, which
the clients before it gave it reason for. Every folder was lost part way
through the listing. Folders, and the NFS listings, now go by
`vfs.Volume.Ident`: the filesystem, the volume and the snapshot shown. The
same run then took 6.08 s. `TestFoldersKept` and `TestListingVerifiers`
open the volume again and check the reader is the same.
