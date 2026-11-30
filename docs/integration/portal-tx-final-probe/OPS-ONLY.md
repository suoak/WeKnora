This branch is an OPS-ONLY OVERRIDE and must not be merged into the product.
The registered `personal-rank-comparison.yml` path temporarily contains the
reviewed synthetic transaction probe. It is not a retrieval-rank comparison.

Dispatch with this ops branch as ref and its exact HEAD as `expected_sha`.
The job requires that input, GitHub event SHA and checked-out HEAD to match.
It preserves the repaired feature baseline `dbc1ce45bd83eea7c3532518ac659f1ddaf20769`,
all Go bytes, the frozen 18 roots, G10, source8 and three R1/R2 guard subcases. The test timeout
is 20 minutes; job timeout is 35 minutes. A timeout remains a failure for review.

Protected source hashes use canonical Git object bytes, avoiding a Windows CRLF
false failure. Before/after source manifests contain SHA256 for tracked Go/SQL,
module files and reviewed probe workflow/audit sources. The final artifact
`SHA256SUMS` covers every artifact file except itself, including failed audit and
compiler/test logs. These files preserve evidence; they do not override failure.

Only disposable Unix-socket PostgreSQL fixtures are supported. There is no DSN
input, credential file, production endpoint, model request, deployment or hold
operation. Root performs any later push and one reviewed dispatch. No CI/DB has
been executed during this local preparation.

The repaired feature commit is an actual ancestor of this ops branch through
ordinary merges, allowing CI to inspect its Git objects without another ref.
Ops changes are limited to the registered CI override and provenance/doc files;
all Go bytes and the required test manifest match the feature commit.
Four source-corruption families currently assert the original root graph only;
they are not transaction-bound negative qualification. R2 service mutation
failure is source reasoning until service tests actually execute in Linux CI.

The first dispatched head 7fb3159978799f7165c46a17cf14a292985ee38d failed before
Go/PG execution. Its actual job log contains two GIT_DUBIOUS_OWNERSHIP errors.
The only environment repair is job-scoped GIT_CONFIG_COUNT/KEY_0/VALUE_0 for the
exact `${{ github.workspace }}` safe.directory. No wildcard or new global Git
configuration write is used; all source/HEAD guards and failure evidence remain.

Source/test/seal shell processes resolve VALUE_0 from the actual container
GITHUB_WORKSPACE before Git runs. The source step projects only a workspace
path-match boolean; no host/home path or wildcard is hardcoded.
