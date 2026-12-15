# Isolated dependency readiness

Coordinator executed a temporary copy of the environment worker's uncommitted
dependency runner. The worker source was not modified. Hashes before and after
the run matched; the exact executed probe and common helper are retained here.
The probe contains the original machine's source-module path and is an evidence
artifact, not a portable production deployment command.

Actual PASS in `result.json`: PostgreSQL 17 readiness over TCP, pgvector and
pg_search extensions, authenticated Redis SET/GET, and both Windows-to-remote
SSH loopback forwards. Only uniquely named task-labelled containers and a
route-checked /28 network were allocated. Cleanup verified removal of those
containers/network. Existing services/data and port 8443 were unchanged.

Corrections required in the temporary probe:

1. Escape JSON braces inside the generated Python f-string. The original
   template failed locally before any resource allocation.
2. Docker 23 did not publish loopback ports on the internal bridge. A dedicated
   checked /28 ordinary bridge with ports bound only to 127.0.0.1 succeeded.
3. `pg_isready` must probe TCP (`-h 127.0.0.1`), because the temporary Unix-socket
   initialization server becomes ready before the final TCP listener. The
   retained protocol-readiness failure shows zero bytes from that premature
   connection, while Redis forwarding already succeeded.

No application was activated and no model calls were made in this dependency
check. It does not establish fixture ingestion, Web QA, browser/backend access
control, accuracy, performance or Personal MCP acceptance. The worker has the
concrete corrections for its eventual source checkpoint.
