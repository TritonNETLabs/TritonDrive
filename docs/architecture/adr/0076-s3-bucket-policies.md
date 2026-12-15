# ADR-0076: S3 bucket policies

**Status:** Accepted — 2026-12-15. Amends ADR-0032: buckets can have
policies, and a public bucket can be read without a key. Amends ADR-0072:
a policy can let a bucket's readers read its tags.

## Context

S3 tools and web sites set a bucket policy for two things: to narrow what
a bucket allows (no deletes, only from the office network, only over
HTTPS), and to let anyone read a bucket, such as a site's images or a
download folder. TritonDrive answered `NotImplemented`, so tools that set
a policy as part of their setup failed.

versitygw (ADR-0032) checks policies itself on every request, as S3 does:
a statement that denies wins; one that allows lets a request through,
otherwise the bucket's ACL decides. It asks the backend for the policy,
and for which users a policy's principals name. It also lets an unsigned
request through when the bucket's policy allows everyone (`"*"`) the
action.

TritonDrive already has a switch for reading without an account: public
links (ADR-0061), off until an administrator turns them on, reading as
the user who made the link.

## Decision

**A bucket's maker or an administrator sets its policy over S3.
versitygw checks it on every request. A policy can take away what a
share gives, never give more. It can let anyone read a bucket without a
key, only while an administrator has public buckets on.**

- **The calls.** `PutBucketPolicy`, `GetBucketPolicy`,
  `DeleteBucketPolicy` and `GetBucketPolicyStatus`. versitygw checks the
  document; TritonDrive keeps it with the share, up to 20 KB, as S3
  allows. Its maker and administrators change it (ADR-0072), and can
  always: S3 lets a bucket's owner change its policy whatever it says.
- **Who a policy names.** Users, as
  `arn:aws:iam::tritondrive:user/alice`; every user, as `tritondrive` or
  `arn:aws:iam::tritondrive:root`; and everyone, as `"*"`. A user who
  doesn't exist, or an access key, is refused as `MalformedPolicy`. The
  conditions versitygw knows work: the client's address
  (`aws:SourceIp`), HTTPS (`aws:SecureTransport`), the time, prefixes.
- **Taking away.** A statement that denies wins, for every user, keys and
  administrators alike, except that the bucket's maker and
  administrators can still change the policy.
- **Not giving.** TritonDrive serves each user only what their share
  gives them, so a statement that allows can't let in a user the share
  doesn't, or let a reader write. Within a share it can lift what S3's
  ACLs keep from readers: reading objects' tags (ADR-0072).
- **Public buckets.** A policy that allows everyone (`"Principal": "*"`)
  is *public*:
  - It is refused unless an administrator has turned on public buckets in
    *Settings → S3 buckets*. That switch is off at first.
  - It may allow only reads: actions starting `s3:Get` or `s3:List`.
    Anything more is refused.
  - Unsigned requests then read as the user who set the policy, with that
    user's access at the time, read-only, as public links do. If that user
    loses access to the share, the bucket can't be read without a key.
  - Turning public buckets off stops every unsigned read at once; the
    policies stay, and work again when it is turned back on.
- **The *Shares* page** says which buckets have a policy, and which are
  public. The audit log records the switch, and every policy set,
  changed or removed, with whether it is public and who public reads act
  as.

## Consequences

- Tools that set policies work, and buckets can be narrowed by user,
  action, address or HTTPS.
- A site or download folder can be served from a bucket without a key.
  Anyone who can reach the S3 port can then read what the policy allows:
  the switch, the policy and the share card say so.
- A policy alone never gives access: someone who expects a policy to let a
  colleague in must give them the share too.
- Every policy names TritonDrive users by name. Policies copied from AWS
  need their account and user ARNs changed.

## Alternatives

- **Policies that give access.** Two ways to say who may use a share --
  the share's access list and each bucket's policy -- would disagree, and
  the other protocols know only the first.
- **Public reads as the System actor, or as the bucket's maker.** The
  System actor ignores files' permissions; a bucket made on the *Shares*
  page has no maker. Whoever set the policy is accountable for it, as for
  a public link.
- **Public writes.** Anyone could fill the volume. Uploads without an
  account are better served by a share and a key of their own.
- **No switch.** One policy, set by any bucket maker, would open a bucket
  to the network. Administrators decide whether that can happen at all.

## Tests

- `s3.TestBucketPolicy`: set, read and removed by the maker; a deny for
  a user, and by address, the maker still able to remove it; principals
  that name nobody, and other buckets' resources, refused; a reader not
  able to set one; a policy letting a reader read tags, not write them;
  one allowing a user without the share giving them nothing.
- `s3.TestPublicBucket`: refused while public buckets are off; public
  writes refused; unsigned reads of what the policy allows, and nothing
  else, not other buckets, not writes or deletes; listing when allowed;
  nothing once the switch is off.
- `server.TestBucketPolicy`: who may set it, the switch, public reads as
  who set it, the audit entries, the share list's flags.
- `systemtest` `BucketPolicy`: the policy stored and carried, and by
  `Merge`.
- `httpapi.TestBucketRoutes`: the switch's route, for administrators only.
- Web: the share card's policy lines and the switch.
