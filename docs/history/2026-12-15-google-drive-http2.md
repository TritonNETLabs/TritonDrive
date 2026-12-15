# 2026-12-15: Google Drive accounts connect again

## What went wrong

The release of the S3 pieces (`c681ad3`) stopped at the end-to-end smoke
bench: TritonDrive couldn't add a Google Drive account. The bench's stand-in
for Google logged a "bogus greeting" when TritonDrive asked for a sign-in
token.

Since each account got connections of its own (ADR-0069), `Connections`
makes them by copying Go's default transport. Google Drive's are kept to
HTTP/1.1, as rclone's are. But the copy kept the default transport's offer
of HTTP/2 in the TLS handshake. A server that speaks HTTP/2 takes the
offer, and was then sent HTTP/1.1, so every request failed. Google's own
servers speak HTTP/2, so real Google Drive accounts would have failed too.
OneDrive's connections use HTTP/2 and were fine.

The unit tests missed it because their test servers don't speak HTTP/2.
The bench's stand-in does, so it stopped the release before anyone got it.

## What changed

- Connections kept to HTTP/1.1 offer only HTTP/1.1 in the handshake.
- `TestConnections` sends a request through each kind of connection to a
  test server that speaks HTTP/2, and checks which version arrives. Without
  the fix it fails the way the bench did.

## A test that failed under load

The full run after the fix found `TestSavesWaitForTheClouds` failing about
3 times in 1,000 with the machine busy, and never on its own. It starts a
sync in the background, waits 50 ms, and opens a second handle that should
see the sync's writes. Other handles see writes only once a sync commits
them, and on a busy machine the commit could come after the 50 ms, so the
second handle saw an empty file. It now waits for the save to begin, which
comes after the commit. Two other checks in `saves_test.go` counted the
saves begun right after the same 50 ms and now wait the same way. The
product was fine.
