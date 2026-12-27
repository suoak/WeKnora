# Trusted source approval for phase one

The application runtime always installs a source boundary on its dedicated
PostgreSQL business pool. A nil `RuntimeAssemblyConfig.SourceScope` denies
source loading, catalog loading and new allow grants, including rows marked
`verified`. It also denies execution admission and output revalidation. This
does not enable a source or create any permission.

Trusted deployment code may supply `NewTrustedSourceScope` with independently
reviewed evidence, source ID, endpoint, database, TLS mode, MySQL server UUID, credential reference,
configuration/catalog/credential generations and complete logical-to-physical
table and column mappings. The constructor copies its inputs. An evidence digest
records provenance; it does not by itself establish approval. Never build a
production approval by reading the same mutable catalog it will constrain.

Phase-one application assembly requires exactly nine approved tables and a
matching metadata `SourceID`. Generic compiler/engine fixtures remain usable
with smaller synthetic catalogs. No production identifiers or credentials are
embedded in this contract, and no HTTP request can install a scope. Phase one
does not approve relations or joins; any relation reference fails closed.

The application also accepts a server-owned approval file through
`personal_mcp.business_data.trusted_source_scope_file` plus the independently
approved SHA256 of the exact file bytes in `trusted_source_scope_sha256`.
Environment names are `PERSONAL_MCP_BUSINESS_DATA_TRUSTED_SOURCE_SCOPE_FILE`
and `PERSONAL_MCP_BUSINESS_DATA_TRUSTED_SOURCE_SCOPE_SHA256`. Both default empty,
preserving the unbound boundary and management GET/deny/revoke. A supplied bad,
incomplete or ambiguous approval refuses assembly before keys/pools are opened.
Keep the deployment config and file writable only by trusted operators; these
settings are not management API input or a grant/enable operation.

The file is strict UTF-8 JSON, at most 1 MiB, with exactly `version` (1),
`binding`, `evidence_sha256` and `tables`. Binding uses snake_case fields:
`source_id`, `host`, `port`, `database`, `tls_mode`, `server_uuid`,
`config_version`, `catalog_version`, `credential_key_id`, `credential_version`.
Each of the nine tables has `table_id`, `physical_name` and a `fields` object
mapping every approved logical field to its physical column. Unknown/duplicate
keys, missing UUID, stale generations and file-digest mismatch are rejected.
The inner evidence digest records review provenance; the outer deployment
digest pins the approved bytes. No actual approval is shipped in this change.

The live catalog must have exactly the approved table and field sets, including
physical names. Missing, additional, duplicated, empty and substituted mappings
fail closed. Source endpoint and generation checks run when loading sources;
catalog checks run on loading and again under shared row locks at query admission
and query output revalidation. Metadata admission and output revalidation use
the same source/catalog loaders. Concurrent drift discards candidate output and
retains terminal audit behavior.

Management GET and deny/revoke use a private source-existence read. It cannot
alter a context or waive a later catalog/data check. Authenticated live-admin
checks, CAS, operation replay and atomic audit remain required. Historical replay
returns a stored receipt without reissuing authority. Inactive or deleted users
cannot receive a new allow; an active ordinary user may retain future grant
configuration, which does not confer the live SystemAdmin role required at run
time. Min/max field grants require explicit project permission; count keeps its
independent grant behavior.

The PR687 management HTTP adapter is a separate dependency, absent from the
77e15 baseline. `tests/compat/pr687_business_data_hardening_test.go.txt` is a
compatibility fixture for its real JWT/Gorm/guarded-PG route and file-based
runtime approval. If the adapter is absent, Linux CI applies only its fixed
reviewed c83a2024 adapter/privacy code to the disposable checkout before testing;
the source branch does not acquire the adapter or UI. The gate requires the
HTTP PostgreSQL race tests to run and pass. All normal/race/hardening required
lists demand both RUN and PASS, rejecting every skipped subtest and empty
selection. No CI run, real approval import, production connection or deployment
is performed by adding these checks.


Approval changes require a reviewed configuration commit and verification of the
exact pinned bytes before enabling a deployment. External file or environment
changes do not generate GitHub pull-request events; they require a separately
authorized run of the isolated verification workflow and deployment review.
The workflow watches `config/config.yaml`; it cannot observe external settings.
Neither adding this gate nor passing synthetic tests authorizes a real import.

The loader accepts an absolute symlink to a regular file: it hashes bytes read
from the same opened descriptor and compares them with the external approval.
It does not enforce owner, mode or a filesystem allowlist. Operators must protect
the file, its parent directories, symlink targets and the separately managed
digest from untrusted writes. Verify these permissions before any real approval;
synthetic CI does not establish this deployment property. File close failures
also refuse approval with the same redacted error code.

Approval JSON uses complete, exact, case-sensitive key sets for the root,
binding and every table entry. Case variants, case-ambiguous pairs, unknown
members and missing required members are refused before struct decoding.
The `fields` object keeps dynamic logical-to-physical names and the existing
identifier, mapping, version and evidence-digest validation. The external
approval digest still pins the exact bytes, independently of the evidence digest.

A separate private PG17 application job exercises the production runtime
provider and Personal dispatcher without an approval, including actual knowledge
handlers and audited management history/revocation. Its top-level test and every
subtest are required by name; the existing non-PG application selector remains
unchanged. The four runtime-file PG subtests and all exact-key counterexamples
are also required by full slash path, with no skips or empty selections.
