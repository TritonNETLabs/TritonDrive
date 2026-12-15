// Package s3 serves the shares over S3 (ADR-0032), so backup tools, rclone,
// the AWS CLI and applications written against S3 can use them without
// mounting anything.
//
// The protocol is versitygw's: an embedded gateway checks signatures --
// chunked uploads and trailing checksums included -- and parses requests
// and writes S3's responses and errors. This package supplies what is
// TritonDrive's:
//
//   - keys.go: the gateway's account lookup, over users' S3 access keys.
//   - backend.go, objects.go, list.go, multipart.go: its storage backend.
//     Buckets are the shares a key's user may use; keys are paths in them.
//     Every request asks the Directory again, so changed access applies at
//     once, and acts as the user, so ACLs apply (ADR-0026).
//   - meta.go: an object's S3 metadata and ETag, kept in an extended
//     attribute; tags.go: its tags, in another (ADR-0072).
//   - buckets.go: buckets made and deleted over S3, and their tags and CORS
//     rules, which the Directory keeps with the shares (ADR-0072).
//   - gateway.go: starting the gateway, and clearing uploads left
//     unfinished.
//
// Writes are atomic: an object is written in the volume's hidden upload
// area (vfs.UploadArea) and put in place whole once it has passed its
// checks. Multipart uploads keep their parts there too, and are copied into
// one file when completed.
package s3
