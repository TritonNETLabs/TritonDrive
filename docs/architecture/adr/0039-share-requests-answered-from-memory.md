# ADR-0039: Share requests answered from memory

**Status:** Accepted — 2026-11-30. Amends ADR-0020: the control plane keeps
its answers to share requests until anything changes, and the SMB mount
answers the requests that follow a listing from the listing, and an NFS
client's listing is read once, not once for each page, its first page short
enough for Linux's client to read the rest with attributes (amended
2026-12-01, for NFSv4 too), and an NFS request finds a handle's path once,
then reads entries by id (amended 2026-12-01); and ADR-0016: hot queries
keep every parameter in a term the plan looks up by.

## Context

Listing a folder of 10,000 files took 27 s over the Linux SMB client, against
1.9 s over NFS 4 (`2026-11-29-speed-fixes.md`). Samba makes three requests
of the FUSE mount for each file of a listing -- a lookup and two extended
attribute reads -- and each request did all of ADR-0020's checks again:

- Who the caller is and what they may reach (`Users.SMBUser`,
  `Users.Grants`): a read transaction on the system database, then opening
  each granted share's volume.
- Where the node's file is now (`Volume.PathIn`): the inode, its names, and
  the inode of every folder above it, one query each.
- Then the request itself, by path: every folder of the path looked up
  again.

In the SMB tests' listing (smbclient, 10,000 files, the grants in memory),
the mount spent 105 µs a request finding a path, two thirds of its time.
26% of the CPU went to SQLite re-preparing the inode query
(`sqlite3Reprepare`): it was prepared once, as ADR-0016 has it, and
re-prepared all the same. SQLite 3.54 weighs a parameter in a term the plan
does not look up by as a possible true or false, and re-prepares the
statement whenever the parameter is next bound to 0 or 1 after another
value, or the other way round. The first volume's root is inode 1, and
finding a path reads the root after its folders.

The Linux client does more. It reads a folder for longer than its
one-second attribute cache, then looks at every file again, and Samba makes
eight requests of the mount for each: four reads of `user.DOSATTRIB`, two
lists of the attributes, two lookups.

NFS 3 listed 10,000 files in 11.5 s, NFS 4 in 1.3. The NFSv3 server, a
fork of go-nfs, read a directory again for every page of its listing --
listing, sorting and hashing every entry -- and counted 512 bytes an entry
against the client's limit, with 8 KiB its preferred directory read: Linux's
client read 10,000 files in 668 pages of 15 entries, 18 ms each.

With that fixed, `find` walked the bench's tree of 100,000 files over NFS
4.2 in 27.5 s, against 1.7 s for `ls -lR`. Linux's client (6.6) read all but
the first page of each folder without attributes, which before Linux 6.8
include no file types, and `find` then looked up every file, 250 µs each.
The NFSv4 server, a fork of tailscale/nfsv4, also read a folder again for
every page: 1.8 ms a page for 1,000 entries, 22 ms for 10,000.

Then each NFS request found its handle's path from the inode up
(`NamesUp`) and walked it down again from the share's folder, a read a
folder, for every path it touched. Over NFS 4.2, a lookup of a file four
folders down took the server 135 µs of a 256 µs round trip: PUTFH found the
folder's path and walked it (84 µs), and LOOKUP did both again and walked
on to the file (51 µs). A GETATTR after PUTFH asked for the attributes
again (31 to 41 µs), as Linux's asks for more than PUTFH fetched; ACCESS
took 112 µs. NFSv3's LOOKUP walked paths five times.

## Decision

