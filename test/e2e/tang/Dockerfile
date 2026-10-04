# A Tang server for the recovery suite (ADR-0048): Debian's tang, as an
# administrator would run it, listening on port 80. Its keys are made at
# its first start, in /var/lib/tang; tang-show-keys prints its signing
# key's thumbprint, and tangd-rotate-keys rotates them.
FROM debian:trixie-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends tang jose curl \
 && rm -rf /var/lib/apt/lists/*
HEALTHCHECK --interval=2s --timeout=5s --retries=30 CMD curl -sf http://127.0.0.1/adv -o /dev/null
CMD ["sh", "-c", "ls /var/lib/tang/*.jwk >/dev/null 2>&1 || /usr/libexec/tangd-keygen /var/lib/tang; exec /usr/libexec/tangd -l -p 80 /var/lib/tang"]
