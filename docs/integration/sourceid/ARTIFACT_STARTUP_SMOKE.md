# Synthetic official-image OAuth2 startup probe

This operations-only change adds an opt-in `artifact_smoke` input to the existing
SourceID workflow. It does not alter APP source, production configuration or the
default SourceID jobs. It is prepared locally; no workflow or Docker command was
executed during preparation.

After review, a separate push and dispatch may supply the successful official
`knowledge-folder-images.yml` run ID for main
`7ec46cacf22c814eecbfd478c0b6c09fbda045ef`. The future GitHub-hosted runner uses
only its ephemeral read-only GitHub token to check workflow identity, source,
artifact name, ZIP SHA256 and inner image archive SHA256. It verifies OCI source,
loaded rootfs and image configuration, then passes immutable local image IDs to
the startup probe. The signed download URL and token never enter the report.

The probe creates its own internal Docker network, empty PostgreSQL17 database,
empty Redis and APP/frontend containers. It uses generated synthetic secrets,
the fixed public SID endpoints and registered callback, and client ID `knowhub`.
SID resolves to container loopback as an additional egress barrier. There is no
Docker socket mount, existing network attachment, host environment import,
business database copy or staff account. Image pulls occur before isolation;
fixture startup uses `--pull=never`. A new private data leaf has UID/GID1000 and
mode0700. All fixture containers and their anonymous volumes are removed in
`finally`, followed by the owned network. Logs and the safe result remain.

The future runtime checks clean migration3052, APP health200, frontend root200,
frontend-proxied OA config200 enabled=true/unavailable=false and one app/start302
with exact SID target, client/callback, state and nonce. Redirects are disabled.
No callback, provider authorize, Token or UserInfo request is issued by the
probe. This is startup/entry acceptance, not a completed employee login, token
exchange or account/session/logout acceptance. The latter remain covered by
the separate protocol/handler/browser mocks and deferred human acceptance.

Only `report.json`, private fixture logs and safe provenance are uploaded. ENV
and DB files are excluded. The expired old approval timestamp stays unchanged;
the synthetic new mode has its own explicit policy references. Cleanup failure
makes the job fail and remains visible in the result.

Offline validation is `python3 scripts/ci/test_oa_artifact_startup.py`. Its seven
unittest cases mock all Docker/HTTP/subprocess execution, test actual probe
control paths and cleanup on failure, reject provider URLs/mutable images and
ZIP traversal, and verify safe entry proof/policy fields. Passing these tests
does not constitute runtime startup acceptance.
