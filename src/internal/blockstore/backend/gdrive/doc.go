// Package gdrive implements a backend.Backend over one Google Drive account.
//
// Objects live in the account's hidden application data folder, under the
// drive.appdata OAuth scope: TritonDrive can store and read its own objects
// and cannot see anything else in the person's Drive. The space still counts
// against the account's quota, which the driver reports as usage.
//
// Credentials are an OAuth client (id and secret, from a Google Cloud "web
// application" client) and the refresh token obtained when the person signed
// in; AuthCodeURL and Exchange implement that sign-in.
//
// Provider-specific concerns live here and nowhere else: access-token
// refresh, simple versus resumable uploads, mapping object names to Drive file
// ids, and turning Drive's rate-limit and quota errors into ErrThrottled and
// ErrCapacity -- Drive enforces a per-user request quota, and the Layer 1
// retry wrapper and health tracking act on those errors.
package gdrive
