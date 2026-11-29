# Technical API text projection

The existing technical-route output option distinguishes documented inert API
literals from resource destinations. Authorization, live source/canonical
checks, query validation and the ordinary output mode use their existing rules.
The projection never fetches, resolves or grants access through a retained path.

Full routes retain the established grammar: `/vN`, at least two named action
segments, a trailing slash and an explicit HTTP method in the bounded line or
URL/method paragraph. This change does not permit full `/api/vN/...` routes or
routes without that trailing slash. File/resource/storage roots, opaque IDs,
traversal, extensions, query strings and fragments continue through containment.

A version-only namespace such as `/api/v8` requires an explicit `API Prefix`,
`API Namespace`, `API Base Path`, `API 前缀` or `接口前缀` field on that line. A
bare namespace or `URL` label without the stronger declaration does not qualify.
The complete original field value must be exactly a plain ASCII version
namespace, optionally with a trailing slash and a single pair of backticks.
Brackets, braces, encoded or invisible suffixes and extra text invalidate the
exception; a prefix of a longer value cannot establish a declaration.
Unversioned route groups remain outside this exception. Literal source bytes
must match the detection view, so percent/entity/format-character disguises do
not establish a technical route. HTTP destinations and Markdown link targets
remain redacted.

The namespace predicate runs before the generic location rule, which otherwise
removes every `/api/...` token before the later route check can see it. The
ordinary sanitizer and query entry point do not enable this predicate. This is
output classification after authorization, not an authorization replacement.

Synthetic regressions compare the exact de5 formatter with the candidate using
the same tests. Current canonical-source and real-client quality validation are
separate release prerequisites; passing synthetic tests does not prove that a
particular production question or all source-path omissions are repaired.

An earlier broader candidate failed independent containment review for opaque
resource segments and namespace suffixes. Its green CI is retained as historical
evidence and does not approve the narrower implementation. Strong regressions
for those counterexamples remain required for this revision.
