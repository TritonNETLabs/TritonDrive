// Package memory is the mock cloud provider: an in-process backend.Backend
// with fault injection.
//
// It exists so the redundancy and cache layers can be tested exhaustively --
// provider outages, lost and corrupted objects, throttling, full accounts and
// ambiguous write failures -- with no network and no credentials. It is not a
// toy: it passes the same backendtest contract suite a real driver must.
//
// It registers itself as provider "memory", so configuration can name it like
// any other driver:
//
//	backend "fake-drive" {
//	  provider   = "memory"
//	  domain     = "google/acct-a"
//	  capacity   = "1073741824"   # bytes, optional
//	  latency    = "20ms"         # per request, optional
//	  download   = "12500000"     # bytes a second for reads, optional
//	  rate_limit = "100/1s"       # requests per window, optional
//	}
//
// Tests usually construct it directly with New and drive the fault methods:
// SetOffline, FailNext, FailPutAfterStore, Corrupt, Tamper, Remove and Wipe.
package memory
