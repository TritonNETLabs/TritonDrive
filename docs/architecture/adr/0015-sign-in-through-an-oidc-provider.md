# ADR-0015: Sign-in through an OpenID Connect provider

**Status:** Accepted — 2026-11-27

## Context

People who run a home lab often have an identity provider already, such as
authentik, Keycloak or Authelia, and want every service to sign in through
it: one password, one place to add or remove people, two-factor
authentication handled once. TritonDrive's web application signed in with
its own user names and passwords, and its first administrator was created
on a setup page.

Shares are the complication. Windows Explorer, Finder, davfs2 and SFTP
clients send a user name and password with every connection; none of them
can follow a browser redirect to an identity provider.

## Decision

- **Optional, configured by environment.** Setting `TD_OIDC_ISSUER` (with
  `TD_OIDC_CLIENT_ID`, the secret, `TD_OIDC_ADMIN_GROUP` and
  `TD_PUBLIC_URL`) turns it on. Configuration cannot live in the web
  application, because it decides who may sign in to the web application.
  The provider is contacted on the first sign-in, not at start-up, so a
  provider that is down does not stop the node or its shares.
- **The authorization code flow with PKCE, state and nonce**, through
  `coreos/go-oidc` and `golang.org/x/oauth2` (package `auth`). The state is
  stored server-side, used once, expires after 10 minutes, and is also
  bound to the browser by a short-lived cookie, so a sign-in cannot be
  finished in another browser (login CSRF). The ID token's signature,
  issuer, audience, expiry and nonce are checked; profile and groups claims
  missing from the ID token are read from UserInfo.
- **People are linked on issuer and subject**, never on a name or email
  address, which can be re-registered by someone else. A person's user name
  here is taken from `preferred_username` (or the email's local part) on
  first sign-in and made unique; an existing local user with the same name
  is not linked.
- **Administrators are the members of one provider group**
  (`TD_OIDC_ADMIN_GROUP`), checked at every sign-in. There is no setup
  page: the first member of the group to sign in is the first
  administrator. Roles cannot be changed in TritonDrive, and local users
  cannot be administrators. Everyone else the provider lets in may sign in
  and sees only the shares they can use; who may sign in at all is the
  provider's decision (application bindings in authentik).
- **Password sign-in to the web application is off.** Switching between
  passwords and a provider signs out the other kind of session at start-up.
- **Sessions from the provider last 12 hours and are not extended**, so a
  change of groups at the provider takes effect within a day. TritonDrive
  keeps no provider tokens.
- **Shares keep passwords.** A person signed in through the provider makes
  their own random *share password* (shown once, about 100 bits) and uses
  it with their user name for WebDAV and SFTP. Administrators can still set
  one, and can add local share-only users for devices and services.
- **The recovery key needs a fresh sign-in at the provider**: the browser
  is sent back with `prompt=login` and `max_age=0`, and the returned
  `auth_time` must be after that attempt began. The download is then
  allowed for five minutes.
- **A login link is the way in when the provider is down**:
  `tritond login-link <administrator>`, run where the daemon runs (for
  example with `docker exec`), writes a one-time token to the system
  database and prints a link valid for 10 minutes. Having a shell on the
  node already means having its data and key, so this adds no new access.
  It also rescues a lost password without a provider.
- **Pool import keeps the links**: users restored from an imported system
  database keep their issuer and subject, so people sign in to their old
  accounts on the new machine.

## Consequences

- Removing someone at the provider stops their web sign-in at once for new
  sign-ins and within 12 hours for an open session, but not their share
  password: delete the user in TritonDrive too, or let the provider's
  deprovisioning be followed by that step.
- The provider must sign ID tokens with a published key (RS256 or ES256).
  authentik signs with the client secret (HS256) when no signing key is
  chosen; choose one.
- Providers that do not report `auth_time` on a forced sign-in cannot
  release the recovery key; use the login link.
- Signing out of TritonDrive does not sign out of the provider: the next
  *Sign in* goes straight through while the provider's own session lasts.
