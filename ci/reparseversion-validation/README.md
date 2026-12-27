# Source model validation

This standalone, standard-library-only harness checks two experimental model
fixtures. It does not integrate with production services, storage or queues.

Fixtures contain plain Go files and a minimal generated module. No original
commit objects, history, repository trees, logs or author metadata are included.
The manifest binds every file to a Git blob ID and SHA256; unmodified model
files additionally retain their original blob identity. The external module
graph is intentionally omitted because the fixtures use only standard packages.

The pull request workflow runs only on `opened`, with read-only repository
permissions on GitHub hosted Ubuntu and pinned Go 1.26.0. It runs the baseline
and revised fixtures sequentially with `-race -count=10 -shuffle=on`, then checks
each expected test name: 40 and 71 named tests must each pass exactly ten times.
Skipped, missing, extra or foreign-package events fail the check. Results and
partial failure logs are archived; an uploaded artifact alone is not a pass.

The source checker rejects untracked files (including ignored files), changes
anywhere in the staged index, module changes, symlinks and unsafe evidence
directories. Evidence must start empty and remain outside the fixture checkout.
Manifest and scripts use LF. No secrets, database connections or paid resources
are used. Local non-race validation never counts as Linux race evidence.
