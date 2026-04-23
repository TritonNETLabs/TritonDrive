# TritonDrive daemon -- example configuration.
#
# Copy to configs/tritond.hcl and edit. Real configs are gitignored.
# Nothing here is implemented yet; this file documents the intended shape and
# is the reference the config package is built against.

# Layer 1 is implemented (src/internal/blockstore); the config loader that
# reads this file is not yet. The `provider` names below must match a
# registered driver: today only "memory" (the mock provider) exists; "gdrive"
# and "s3" are still to be written.

# --- Layer 1: the pool ------------------------------------------------------

pool_name = "home-nas"   # shown in status; the pool id is generated on create

# --- Layer 1a: storage backends ---------------------------------------------
#
# Every backend also takes two pool settings:
#   quota = "500GB"   most the pool may store here (bounds spend on paid
#                     providers; lets an unlimited account join rebalancing)
#   drain = true      take no new data and move everything off, before removal
#
# `domain` is the failure domain, a path from coarse to fine. Placement never
# puts two shards of the same stripe into one domain. Several Google Drive
# accounts owned by one person share a domain, because a single suspension
# takes them all -- profiles express that with spread_by = "provider".
#
# For local experiments, the mock provider:
#
# backend "fake-drive" {
#   provider   = "memory"
#   domain     = "google/acct-a"
#   latency    = "20ms"     # optional, per request
#   rate_limit = "100/1s"   # optional, requests per window
#   capacity   = "1073741824" # optional, bytes
# }

backend "gdrive-personal" {
  provider       = "gdrive"
  domain         = "google/acct-personal"
  credentials    = "env://GDRIVE_PERSONAL_TOKEN"
  root_folder    = "tritondrive"
  max_requests_s = 8
}

backend "r2" {
  provider   = "s3"
  domain     = "cloudflare"
  quota      = "1TB"
  endpoint   = "https://<account>.r2.cloudflarestorage.com"
  bucket     = "tritondrive"
  region     = "auto"
  access_key = "env://R2_ACCESS_KEY"
  secret_key = "env://R2_SECRET_KEY"
}

backend "b2" {
  provider   = "s3"
  domain     = "backblaze"
  endpoint   = "https://s3.us-west-002.backblazeb2.com"
  bucket     = "tritondrive"
  region     = "us-west-002"
  access_key = "env://B2_ACCESS_KEY"
  secret_key = "env://B2_SECRET_KEY"
}

# --- Layer 1b: durability profiles ------------------------------------------
#
# Assigned per directory or bucket and inherited downward. A profile that
# cannot be satisfied by the configured backends at the requested spread is
# rejected at load time, not at first write.
#
#   scheme     "rs" (Reed-Solomon: data + parity) or "replica" (copies)
#   min_write  shards stored before a write is acknowledged; default all.
#              Never below the shards needed to read (data, or 1 copy).
#   spread_by  "account" (default: each distinct domain) or "provider"
#              (first segment of the domain). "region" is not supported yet.

profile "standard" {
  scheme    = "rs"
  data      = 2
  parity    = 1
  min_write = 3
  spread_by = "provider"
}

profile "mirror" {
  scheme    = "replica"
  copies    = 3
  min_write = 2
  spread_by = "provider"
}

profile "scratch" {
  scheme = "replica"
  copies = 1
}

default_profile = "standard"

# Layer 1's own database: which backend holds each shard of each block.
# Losing it makes every block unreadable although the data is intact in the
# providers -- back it up with the metadata store. See ADR-0005.
placement_db = "/var/lib/tritondrive/placements.db"

# --- Layer 1c: local cache --------------------------------------------------

cache {
  dir             = "/var/lib/tritondrive/cache"
  max_bytes       = "200GB"
  write_policy    = "write-through"   # or "write-back"
  max_dirty_bytes = "5GB"             # write-back only; backpressure above this
}

# --- Layer 1: retries and maintenance ---------------------------------------

retry {
  attempts = 4        # per request, for transient errors and throttling
  base     = "200ms"  # doubles each retry, with jitter, up to max
  max      = "10s"
}

maintenance {
  usage_refresh  = "5m"
  snapshot       = "15m"   # metadata snapshot into the pool
  keep_snapshots = 2
  drain          = "1m"
  light_scrub    = "24h"   # existence and size checks; no downloads
  deep_scrub     = "720h"  # downloads and verifies everything
  scrub_rate     = "20MB/s"
  sweep          = "24h"
  sweep_grace    = "1h"
}

# --- Layer 2: encryption ----------------------------------------------------

# The KEK wraps every file's data key. Keep a copy of a local key file (or
# access to the KMS key) somewhere other than this machine: importing the pool
# on new hardware needs it. Built-in schemes: local:///path, env://VAR; cloud
# KMS schemes (gcpkms://, awskms://, vault://) are drivers still to be written.
crypto {
  kek           = "local:///etc/tritondrive/kek.key"
  previous_keks = []          # older KEKs, still able to unwrap during rotation
  block_frames  = 16          # 16 x 256 KiB frames = 4 MiB blocks
  dek_cache     = 1024        # unwrapped data keys kept in memory
  dek_cache_ttl = "10m"
}

# --- Layer 3a: metadata -----------------------------------------------------

metadata {
  driver = "sqlite"
  dsn    = "/var/lib/tritondrive/meta.db?_journal_mode=WAL"
}

# --- Layer 3b: protocol adapters --------------------------------------------

adapter "httpapi" {
  enabled = true
  listen  = ":8080"
}

adapter "s3" {
  enabled = false
  listen  = ":9000"
}

adapter "sftp" {
  enabled  = false
  listen   = ":2222"
  host_key = "/etc/tritondrive/ssh_host_ed25519_key"
}

adapter "webdav" {
  enabled = false
  listen  = ":8081"
}

# --- Identity ---------------------------------------------------------------

auth {
  local_enabled = true
  oidc_enabled  = false

  oidc {
    issuer        = "https://authentik.example.com/application/o/tritondrive/"
    client_id     = "env://OIDC_CLIENT_ID"
    client_secret = "env://OIDC_CLIENT_SECRET"
    redirect_uri  = "https://drive.example.com/auth/oidc/callback"
    scopes        = ["openid", "profile", "email", "groups"]
    roles_claim   = "groups"
    admin_role    = "tritondrive-admins"
  }

  admin_emails = []
}
