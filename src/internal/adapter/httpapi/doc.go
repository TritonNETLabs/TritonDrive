// Package httpapi serves the JSON API the web application uses to run the
// node: setup and sign-in, cloud accounts, the storage pool, volumes, users,
// shares and a file browser. It is a thin mapping onto internal/server; the
// endpoint list is in docs/architecture/layer4.md.
//
// Sessions are an HttpOnly cookie. Every request that changes something
// must carry the header "X-TritonDrive: 1": a browser cannot add a custom
// header to a cross-site request without a CORS preflight this server never
// approves, so the header defeats cross-site request forgery while the
// cookie stays SameSite=Lax (Google's sign-in redirect must carry it back).
package httpapi
