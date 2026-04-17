// Package s3 implements a backend.Backend over any S3-compatible endpoint:
// AWS S3, Cloudflare R2, Backblaze B2, Wasabi, MinIO.
//
// One driver covers all of them; the differences are endpoint, region and
// path-style addressing, which are configuration rather than code.
package s3
