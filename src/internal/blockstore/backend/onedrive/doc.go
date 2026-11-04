// Package onedrive implements a backend.Backend over one personal OneDrive
// account, through Microsoft Graph (ADR-0053).
//
// Objects live in the app's own folder, under the Files.ReadWrite.AppFolder
// scope: TritonDrive can store and read its own objects and cannot see
// anything else in the person's OneDrive. Unlike Google Drive's, the folder
// is visible to the person, as Apps > the app's name. Its space counts
// against the account's storage, which the driver reports as usage, with
// the part in OneDrive's recycle bin.
//
// Credentials are a Microsoft app registration (its application ID and a
// client secret) and the refresh token obtained when the person signed in;
// AuthCodeURL and Exchange implement that sign-in. Microsoft replaces the
// refresh token each time it is used, and the newest must be kept: the
// driver hands each new one to backend.Config.SaveSettings.
//
// Provider-specific concerns live here and nowhere else:
//
//   - Objects are spread over 256 folders by a hash of their name, so no
//     folder holds more than a share of them, under names OneDrive takes
//     as they are and cannot confuse, as it ignores case (objectPath).
//   - Objects up to 4 MiB go up in one request, larger ones through an
//     upload session in pieces of 10 MiB, a multiple of the 320 KiB Graph
//     asks for.
//   - Reads follow the download address Graph redirects to, which takes a
//     range where Graph itself does not.
//   - Deletes are permanent where OneDrive allows it, so deleted objects
//     do not fill the account from its recycle bin; otherwise they go to
//     the recycle bin, which OneDrive empties after 30 days.
//   - Graph's throttling (429 and 503, with Retry-After) is ErrThrottled,
//     a full account ErrCapacity, a refused sign-in ErrCredentials, and a
//     refused client secret says SecretRefused, so the server can say that
//     a new secret in Settings, not a new sign-in, is the fix.
package onedrive
