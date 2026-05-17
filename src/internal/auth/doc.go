// Package auth establishes who someone is when they sign in through an
// OpenID Connect provider such as authentik (ADR-0015).
//
// It uses coreos/go-oidc with golang.org/x/oauth2. Between them they
// provide discovery, JWKS caching and ID token verification, so the only
// code here is the parts that are ours: PKCE, state and nonce, asking for
// a fresh sign-in, and reading the profile and groups claims. Callers link
// accounts on issuer plus subject, never on a name or email address.
//
// Authorisation belongs above this package. The control plane (package
// server) decides what an identity may do, such as making members of a
// group administrators, and keeps users, sessions and share passwords;
// Layer 3 decides what a user may do with a path. Package oidctest is a
// fake provider for tests.
package auth
