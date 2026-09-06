# 2026-12-01 — NFS lookups, and the SMB tree walk

ADR-0039, amended again. NFS 4.2's `find` left two things open
(`2026-12-01-nfs4-find.md`): an NFSv4 lookup cost the server about 110 µs,
and the Linux SMB client walked the bench's tree of 100,000 files in 12 to
13 s. Both were measured; NFS changed, SMB did not.

## NFS: where a lookup went

An experiment in the NFS tests: Linux 6.6's clients, 2,000 files four
folders down, the client's operations from `/proc/self/mountstats` and the
NFSv4 server's counted and timed.

| Per file | NFS 4.2 | NFS 3 |
| --- | --- | --- |
| `stat` by name | 303 µs (one LOOKUP, 256 µs round trip) | 332 µs (296 µs) |
| `cat` of each, after the `stat` | 1,019 µs | 733 µs |
| `stat` by name, `actimeo=0` | 847 µs | 638 µs |
| `stat` again, `actimeo=0` | 640 µs | 530 µs |

Every operation on a handle found the handle's path (`PathIn`, the
recursive `NamesUp` query, about 30 µs) and walked it down again from the
share's folder (`Stat` by path, a read a folder, about 27 µs here). Over
NFSv4, PUTFH did both (84 µs); LOOKUP did both again for the folder and
walked on to the file (51 µs); a GETATTR after PUTFH asked fs4 for
everything again (31 to 41 µs), because Linux's GETATTR asks for
space_used, rawdev and mounted_on_fileid, which the fork did not count
PUTFH's attributes as holding; ACCESS took 112 µs. NFSv3's LOOKUP found
the folder's path, then walked the folder twice and the file three times.

The rest of a round trip, about 120 µs, is outside the server: the kernel
client, loopback TCP in the WSL2 VM, Go's network wakeups. Pinned to one
CPU, a LOOKUP round trip took 212 µs instead of 256, the server's share
unchanged.

The SQLite re-preparing seen in the profile came from the experiment's own
file creation (writes in transactions), not from lookups.

## What was built

The user chose the plan's two NFS items, leaving a third (keeping inodes'
paths until a name above them changes) for later:

- **Reads by id** (`vfs.Volume.StatID`, `StatAt`, `AccessID`): an entry by
  its id, a name by its folder's id, an actor's rights by id, as `Stat` and
  `Access` answer by path, in one read. `PathIn` now passes over paths in
  the upload area, which only the path walk refused before: a crafted NFS
  lock handle (NLM's and NFSv4's lock code call `PathIn` alone) got past.
