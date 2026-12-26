# Isolated synthetic proc validation

This directory contains a pure proc scanner and synthetic tests. It contains no database queries, connection code, production identities, credentials, or production entrypoint. The scanner and native fixtures are preserved unchanged; transport and isolation checks live in separate files.

The dedicated workflow runs only on initial creation of its dedicated verification branch. It checks out the exact push commit with a pinned checkout action and no persisted credentials. Trusted preparation verifies this directory's complete allowlist and hashes, rejects links and extra files, and copies it into a new directory. Only that copy is mounted into the test container, read-only.

The trusted host may fetch the pinned official Python image. That image uses the non-slim Debian buildpack base, including gcc and libc headers. The image is pinned to its Linux amd64 manifest digest, not a mutable tag. Before tests, the host confirms image architecture, entrypoint Python and compiler availability. The test container uses `--pull=never`, no network, an ordinary user, a read-only root, no capabilities, no privilege escalation, a 64-process limit, 256 MB memory, and an executable 64 MB temporary filesystem. Docker configuration and in-container mount/network/privilege checks must both pass.

The six native tests verify actual libc dirent64 offsets, both real lock names on self and owned child processes, an actual zombie leader with a living lock-holding thread, the legacy directory enumeration duplicate, the unsupported-symbol guard, and zero FD leaks over 20 scans. Missing tools, missing fixture conditions, failure, or skipped native work cannot establish admission. Tests inspect only their own PID or the PID of their owned synthetic helper. They do not contact another machine.

The eight isolation unit tests include sensitive and extra mount rejection, a read-only approved data mount whose host source is under a runner directory, duplicate mount rejection, writable-root/bundle and noexec-temp rejection, and file-delivery rejection. On Linux the symlink-file case creates a real symbolic link; the Windows parser check uses a mock for that case. The host uses a new disposable runner. Workflow logs contain only public tool identities, test status and synthetic isolation/native evidence. There is no artifact upload or external service integration.

Local parser-only check (does not inspect host mounts or run native code):

```sh
python3 -B -m unittest -v test_isolation
```

Native tests must run only inside the described container. Successful hosted x86_64 evidence covers that ABI; it does not establish results on another architecture or authorize any production invocation.