- **The control plane keeps its answers to share requests until anything
  changes** (`server.accessCache`): who a Unix user id acts for, a user's
  grants with their volumes opened, a share's grant for Samba's own
  lookups, an NFS client's grants. Any change empties it: every write to
  the system database (`Server.update`, and the merge of an imported
  pool's), the pool's filesystem opening or closing, a volume made, changed
  or deleted. A lookup made while a change was being made is not kept, so a
  request made after a change returns is answered as things are now:
  ADR-0020's "at once" holds. Adapters still ask on every request; the
  answer costs a lookup in memory.
- **The SMB mount answers the requests that follow a listing from the
  listing.** Listing a folder reads, in the same reads, each entry's
  extended attributes and the reader's rights on it (`vfs.Folder`, from
  `Volume.ReadFolder`). The mount keeps the folder (`fuse.folders`) for
  whoever read it -- the share's grant as it stood, its volume by what it
  shows (`Volume.Ident`: the control plane opens a grant's volume anew each
  time it reads the grants), and its actor -- and
  answers lookups in it and its entries' attribute reads and lists as
  `Stat`, `GetXattr` and `ListXattrs` would. Grants are still checked on
  every request. A folder is dropped at the first change the volume tells
  of that may make its answers wrong (`Folder.Spoiled`): an entry made,
  removed or renamed, any change to an entry or the folder, and any change
  to a folder above it. The volume tells of every change before the call
  that makes it returns, the mount's own included (AGENTS.md rule 23), so a
  request after a change never gets the folder as it was. A read that a
  change overtook is not kept. ACLs and names typed in another case are
  read from the volume, as before. Without the volumes' changes
  (`Config.Changes`) nothing is kept.
  - Folders are kept until a change, not for the kernel's one second
    (`CacheFor`): the Linux client looks at the files of a large folder for
    several seconds after reading it. Kept for one second, its listing of
    10,000 files took 10.4 s in the SMB tests; kept until a change, 6.1 s.
  - The 64 most recently used folders are kept, up to 100,000 entries in
    all, each until unused for 30 s.
- **An NFS listing is read once.** The handler keeps a directory's
  listing while a client pages through it (`adapter/nfs/listings.go`), for
  whoever read it: over NFSv3 through `nfsv3.CachingHandler`, under its
  cookie verifier; over NFSv4 in `fs4.listing`. NFSv3's verifier stays a
  hash of the names, so a listing read again unchanged -- after it was
  dropped -- keeps it, and the client carries on. NFSv4's cookies are the
  entries' ids, so a page goes on from its cookie whether or not the
  listing was still kept. A client paging through a directory sees it as
  it was on the first page; its next listing reads it again. NFSv3's pages
  start at their cookie, and their entries are counted as they are
  encoded; READDIRPLUS handles are made from the listing, not by looking
  each entry up; FSINFO prefers 64 KiB directory reads. The 64 most
  recently used listings are kept, up to 200,000 entries in all, each until
  unused for 10 s.
- **A listing's first page with attributes is short:** at most 19 entries
  in NFSv3's first READDIRPLUS reply, "." and ".." among them
  (`nfsv3.FirstPagePlus`), and 17 in an NFSv4 READDIR that asks for the
  entries' handles (`nfsv4.FirstPageWithHandles`), to which Linux's client
  adds "." and "..". Linux's client (`nfs_do_filldir`) ends a listing's
  first getdents call after 19 entries if its first reply holds more, and
  its later calls ask for attributes only once the process has looked
  entries up, which `find` does not. Without attributes, NFSv3's READDIR
  gives no file types, nor did NFSv4's before Linux 6.8, so `find` looked
  up every file. Pages after the first are as full as the client allows.
  - Over 20 folders of 1,000 files over NFS 4.2, `find` took 0.32 s with a
    first page of 17 entries, and 4.9 to 5.0 s with none or one of 18.
  - This replaces the day before's READDIRPLUS replies filled to half of
    what the client asks: they kept the first reply short only because
    Linux's client first asks for 4 KiB. A client with 64 KiB memory pages
    first asks for 64 KiB.
- **A file's paths are found in one read** (`meta.Store.NamesUp`): a
  recursive query walks up from each of the inode's names to the volume's
  root. `Volume.PathIn`, `PathsOf` and `PathOf` use it for the live volume;
  a snapshot's view, the view's root, an entry without names, and a name the
  view's root is not above walk up as before, which says why.
