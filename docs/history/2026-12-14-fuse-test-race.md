# 2026-12-14 — A FUSE test that raced the mount's drops

The push of 2026-12-13 did not release: *Test and release* failed in the
FUSE, SMB and NFS job, at `TestOnlyCachedFilesWaitForTheirDrop` ("a file
the mount read does not count as cached"). It was a race in the test, not
a fault in the mount, and the first failure of the test since it was
written in August.

## What happened

The test changes `hello.txt` over WebDAV, reads it through the mount, and
checks that the mount now counts the file as one the kernel may hold pages
of. The mount drops what the kernel cached of other protocols' changes on
a goroutine of its own, and a change to a file the kernel holds nothing of
does not wait for its drop. On the runner the drop of that first change ran
just after the read had marked the file and before the test looked: the
drop cleared the mark and the kernel's pages together, as it is meant to.

It was reproduced by making the drop wait for the read's mark before it
ran: the old test then failed every time with the runner's message.

## What changed

Only the test (`fuse/locks_test.go`):

- it reads until a read comes after that drop, for up to 5 seconds;
- its `DropWait` is 10 seconds, so a slow runner cannot end the second
  change's wait before its drop and fail the check after it.

## Tests

With the drop forced to land just after the read, the new test passed 5
runs out of 5 (the old one failed 3 out of 3). Without it, 20 runs passed,
and so did the FUSE, SMB and NFS tests with `-race`, as the job runs them.
