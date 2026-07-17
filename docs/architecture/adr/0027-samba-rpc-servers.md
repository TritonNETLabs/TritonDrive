# ADR-0027: Samba's RPC servers

**Status:** Accepted — 2026-11-28. Amends ADR-0020: tritond runs Samba's
RPC servers as well as smbd; and ADR-0026, whose name lookups could not be
checked. Amended by ADR-0028: the directory above the ncalrpc directory,
and the lock directory, are 0755 too -- smbd processes of different users
must see each other there; the files in them stay root's.

## Context

SMB clients use more of Samba than its files. Explorer and `smbclient -L`
list a server's shares through the srvsvc RPC pipe; Windows' Security tab
and object picker turn SIDs into names and names into SIDs through lsarpc
and samr (ADR-0026). Since Samba 4.16 these pipes are served by
samba-dcerpcd, which smbd starts on demand (`rpc start on demand helpers`,
on by default). samba-dcerpcd runs every RPC server program (`rpcd_*`)
with `--list-interfaces`, all at once; as each answers, it binds that
server's sockets; once all have, it serves.

None of it worked in TritonDrive's Samba containers, on Samba 4.17 and
4.22 alike: share lists came back empty and name lookups failed
(`NT_STATUS_OBJECT_NAME_NOT_FOUND`). There were two causes.

- **The ncalrpc directory.** samba-dcerpcd refuses an `ncalrpc dir` whose
  mode is not 0755, and with it every server. `adapter/smb` made it 0700.
- **Interrupted binds.** Docker Desktop (WSL 2) installs a seccomp
  user-notification filter in every container -- with `seccomp=unconfined`
  and `--privileged` too -- that holds each `bind()` about 10 ms while
  something outside the container looks at it, waiting in
  `seccomp_do_user_notification`. A signal arriving meanwhile ends the call
  with `EINTR`. samba-dcerpcd handles SIGCHLD without `SA_RESTART`, does
  not retry the bind, and receives SIGCHLD exactly then: the other
  `rpcd_*` programs exit while each server's sockets are bound. A server
  with one failed bind is dropped with all its pipes, and if it was the
  last to answer, samba-dcerpcd never reports ready at all. Run by hand
  with all its servers, or with only two or three of them, samba-dcerpcd
  bound every server in none of 30 starts, so restarting it until it does
  is no answer. On a plain Linux host binding a Unix socket never
  waits where a signal can interrupt it, so this cause should not show
  there; it could not be checked on one.

## Decision

- **tritond runs the RPC servers**, as it runs smbd (ADR-0020). smb.conf
  says `rpc start on demand helpers = no`, and `adapter/smb` starts **one
  samba-dcerpcd per server**, each with a pid directory of its own:
  `rpcd_classic` (srvsvc, wkssvc), `rpcd_lsad` (lsarpc, samr) and
  `rpcd_winreg`, without which rpcd_classic's workers stop as they start.
  A samba-dcerpcd with one server has waited for its only
  `--list-interfaces` run to end before it binds anything, so no SIGCHLD is
  due while it does.
- **Started means serving.** samba-dcerpcd says when it is ready
  (`--ready-signal-fd`); then each of the server's pipes must take a
  connection. A server that does not get there within 30 seconds, or that
  stops, is stopped and started again like smbd: after a second, the
  pause doubling to 30. The RPC servers start before smbd; one that does
  not start is logged and tried again, and does not keep SMB from
  starting.
- The other servers are not run: spoolss (printing is off), mdssvc
  (Spotlight), fsrvp (shadow copies for remote backup software) and
  epmapper (RPC over TCP, port 135).
- The ncalrpc directory is 0755; the directory above it, root's and 0700,
  keeps everyone else out.
- Reloads signal smbd only: samba-dcerpcd stops on SIGHUP. The share list
  srvsvc gives keeps up with smb.conf without it.

## Consequences

- Explorer and `smbclient -L` list the shares a user may use, and no
  others (`access based share enum`). Windows shows names in the Security
  tab and finds users and groups by name: a user is
  `TRITONDRIVE\td-<name>`, with the SID ACLs carry (the machine's domain,
  RID 2 × user id + 1000), and a group `Unix Group\tdg-<name>`
  (S-1-22-2-group id).
- Three samba-dcerpcd processes run all the time, each starting workers of
  its own, instead of one started on the first request. samba-dcerpcd
  logs to tritond's log; its workers, which it starts without
  `--debug-stdout`, to Samba's own files (`/var/log/samba/log.rpcd_*`).
- `smb.TestSMBShareListAndNames` covers share lists, a share added later,
  names and SIDs both ways, and a server started again after it is
  killed. It fails with the three servers in one samba-dcerpcd (`EINTR`)
  and with a 0700 ncalrpc directory.
- Should Samba retry interrupted binds, or bind after all its
  `--list-interfaces` runs have ended, one samba-dcerpcd would do again;
  nothing else depends on there being three.