- **An NFS request finds a handle's path once, and reads entries by id.**
  The volume reads an entry by its id (`Volume.StatID`), a name in a
  folder by the folder's id (`StatAt`) and an actor's rights by id
  (`AccessID`), as `Stat` and `Access` do by path, in one read. A request
  keeps what it found (`shareFS.ids`): where each path it found is -- its
  handles' entries, and the names it looked up in their folders -- and
  reads entries again by id, so attributes are never kept and its own
  writes show. An NFSv4 COMPOUND keeps its handles for all its operations
  (`handles4`, in the fork's `Request.FSData`): LOOKUP, OPEN, ACCESS and
  READ use what PUTFH found. Either forgets it all when the request changes
  names. `PathIn` passes over paths in the upload area, which a path walk
  used to refuse. Grants are still checked on every request: once a
  COMPOUND, as before for a COMPOUND's first operation.
  - Only where entries are is kept, not their attributes: a request's
    writes, NFSv3's commits behind the open files, and other clients'
    changes show at the next read. Kept for a request only, it needs no
    word of changes; another client's rename during a COMPOUND is seen at
    the next, as a rename between finding a path and walking it was.
- **A GETATTR reuses what PUTFH, LOOKUP or OPEN fetched.** fs4's GetAttr
  returns every attribute but the ACL whatever it is asked for, and says so
  (`nfsv4.AttrOmitter`); the fork then counts what an operation fetched as
  all of those. Upstream reused PUTFH's attributes only for the basic ones,
  so Linux's GETATTR, which asks for space_used, rawdev and
  mounted_on_fileid besides, fetched them all again; and it took LOOKUP's
  for every attribute, ACLs included, which LOOKUP never returns.
- **Hot queries keep every parameter in a term the plan looks up by.** The
  inode query (`getSQL`) finds the inode's first name with subqueries
  instead of a join, so its one parameter is the inode's id, which the plan
  looks up by. The name lookup was already written so, for the same cause
  unexplained then ("four times slower when lookups alternated between
  directories").

## Consequences

- In the SMB tests, 10,000 files list in 1.2 to 1.4 s over smbclient,
  against 5.6 to 6.4 s, and in 6.1 s over the Linux client, against 13.1 to
  14.0 s with the first three decisions alone. The mount answers a listed
  file's requests in 2 to 5 µs; Samba, cifs and the kernel take the rest.
  On the bench, 10,000 files list in 1.2 s over smbclient, against 8.0 s
  before, and in 6.7 s over the Linux client, against 27.0 s; a tree of
  100,000 files is walked over it in 15 to 17 s, against 92
  (`docs/history/2026-11-30-smb-listing.md`).
- The Linux SMB client still takes five times as long as smbclient, almost
  all of it outside the mount: the client asks Samba about each file again.
- In the NFS tests, NFS 3 lists 10,000 files in 0.6 s, against 14.6 s
  (NFS 4.2: 1.1 s), and `find` and `ls -lR` walk 20 folders of 1,000 files
  in 0.15 s, against 3.1 and 3.2 s. On the bench, NFS 3 lists 10,000 files
  in 0.73 s instead of 15.3, and walks a tree of 100,000 in 0.8 to 0.9 s
  instead of 18.
- On the bench, NFS 4.2's `find` walks the tree of 100,000 files in 0.69 s
  instead of 27.5, `ls -lR` and `rsync --dry-run` in 0.77 to 0.89 s
  instead of 1.7; NFS 4.1 and 4.2 list 10,000 files in 0.54 s instead of
  1.25 (`docs/history/2026-12-01-nfs4-find.md`). NFS 3 is as fast as
  before.
- With the short first page, listing a folder of more than 17 entries
  with attributes can take one request more, for every client.
- In the NFS tests, with Linux's client and 2,000 files four folders down,
  `stat` by name takes 210 µs a file instead of 303 over NFS 4.2, and 209
  instead of 332 over NFS 3; `cat` of each 716 µs instead of 1,019 over
  NFS 4.2; with `actimeo=0`, a first `stat` 476 µs instead of 847 and a
  second 523 instead of 640. The server takes 13 µs for LOOKUP instead of
  51, 16 for ACCESS instead of 112, 1 for the GETATTR after PUTFH instead of
  32 to 41. PUTFH still takes 56 to 66 µs, most of it finding the handle's
  path; the rest of a round trip, about 120 µs, is the client's and the
  network's (`docs/history/2026-12-01-nfs-lookups.md`). On the bench, NFS 3
  lists 10,000 files in 0.56 s instead of 0.79, NFS 4.1 and 4.2 in 0.43
  to 0.45 s instead of 0.54, and NFS 4.2 walks the tree of 100,000 files
  in 0.58 to 0.78 s; the rest within the runs' spread.
- A path costs one read: 31 µs a request instead of 105 for the requests a
  folder cannot answer. Reading the inode alternately with the root went
  from 18.7 µs to 4.2; `NamesUp` takes 7.5 µs where walking up a
  three-folder path took 17.4.
- The caches live in the node's memory. Nodes sharing a server database
  (ADR-0016's later multi-node file system) would have to tell each other
  of their changes.
- Writes that change nothing a share asks empty the control plane's cache
  too: lock records (batched, at most every 200 ms) and the daily traffic
  (every minute). A user's answers are then read again at most that often,
  instead of on every request. Any change in a folder drops it, so a folder
  being written to is read from the volume, as before.
- A volume changed behind the control plane's back -- through `vfs.FS`
  directly, as only tests do -- is not seen until the next change.
- Tests: `TestAccessCache`, `TestShareAccessChangesAtOnce` (each kind of
  change reaches the next request), the store conformance suite's
  `NamesUp`, `TestFolderAnswersAsTheVolume` (a folder answers as the volume
  does, for readers with different rights), `TestFolderSpoiled` (which
  changes spoil a folder), `TestListedFolders` (through the mount: other
  protocols' changes and its own, a folder above moved out of the share, a
  revoked grant, and readers kept apart). Without the change hook in
  `Server.update`, `TestShareAccessChangesAtOnce` and `TestNFSShares` fail;
  without the folders' drop on a change, without folders above spoiling
  them, or with readers' folders shared, `TestListedFolders` fails.
  `TestListingInPages` lists 1,500 names of many lengths in pages of
  several sizes, each within the client's limit, and
  `TestListingVerifiers` checks another directory's verifier, a change
  after the first page, a listing no longer kept, and listings kept apart
  by reader; starting a page one entry late, or sharing listings between
  readers, fails them. `TestNFSv4ListingInPages` does as much over NFSv4,
  and a page after a listing was dropped; reading the folder again for
  every page, or sharing listings between readers, fails it.
  `TestListingFirstPagePlus` and `nfsv4.TestReadDirFirstPageWithHandles`
  check the short first page; `TestKernelFindNFS3` and
  `TestKernelFindNFSv42` run Linux's `find` over a folder of 500 files and
  count the client's lookups: with a first page one entry longer, it looks
  483 files up, over either version (Linux 6.6). `vfs.TestStatByID` checks
  `StatID`, `StatAt` and `AccessID` against `Stat` and `Access` for readers
  with different rights, live and in a snapshot's view, and their
  failures; `TestUploadAreaHidden`, that no handle reaches the upload area.
  `TestNFSv4ReadsByID` and `TestNFSv3ReadsByID` count the store's reads of
  a lookup, a check again and a read of an open file: the same six folders
  down as at the top, with the handle's path found once a request;
  `TestNFSv4NamesChangedInACompound` renames onto a name the COMPOUND
  looked up, and `TestShareFSForgetsNames` removes and renames within a
  request; `nfsv4.TestAttrOmitter` counts GetAttr's calls. Finding a path
  for each operation, walking paths, keeping what was found across a
  rename or removal, keeping a file in another volume or in the upload
  area, or counting LOOKUP's attributes as holding the ACL, each fails one
  of them.
