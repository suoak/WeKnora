This branch is an OPS-ONLY OVERRIDE and must not be merged into the product.
The registered `personal-rank-comparison.yml` path temporarily contains the
reviewed synthetic transaction probe. It is not a retrieval-rank comparison.

Dispatch with this ops branch as ref and its exact HEAD as `expected_sha`.
The job requires that input, GitHub event SHA and checked-out HEAD to match.
It preserves the feature baseline `2c2c74e416d04dd806a9e9a59df5bd79ab313d5d`,
all Go bytes, the frozen 18 roots, G10 and source negative cases. The test timeout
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
