// Package keys manages key-encryption keys (KEKs): the long-lived keys that
// wrap every file's data key (DEK).
//
// A Wrapper is one KEK. Implementations:
//
//   - Local keeps a 256-bit KEK in process memory, loaded from a key file or an
//     environment variable, and wraps with AES-256-GCM.
//   - Mock is a Local with fault injection -- outages, failures, latency, call
//     counts -- standing in for a cloud KMS in tests.
//   - Cloud KMS drivers (GCP, AWS, Vault) register a URI scheme with Register,
//     the same plugin pattern as storage providers (ADR-0006). Ideally the KEK
//     never enters the process: a KMS wraps and unwraps on its side.
//
// A Ring holds the current KEK, used for wrapping, and older ones still able
// to unwrap. Rotating the KEK re-wraps DEKs -- a small metadata update -- and
// never re-encrypts stored data.
package keys
