# ADR-0061: Public links

**Status:** Accepted — 2026-12-09. Links that let anyone who has them see
a file or a folder, without an account: off until an administrator turns
them on.

## Context

Sharing a file with someone who has no account means making them a user
and a share, or sending the file another way. Other file browsers make a
link instead. A link is a door to the NAS from the internet, so it must
be off by default, show no more than its maker may see, and be easy to
take back.

## Decision

**A link names an entry of a volume by its inode and opens it, read-only,
as the person who made it. Links are off until an administrator turns
them on; users make them only on shares that allow it.**

- **Turning them on.** *Settings → Public links* turns links on for the
  node; off, every link stops working and none can be made, but they
  are kept. Administrators may then make links anywhere. A share's
  *Let users make public links* switch, off by default, lets its users
  make them in it; turned off, the share's links stop working too, and
  are kept.
- **What a link opens.** A file: its preview and *Download*. A folder:
  its files and folders, browsed, previewed, downloaded one by one or as
  a zip. Nothing can be changed through a link. Previews follow
  ADR-0060's rules: only safe types inline, with `nosniff`.
- **Whose eyes.** A link reads as its maker, with their rights at the
  moment it is opened, inside the share it was made in, if any. If the
  maker loses access, is deleted, or the share goes, the link shows
  nothing.
- **What it follows.** The link holds the volume and the inode, so it
  follows the entry through renames and moves. While the entry is in
  the trash, or once it is gone, the link says it no longer exists. On a
  locked private volume it says it isn't available now.
- **Protection.** Each link has a random code of 128 bits, in its address
  `/l/{code}`. It may have a password: hashed like users' passwords, and
  a wrong one counts towards sign-in protection (ADR-0057), so guessing
  blocks the address. Opening one with a password sets a cookie for that
  link only, for 12 hours. Links expire after 30 days unless the maker
  picks another date or *never*.
- **The code is kept sealed** like the node's other secrets, so the maker
  can copy the link again. Without the node unlocked, links don't open.
- **Who sees links.** Everyone sees the links they made, on the entry's
  menu and in a list; each says how often it was downloaded and when it
  was last used. Administrators see every link on *Public links*, under
  *Sharing*, and remove any.
- **The activity log** (ADR-0059) records making, changing and removing
  links, and turning them on or off. Opening a link isn't recorded.
- **Where they live.** In the node's database (migration 17). A pool
  import leaves them behind, like S3 keys.

## Consequences

- With links on, files can leave the NAS without an account. Turning
  links off in Settings stops all of them at once.
- The address people use is the public URL (`TD_PUBLIC_URL`); without
  one, the browser's address. A link is only useful if that address
  reaches the node from where it is opened.
- Links don't let people upload. That needs limits of its own (space,
  sizes, abuse), and comes later if wanted.

## Alternatives

- **Links that carry rights of their own.** A link would keep working for
  files its maker can no longer read. Reading as the maker means a link
  never shows more than they could.
- **Links by path.** A rename would break them, and a new file at the old
  path would be shown instead.
- **Only a hash of the code.** Safer if the database leaked, but the link
  could be copied only once, when made. The node's secrets are sealed
  under its master key already.
- **On by default.** One click would put files on the internet on a node
  whose administrator never decided that.
