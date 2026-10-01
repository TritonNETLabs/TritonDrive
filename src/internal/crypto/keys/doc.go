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
//
// A Keeper keeps a node's KEKs -- its master keys -- only sealed, in key slots
// (ADR-0044): a Table in the data directory with a slot for this node's key
// file, which opens it at start, and one for each recovery key or passphrase,
// which open it anywhere else. The table, without the node's slot, goes with
// the pool, so a new machine imports the pool with either (Unlock, Adopt). A
// rotation seals a new master into every slot (AddMaster), makes it current
// (SetCurrent) and, once nothing is wrapped by the old, retires it (Retire).
//
// A private volume's own key (ADR-0045) is sealed for each of its holders'
// X25519 public keys (SealFor, OpenSealed): a person's key pair comes from
// their password (PasswordKey), a service account's is its token
// (NewServiceToken, ParseServiceToken; ADR-0046), a recovery key's or
// passphrase's comes from its slot (Keeper.Holders, SlotKey). The ring
// holds it only while the volume is open (Ring.Add, Remove).
package keys
