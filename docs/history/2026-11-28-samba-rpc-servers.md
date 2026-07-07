# 2026-11-28 — Samba's RPC servers

Owners and ACLs left one thing unchecked: Windows' name lookups. Samba's
RPC services never started in the Samba containers, so `rpcclient
lookupnames` failed and `smbclient -L` listed no shares. This session found
why and made them start. ADR-0027 records the result.

## What was found

- **Not Go, not tmpfs, not the container's seccomp profile.** Plain smbd
  in the `shares` image, with no tritond, failed the same way.
- **Docker Desktop holds every `bind()`.** A seccomp user-notification
  filter Docker Desktop puts on every container (still there with
  `seccomp=unconfined` and `--privileged`: `Seccomp_filters: 2`) keeps
  each `bind()` about 10 ms in `seccomp_do_user_notification`. A test
  program binding Unix sockets saw `EINTR` on every bind once a timer
  signal without `SA_RESTART` was running.
- **samba-dcerpcd interrupts itself.** It runs all `rpcd_*` programs with
  `--list-interfaces` at once and binds each server's sockets as it
  answers; the others' SIGCHLD (handled without `SA_RESTART`) lands
  during those binds. strace showed `bind(...) = ? ERESTARTSYS` followed
  by SIGCHLD. A server with a failed bind is dropped whole, and
  samba-dcerpcd never reports ready if that server answered last.
- **And the ncalrpc directory was 0700.** samba-dcerpcd refuses anything
  but 0755, so in TritonDrive every server failed even where binds work.
- **Restarting is no fix:** samba-dcerpcd with all its servers, or two or
  three, bound them all in 0 of 30 starts. With one server it did in 30
  of 30: its only helper has ended, and been waited for, before it binds.
- **rpcd_classic needs winreg**: its workers open the winreg pipe as they
  start (svcctl) and exit without it, so srvsvc timed out until
  rpcd_winreg ran too.
- **samba-dcerpcd dies on SIGHUP**, and needs none: the share list srvsvc
  gives followed smb.conf as smbd reloaded.

## What was done

- `adapter/smb` runs rpcd_winreg, rpcd_classic and rpcd_lsad, each in a
  samba-dcerpcd of its own (own pid directory, `--ready-signal-fd`), checks
  that their pipes take connections, and restarts them like smbd;
  `rpc start on demand helpers = no`; the ncalrpc directory is 0755. smbd
  and the RPC servers share one supervisor (`daemon`, `process`).
- `smb.TestSMBShareListAndNames`: share lists per user and after a change,
  names and SIDs both ways for a user and a group, a killed server started
  again. It fails on the adapter as it was, and with the three servers in
  one samba-dcerpcd.

## Checked

- `make check`; the `shares` service; the new test with the ACL and
  refusal tests under `-race -count=5 -cpu=1,2,8`.
- The `runtime-smb` image, run as CI's smoke test runs it (tmpfs run
  directory): three samba-dcerpcd and smbd running, the winreg, srvsvc,
  wkssvc, lsarpc and samr pipes listening.
- Not checked: a plain Linux host (Docker Desktop's filter is inherited by
  everything it starts), and Windows' own Security tab and object picker.
  CI's `shares` job runs the new test on GitHub's Ubuntu runners.
