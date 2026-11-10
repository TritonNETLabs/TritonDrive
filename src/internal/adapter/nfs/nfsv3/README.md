# nfsv3: a fork of go-nfs

This package is [github.com/willscott/go-nfs](https://github.com/willscott/go-nfs)
v0.0.4 (Apache License 2.0, see `LICENSE`), copied in and changed for
TritonDrive's NFS shares (ADR-0020). The adapter around it is the parent
package, `adapter/nfs`.

Changes from upstream:

- **Access on every request.** Each request's context carries the client's
  address (`ClientAddr`) and its AUTH_UNIX credential (`Cred`), and
  `Handler.FromHandle` takes that context, so the handler checks access
  for every request, not only at MOUNT. An `*NFSStatusError` from
  `FromHandle` is sent as it is (`handleError`).
- **Unstable writes and COMMIT.** Upstream opens, writes and closes the
  file for every WRITE and always replies FILE_SYNC. A handler that
  implements `FileIO` keeps files open: unstable WRITEs stay in memory
  until COMMIT, which the reply says (the client resends them if the server
  restarts, since the write verifier changes), and READs share an open
  file, so it reads ahead.
- **Bounded requests.** READ returns at most 1 MiB (`MaxRead`, also what
  FSINFO advertises, down from 1 GiB) and an RPC record over
  `maxRequest` closes the connection before anything is allocated for it.
  READ's end-of-file flag is computed after the size is capped.
- **RENAME across filesystems** is decided by `SameFS` and fails with
  NFS3ERR_XDEV, not by `reflect.DeepEqual`.
- **Connections** close on any read error (upstream leaked them) and when
  the server's context ends.
- **A connection's requests at once** (ADR-0055). Upstream read a
  request's arguments off the connection as its handler ran, so each
  request ended before the next was read. The whole record is now read
  first, into a pooled buffer; NFS requests are handled at once, at most
  `maxInflight` (128) per connection, and answered as each ends. MOUNT
  and `Programs` (the lock manager) stay one at a time, in order. A reply
  not sent within `writeTimeout` (2 minutes), or any failure to send one,
  closes the connection and ends the requests waiting (upstream left them
  waiting). `Server.Track` counts connections and requests, for a caller
  that waits for them. WRITE replies carry no attributes from before the
  write, as Linux's own server's.
- **Attributes.** `FileInfo` replaces the `file` subpackage, which read
  attributes from the host's stat; the mode carries only permission bits.
- **Exclusive CREATE** (O_EXCL: `mktemp`, lock files) works: it creates
  the file only if the name is free. Upstream refused it. The verifier is
  not kept, so a retransmitted CREATE whose reply was lost gets
  NFS3ERR_EXIST.
- **Errors keep their meaning** (`statusOf`): a directory that is not
  empty is NFS3ERR_NOTEMPTY, a full volume NFS3ERR_NOSPC, and so on, where
  upstream sent NFS3ERR_IO or NFS3ERR_ACCES; write errors may carry their
  NFS status. Errnos are matched before `os.ErrExist`, which ENOTEMPTY
  also matches.
- **Links.** FSINFO asks the filesystem which kinds of link it keeps
  (`SupportsLinks() (hard, symbolic bool)`): every `billy.Filesystem` has
  the symlink methods, so upstream always advertised both. A failed SYMLINK
  keeps its error's meaning, like CREATE and MKDIR. LINK is rewritten:
  upstream read its arguments as SYMLINK's (a file handle and a directory
  operation, RFC 1813) and could not work; it now calls a `Linker`, refuses
  links across filesystems (`SameFS`, NFS3ERR_XDEV) and read-only ones, and
  replies with the file's attributes and the directory's wcc data.
- **A refused MOUNT** no longer asks for a root handle of the filesystem
  it does not have, and a panic in a request handler fails that request,
  not the server. Failed requests are logged at debug level.
- **AUTH_UNIX credentials** are parsed with their padding. Note that
  `xdr.ReadOpaque` does not skip XDR padding: the handler's file handles
  must be a multiple of four bytes long (the adapter's are 20 or 28).
- **Other programs on the port** (`Server.Programs`): a call to a program
  number in the map is passed its version, procedure and arguments, with
  the caller's credentials in the context, and answered with its accept
  status and reply (`response.accepted`). The adapter serves the lock
  manager and the status monitor this way (ADR-0030). Upstream answered
  every program but NFS and MOUNT with PROC_UNAVAIL, and logged an error.
- **Directory listings in pages** (ADR-0039). Upstream listed the whole
  directory, sorted and hashed it for every READDIR and READDIRPLUS page,
  and counted 512 bytes for each entry against the client's limit, with
  FSINFO's preferred directory read at 8 KiB: Linux's client read 10,000
  files 15 at a time, in 668 pages of 18 ms each. A page now starts at its
  cookie, holds as many entries as the client's limits allow, counted as
  they are encoded (`dircount` too), and FSINFO prefers 64 KiB (`DirPref`;
  Linux's client reads no more than that anyway). A `CachingHandler` keeps
  the listing while the client pages through it; its methods take the
  filesystem `FromHandle` returned, so a listing is kept for whoever read
  it, and the verifier stays upstream's hash of the names, so a listing
  read again unchanged keeps it and the client carries on. A page that
  fits no entry is NFS3ERR_TOOSMALL. A listing's first READDIRPLUS reply
  holds at most 19 entries, "." and ".." among them (`FirstPagePlus`): a
  fuller one ends Linux's first getdents call after 19, and the client
  reads the rest of the directory with READDIR, which carries no file
  types, so `find` then looks up every file. An `EntryHandler` makes
  READDIRPLUS's handles from the listing, where `ToHandle` looked each
  entry up by its path.
- The package is renamed `nfsv3`; upstream's tests, helpers and examples
  are left out (the adapter's tests cover what is used).
