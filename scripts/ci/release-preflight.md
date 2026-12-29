# Release preflight

The pinned material workflow runs offline packet regressions and checks the
requested commit before starting either build. Pull requests touching these
guards run only the preflight job of this workflow. Dispatch a reviewed commit
containing the guards. Each build verifies its own payload before upload.
Require the entire dispatch to succeed before using any of its artifacts.

## Application replacement on the trusted operator host

Use the gate from the reviewed release revision. Supply the local Home entry,
its manifest digest from the independent review, the exact release commit and
the extracted app artifact from that dispatch. Keep the packet on the operator
host. Never put production bindings or credentials into the repository or CI.

    python -IB scripts/ci/release_packet_gate.py ENTRY MANIFEST_SHA COMMIT APP_DIR

This default command checks the packet and binary without loading the entry.
Run the existing live read-only preflight with the same final packet. Confirm
current and candidate identities, the rollback target and the intended schema.
Only after approval and successful live checks, invoke the same command with
the additional --execute-once flag. It repeats the static checks before calling
the trusted entry. The entry owns the atomic attempt marker and recovery.
Never use an untrusted entry. The digest checks do not sandbox executable code.

If the result is missing or inconsistent, reconcile the existing journal and
live state before any further action. Do not remove the marker. Verify actual
running version, health, login and affected user flows separately. This gate
supports app-only replacements. Schema changes use the migration procedure.
