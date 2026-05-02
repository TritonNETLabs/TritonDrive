// Package s3 implements a backend.Backend over any S3-compatible endpoint:
// AWS S3, Cloudflare R2, Backblaze B2, Wasabi, MinIO.
//
// One driver covers all of them; the differences are endpoint, region and
// path-style addressing, which are configuration rather than code:
//
//	backend "r2" {
//	  provider   = "s3"
//	  domain     = "cloudflare"
//	  endpoint   = "https://<account>.r2.cloudflarestorage.com"
//	  bucket     = "tritondrive"
//	  region     = "auto"
//	  access_key = "..."
//	  secret_key = "..."
//	  prefix     = "home/"      # optional: keep objects under a key prefix
//	  path_style = "true"       # optional: for MinIO and some gateways
//	}
//
// S3 has no account capacity, so the driver does not report usage; set a
// quota on the account to bound spend.
package s3
