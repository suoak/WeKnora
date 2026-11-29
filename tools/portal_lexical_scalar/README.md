# I: independent scalar transport operator (local review preparation)

This package builds one operator ELF for both variants. The compiled baseline is
`de5c031724e0b8679d28dd0af5993a30e8b2e900` (main including PR317); the operator
commit and serving runtime are separate identities. `RuntimeSHA` attests the
serving APP version, currently main7ec. It does not select code compiled into
the ELF. The external artifact receipt must bind exact ELF/operator SHA.

No G final-facts factory or C set-proof context/cache is included. Production
builds retain scalar off. The default build excludes this harness and its
read-only source binder; repository transport opt-in still requires trusted Go
code and is never wired to an HTTP header, public parameter or environment.

## Paired invocation contract

Execute the same Linux ELF, UID/GID1000, complete71 authenticated scope, source,
files, identity, model bindings, configuration, and original F036/Q38 question.
Both existing `/data/files` and `/data/feishu-personal-private` mounts must be RO;
the harness additionally checks their filesystem read-only flag. Dictionary and
artifact permissions/mounts must be attested by the external runner. Database
DSN must assert default_transaction_read_only=on and verified TLS, or the already
attested private application network. The binder verifies actual DB RO setting.

Deliberate operator execution requires build tag `portal_lexical_scalar_operator`
and environment `CONTROLLED_PORTAL_LEXICAL_SCALAR_OPERATOR=1`. This only enables
the stdin harness. It does not select scalar on/off. Protected JSON stdin has:

```
DSN, Key, YAML, RuntimeSHA, CompiledBaselineSHA,
Isolated=false, ScalarTransport=false|true, Env, ExpectedKBs,
Case={ID:"Q38", Question:<original retained question>}
```

`ScalarTransport` is a required JSON boolean pointer; absent is rejected. The
only difference between paired inputs is that boolean. A previous protected
`BaselineSHA=7ec` input cannot silently pass: the new explicit
`CompiledBaselineSHA=de5...` is required. ExpectedKBs must have71 entries and
match the sorted IDs actually returned through normal list_knowledge_bases.
Q38 is forwarded to normal search_knowledge with its retained mode=hybrid and
limit=10, no scope selectors. No Gold string/DocID/query is compiled into code.

The route uses normal HTTP auth/middleware/usage wrapper, ContextWithFallback,
full repository/private+legacy callbacks, model service and published source
reader. The independent process omits production TCP/TLS/nginx, listeners,
background importer/schedulers and durable usage spool/delivery. Memory usage
sink counts actual Begin/Record callbacks and discards reports. This graph is
the H/D1 controlled graph, not a claim of a complete production process.

Only the measured request window receives the trusted scalar context when true.
Preflight is identical. False must produce an entirely zero scalar observer.
No authorization/source fact, cache or phase lifetime changes. Each transport
lookup is a new live statement; this does not claim one global cross-service
transactional authorization point.

## Measurement and safe output

The driver file is copied exactly from the reviewed measurement-v2 C overlay;
it uses actual pgx Start/End, command ACK rows and fixed numeric error classes.
Stack mode is none. GORM is Silent and no Explain callback is installed.
Pool uses normal MaxIdle10/Lifetime10m and requires attested MaxOpen32 for this
pilot. Preflight and request/drain have separate stats and10ms sampled maximum.

The single stdout data row contains fixed status/coverage counts, scalar bounded
materialized IDcount/bytes/overflow, numeric driver categories/pool windows,
fixed failure enums, response hash and ordered(document,chunk) identity hash.
No body, title, ID, query, parameters, SQL, raw error, statement shape or stack is
printed. Identity framing is deterministic JSON; only SHA256 leaves the helper.
Raw responses are not written by this harness. Safe summary tests cover order,
partial coverage preservation, unknown status suppression and sensitive data.

One scalar result row still transports O(N) IDs inside an array, and reported
materialized count is bounded131073, not total corpus cardinality. Inclusive
driver durations can overlap; they are not CPU, exclusive wall time or a sum of
request latency. Partial responses remain partial. AB interpretation still
requires external before/after corpus/auth/model fences and reported state drift.

## Credential-free isolated CI plan

The existing personal-rank-comparison workflow path is replaced on this branch
by a single independent dispatch-only job. It provisions synthetic PostgreSQL17
`feishu_atomic_test`, never live DSNs/models. All scalar tests run with race;
the JSON gate requires actual PASS for exactly the3 named Native tests, rejecting
missing/SKIP/failure. Their existing helper creates a unique disposable database.
Native tests exercise real scalar aggregate SQL and actual private guards, plus
signed extrema, cap/overflow and next-call committed changes. ParadeDB ranking
execution and production quality/latency are not established by these fixtures.

CI also checks actual default go-list excludes harness/binder, runs default skip
and tagged synthetic summary/pool/driver tests, then builds the tagged ELF and
records source/compiled-baseline/hash manifests. No controlled live invocation
runs in CI. Python gate/source checks and formatting have been performed locally;
this new harness/CI has not been compiled or executed locally this round. The
previous scalar mock PASS with3 native SKIPs is preserved separately and is not
real PG validation. Root review/dispatch is still required.
