# Personal identity key implementation checkpoint

The D0 credential category is explicit and immutable. Creating it requires an
active owner JWT session and PostgreSQL support, with `identity_only=true`.
It persists user_mcp, NULL tenant, fixed mode, full_access=false, empty capabilities,
empty KB IDs and empty tenant scopes. Ordinary key creation/rotation keeps its
existing capability rules; empty arrays do not imply identity issuance category.
Existing keys retain their category and expiry; no builtin backfill or 90-day TTL
is applied to them.

The model reads the existing 003075 column but excludes it from automatic schema
migration. Ordinary writes omit the column, preserving the existing Lite/older-PG
write path. Lite cannot create an identity key and advertises that capability as
false. Explicit issuance before the required PG migration fails closed; startup
does not issue a new identity-column query or modify source/credential configuration.

Create/update/rotate/revoke use the key repository's transaction-bound system
audit writer, with TenantID=0, scope personal_identity, actor/key/action and the
stored category. They record no token, hash, secret, key name or SQL parameters.
Audit append failure rolls back the mutation. Identity mutations lock the active
owner before the key; replacement and rotation compare the server-read hash/update
snapshot, preventing known concurrent credential/expiry edits from being overwritten.
Rotation keeps the category/empty scope, and revocation can disable an owned invalid
scope shape without repairing or granting it.

Empty-scope key metadata access requires a committed system audit. Reveal commits
an additional live-hash audit before returning plaintext and rejects revoked,
expired or concurrently rotated snapshots. Ordinary nonempty-scope keys retain
their tenant audit path. Empty-scope legacy mutations also append a system audit;
they are never reclassified as identity keys.

Only the exact D0 owner-JWT management methods/positive decimal IDs are tenant
optional. Other methods/suffixes do not gain that exception. Ordinary scoped POST
without a tenant still returns TENANT_REQUIRED. All key-management payload paths,
including rejected suffixes, become private before global body capture; request IDs
are server-generated and access logs contain only fixed numeric projections.
Identity key details return empty writable KBs without invoking knowledge discovery.
This does not confer Portal/retrieve, tenant membership or business database grants.

Local types/utils package compilation and selected shape, Lite-schema and route
negative tests have executed with the installed real MinGW libssp. Full service/
HTTP/PG execution remains pending; native sqlite3.h is unavailable locally.
The added isolated PG test uses a unique schema only in the local disposable
mcp_usage CI database, applies the actual 003075 identity constraint, and tests
atomic audit failure rollback, immutable scope, rotation/revocation and stale
snapshot refusal. The existing workflow gains mandatory ordinary/race execution
evidence with no skips and no timeout increase.

The frontend identity creation/editing experience and real personnel-Key/business
acceptance are not completed by this backend checkpoint. Business admin APIs/pages,
trusted dictionary import and the shared test deployment window remain separate
unfinished requirements. No production migration, source write or account/provider
configuration change is authorized or performed by this implementation.
