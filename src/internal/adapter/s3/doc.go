// Package s3 serves the S3 API so existing tools can use TritonDrive as a
// bucket without any integration work.
//
// The scope worth targeting first: GET, PUT, DELETE and HEAD on objects,
// ListObjectsV2, and multipart upload. Authentication is SigV4, verified by
// recomputing the canonical request and comparing -- the signing code in
// aws-sdk-go-v2 can be reused for that rather than reimplementing the
// algorithm.
package s3
