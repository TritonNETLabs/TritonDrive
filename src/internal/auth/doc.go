// Package auth handles identity: OIDC single sign-on, local accounts, API keys
// for machine clients, sessions and account roles.
//
// For OIDC use coreos/go-oidc with golang.org/x/oauth2. Between them they
// provide discovery, JWKS caching and ID token verification, so the only code
// here is the parts that are ours: PKCE state, claim-to-role mapping, and
// account linking keyed on issuer plus subject rather than on email address.
//
// Authorisation belongs above this package. Layer 3 decides what a principal
// may do with a path; this package only establishes who they are.
package auth
