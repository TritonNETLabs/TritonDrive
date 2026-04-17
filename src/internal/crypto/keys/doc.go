// Package keys manages the key-encryption key and the wrapping of per-file
// data keys.
//
// The KEK should live in a KMS or HSM and never enter the process. With
// RSA-OAEP the application needs only an asymmetric-decrypt call to unwrap a
// DEK, so the private key material stays where it belongs.
//
// Cost is one small asymmetric operation per file open -- roughly a
// millisecond -- after which the unwrapped DEK is held for the duration of
// that file's transfer and every byte is symmetric.
package keys
