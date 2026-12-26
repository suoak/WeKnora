# Trusted source approval for phase one

The application runtime always installs a source boundary on its dedicated
PostgreSQL business pool. A nil `RuntimeAssemblyConfig.SourceScope` denies
source loading, catalog loading and new allow grants, including rows marked
`verified`. It also denies execution admission and output revalidation. This
does not enable a source or create any permission.

Trusted deployment code may supply `NewTrustedSourceScope` with independently
reviewed evidence, source ID, endpoint, database, TLS mode, credential reference,
configuration/catalog/credential generations and complete logical-to-physical
table and column mappings. The constructor copies its inputs. An evidence digest
records provenance; it does not by itself establish approval. Never build a
production approval by reading the same mutable catalog it will constrain.

Phase-one application assembly requires exactly nine approved tables and a
matching metadata `SourceID`. Generic compiler/engine fixtures remain usable
with smaller synthetic catalogs. No production identifiers or credentials are
embedded in this contract, and no request/JSON input can install a scope.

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
compatibility fixture for its real JWT/Gorm/guarded-PG route. CI installs that
test only when the adapter fixture exists, and otherwise records NOT_TESTED.
The dedicated hardening CI step rejects any skipped subtest or missing required
test. No CI run, real approval import, production connection or deployment is
performed by adding these checks.