- **A request finds each handle's path once** (`shareFS.ids`): it keeps
  where the entries it found are -- its handles', and names looked up in
  their folders -- never their attributes, which it reads again by id; it
  forgets them when it changes names. NFSv3's `FromHandle` records the
  handle's; NFSv4's COMPOUND keeps its resolved handles for its later
  operations (`handles4`, in the fork's new `Request.FSData`), dropped on
  CREATE, OPEN with create, REMOVE, RENAME and LINK.
- **GETATTR reuses what PUTFH, LOOKUP or OPEN fetched** (the fork's
  `AttrOmitter`): fs4 says its GetAttr returns everything but the ACL
  whatever it is asked. This also mends upstream's taking LOOKUP's
  attributes as holding the ACL, which a GETATTR of the ACL after LOOKUP
  in one COMPOUND would have got empty.

Tests: `vfs.TestStatByID`, `TestUploadAreaHidden` (no handle reaches the
area), `nfs.TestNFSv4ReadsByID` and `TestNFSv3ReadsByID` (the store's
reads counted through `vfs.Options.WrapMeta`: a lookup, a check again and
a read of an open file read as much six folders down as at the top, and
find the handle's path once), `TestNFSv4NamesChangedInACompound` (a
COMPOUND renaming onto a name it looked up), `TestShareFSForgetsNames`,
`nfsv4.TestAttrOmitter`. Ten mutations -- no keeping in the COMPOUND,
paths walked, the rename or removal not forgetting, the volume check or the
area check or the not-a-folder answer left out, the fork counting too much
or too little -- each failed one of them.

## Results

The same experiment:

| Per file | NFS 4.2 before | after | NFS 3 before | after |
| --- | --- | --- | --- | --- |
| `stat` by name | 303 µs | 210 µs | 332 µs | 209 µs |
| `cat` of each | 1,019 µs | 716 µs | 733 µs | 686 µs |
| `stat` by name, `actimeo=0` | 847 µs | 476 µs | 638 µs | 548 µs |
| `stat` again, `actimeo=0` | 640 µs | 523 µs | 530 µs | 455 µs |

On the NFSv4 server: LOOKUP 13 µs instead of 51, ACCESS 16 instead of 112,
OPEN 11 instead of 49, the GETATTR after PUTFH 1 instead of 32 to 41.
PUTFH takes 56 to 66 µs, most of it `NamesUp`: the third item would take
that.

The bench's browsing scenarios, 27 of 27 (`20261201-015935-speed`, UTC),
against `20261130-212936-speed`, and the tree walks again
(`20261201-021240-speed`):

| Measure | Before | Now |
| --- | --- | --- |
| NFS 3, 10,000 files | 0.79 s | 0.56 s |
| NFS 4.1 and 4.2, 10,000 files | 0.54 s | 0.43 and 0.45 s |
| NFS 4.2, the tree: `find`, `ls -lR`, `rsync --dry-run` | 0.69, 0.89, 0.77 s | 0.58 to 0.73, 0.78 to 0.87, 0.74 to 0.76 s |
| NFS 3, the tree | 0.69 to 0.92 s | 0.77 to 1.09 s |

TritonDrive's own node had started with Docker Desktop just before the
first run, and the scenarios this change does not touch were slower in it
too (S3's and the web application's second thumbnail reads by a quarter);
NFS 3's tree came back to 0.77 to 0.85 s in the second. The SMB tree walk
took 13.1 to 15.2 s across the two, against 12 to 13 the day before and 15
to 17 the day before that; in the SMB tests, 20 folders of 1,000 files
walked in 2.1 to 3.2 s, as before the change (2.3 to 2.8). Checks: `make
check` (36 packages, with the race detector), the FUSE, SMB and NFS tests,
smoke 15 of 15.

## SMB: the tree walk

An experiment in the SMB tests, the Linux client mounted as the bench
mounts it (SMB 3.1.1, encrypted), 20 folders of 1,000 files: `find` and
`ls -lR` took 2.3 to 2.8 s, 115 to 140 µs a file, as on the bench --
and smbclient's `recurse; ls` 2.4 s. The client asked nothing about single
files: 162 QUERY_DIRECTORYs, 35 CREATEs, 14 QUERY_INFOs.

| Samba listing the 20,000 files to the Linux client | A file | smbd's CPU | The mount's CPU |
| --- | --- | --- | --- |
| A local folder, without VFS modules | 10 to 12 µs | 6 to 8 µs | -- |
| A local folder, with the shares' VFS modules | 12 to 13 µs | 8 to 9 µs | -- |
| The FUSE mount | 106 to 130 µs | 33 to 41 µs | 34 to 39 µs |
| The FUSE mount alone, `ls -lR` without Samba | 79 to 85 µs | -- | 27 to 28 µs |

go-fuse's request log: for each file of a listing, Samba's core asks the
mount for `user.DOSATTRIB` (none is stored, so "no data") and lists its
attributes; lookups and attributes come in READDIRPLUS batches. Neither
request comes from a VFS module, nor goes with `ea support = no`;
`smbd async dosmode` changed nothing. Each is answered from the listed
folder, yet takes 38 to 52 µs -- and 6 to 7 µs with everything pinned to
one CPU. Waking the mount's reader and then smbd on other CPUs of the WSL2
VM is most of the cost. Nothing was changed: what remains is reading
`/dev/fuse` without sleeping between a busy client's requests (a fork of
go-fuse, its gain to be measured first), or not storing DOS attributes,
which ADR-0024 keeps.

## Left

- PUTFH and every first operation on a handle still find its path, 30 to
  50 µs: keeping inodes' paths until a name above them changes would leave
  one read.
- The Linux SMB client's tree walk, bound by FUSE round trips on the bench
  machine.
