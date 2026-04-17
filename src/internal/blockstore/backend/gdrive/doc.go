// Package gdrive implements a backend.Backend over a single Google Drive
// account, using the official Drive v3 client.
//
// Provider-specific concerns that belong here and nowhere else: OAuth token
// refresh, resumable uploads, and per-account request pacing. Drive enforces a
// per-user request quota rather than a bandwidth cap, so the rate limiter here
// is what keeps small-object workloads alive.
package gdrive
