// Package config loads and validates the daemon configuration: backends and
// their failure domains, durability profiles, cache limits, enabled adapters
// and key management.
//
// Validation is a first-class job here, not an afterthought. A durability
// profile that cannot be satisfied by the configured backends at the requested
// failure-domain spread must be rejected when configuration loads, with a
// message naming the profile and what it would need. Discovering it at the
// first write, or worse at the first failure, is far too late.
package config
