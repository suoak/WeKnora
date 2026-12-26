"""Only run inside a pre-provisioned, disposable, network-disabled Linux sandbox."""
import ctypes
import fcntl
import json
import os
from pathlib import Path
import platform
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

if sys.platform != 'linux':
    raise SystemExit('Linux required; no skips counted as success')

import proc_only as scanner

ABI_C = r"""
#define _GNU_SOURCE
#include <stddef.h>
#include <stdio.h>
#include <dirent.h>
int main(void) {
  printf("%zu %zu %zu %zu %zu\n", sizeof(void *),
    offsetof(struct dirent64, d_reclen), offsetof(struct dirent64, d_name),
    offsetof(struct dirent, d_reclen), offsetof(struct dirent, d_name));
  return 0;
}
"""

HOLDER_C = r"""
#include <fcntl.h>
#include <pthread.h>
#include <stdlib.h>
#include <sys/file.h>
#include <unistd.h>
static const char *lock_path, *ready_path;
static void *hold(void *arg) {
  (void)arg;
  int fd = open(lock_path, O_CREAT | O_RDWR, 0600);
  if (fd < 0 || flock(fd, LOCK_EX | LOCK_NB) != 0) _exit(2);
  int r = open(ready_path, O_CREAT | O_WRONLY | O_EXCL, 0600);
  if (r < 0 || write(r, "ready", 5) != 5) _exit(3);
  close(r);
  sleep(30);
  return NULL;
}
int main(int argc, char **argv) {
  if (argc != 4) return 1;
  lock_path = argv[1]; ready_path = argv[2];
  if (argv[3][0] == 'z') {
    pthread_t t;
    if (pthread_create(&t, NULL, hold, NULL) != 0) return 4;
    pthread_exit(NULL);
  }
  hold(NULL);
  return 0;
}
"""

EVIDENCE = {
    'abi': None,
    'self_locks_detected': [],
    'other_locks_detected': [],
    'zombie_leader': None,
    'legacy_listdir_dup_count': None,
    'self_fd_leak': None,
    'negative_abi_guard': None,
}


def existing_fds():
    result = set()
    for name in os.listdir('/proc/self/fd'):
        try:
            os.fstat(int(name))
        except OSError:
            continue
        result.add(int(name))
    return result


def scan(pid):
    with patch.object(scanner._PROCFS, 'list_pids', return_value=[str(pid)]):
        return scanner.process_conflicts(deadline=time.monotonic() + 2)


class NativeTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        cls.root = Path(cls.tmp.name)
        for name, source in [('abi', ABI_C), ('holder', HOLDER_C)]:
            src = cls.root / (name + '.c')
            src.write_text(source, encoding='ascii')
            result = subprocess.run(
                ['gcc', '-Wall', '-Wextra', '-Werror', '-pthread', str(src), '-o', str(cls.root / name)],
                capture_output=True, timeout=20,
            )
            if result.returncode != 0:
                raise AssertionError('Synthetic helper compilation failed; test unavailable is failure')

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()
        print('NATIVE_EVIDENCE=' + json.dumps(EVIDENCE, sort_keys=True))

    def test_abi_readdir64_only_and_offsets_match(self):
        raw = subprocess.check_output([str(self.root / 'abi')], timeout=2)
        ptr_size, off64_len, off64_name, off_len, off_name = map(int, raw.split())
        self.assertEqual(ptr_size, ctypes.sizeof(ctypes.c_void_p))
        libc = ctypes.CDLL(None, use_errno=True)
        has_readdir64 = getattr(libc, 'readdir64', None) is not None
        self.assertTrue(has_readdir64, 'readdir64 symbol missing; fallback prohibited')
        self.assertEqual(
            (off64_len, off64_name),
            (scanner.PROC_DIRENT64_RECLEN_OFFSET, scanner.PROC_DIRENT64_NAME_OFFSET),
            'dirent64 offsets mismatch candidate constants',
        )
        abi_ok, abi_reason = scanner._PROCFS.abi_check()
        self.assertTrue(abi_ok, f'abi_check failed: {abi_reason}')
        self.assertTrue(scanner._PROCFS.supported())
        # Verify unsupported / missing-readdir64 fails closed.
        neg = scanner._check_proc_abi('Linux', 'x86_64', 8, 'little', False)
        self.assertEqual(neg, (False, 'PROC_ABI_UNSUPPORTED'))
        EVIDENCE['abi'] = {
            'sysname': os.uname().sysname,
            'machine': os.uname().machine,
            'byteorder': sys.byteorder,
            'python': platform.python_version(),
            'pointer_size': ptr_size,
            'has_readdir64': has_readdir64,
            'dirent64_offsets': [off64_len, off64_name],
            'dirent_offsets': [off_len, off_name],
        }
        EVIDENCE['negative_abi_guard'] = list(neg)

    def test_f2_self_no_unknown_no_fd_leak(self):
        before = existing_fds()
        for _ in range(20):
            out = scan(os.getpid())
            self.assertEqual(out['reasons'], [])
            self.assertEqual(out['unknowns'], [])
            self.assertEqual(out['self_temp_fds_skipped'], 2)
        leaked = len(existing_fds() - before)
        self.assertEqual(existing_fds(), before)
        EVIDENCE['self_fd_leak'] = leaked

    def test_legacy_listdir_duplicate_is_observed(self):
        raw_fd = os.open('/proc/self/fd', os.O_RDONLY | os.O_DIRECTORY | os.O_CLOEXEC)
        try:
            names = os.listdir(raw_fd)
            vanished = []
            for name in names:
                try:
                    os.readlink(name, dir_fd=raw_fd)
                except FileNotFoundError:
                    vanished.append(name)
            self.assertGreaterEqual(len(vanished), 1, 'no CPython listdir duplicate observed')
            EVIDENCE['legacy_listdir_dup_count'] = len(vanished)
        finally:
            os.close(raw_fd)

    def test_self_real_locks_not_skipped(self):
        for basename in ('.stage.lock', '.resource-execution.lock'):
            with self.subTest(basename=basename):
                fd = os.open(self.root / basename, os.O_CREAT | os.O_RDWR, 0o600)
                try:
                    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    out = scan(os.getpid())
                    self.assertEqual(out['reasons'], ['LOCK_HELD'])
                    EVIDENCE['self_locks_detected'].append(basename)
                finally:
                    os.close(fd)

    def holder(self, mode, basename='.stage.lock'):
        directory = tempfile.TemporaryDirectory(dir=self.root)
        lock_path = Path(directory.name) / basename
        ready = Path(directory.name) / 'ready'
        child = subprocess.Popen(
            [str(self.root / 'holder'), str(lock_path), str(ready), mode],
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
        )
        return directory, child, lock_path, ready

    def verify_holder(self, mode, basename='.stage.lock'):
        directory, child, lock_path, ready = self.holder(mode, basename)
        try:
            end = time.monotonic() + 5
            while not ready.exists() and time.monotonic() < end:
                time.sleep(0.01)
            self.assertTrue(ready.exists(), 'synthetic holder readiness failed')
            fd = os.open(lock_path, os.O_RDWR)
            try:
                with self.assertRaises(BlockingIOError):
                    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            finally:
                os.close(fd)
            if mode == 'zombie':
                observed = None
                while time.monotonic() < end:
                    observed = scanner._parse_proc_stat(Path('/proc/' + str(child.pid) + '/stat').read_bytes())
                    if observed and observed[0] == 'Z' and observed[1] > 1:
                        break
                    time.sleep(0.01)
                self.assertIsNotNone(observed)
                self.assertEqual(observed[0], 'Z', 'zombie leader was not established')
                self.assertGreater(observed[1], 1, 'live sibling was not established')
                out = scan(child.pid)
                self.assertEqual(out['unknowns'], ['PROC_ZOMBIE_LEADER_THREAD_GROUP_UNKNOWN'])
                self.assertEqual(out['proven_exited'], {})
                EVIDENCE['zombie_leader'] = {
                    'state': observed[0],
                    'num_threads': observed[1],
                    'basename': basename,
                    'unknowns': out['unknowns'],
                }
            else:
                out = scan(child.pid)
                self.assertEqual(out['reasons'], ['LOCK_HELD'])
                EVIDENCE['other_locks_detected'].append(basename)
        finally:
            child.kill()
            child.wait(timeout=5)
            directory.cleanup()

    def test_other_process_real_lock_detected(self):
        for basename in ('.stage.lock', '.resource-execution.lock'):
            with self.subTest(basename=basename):
                self.verify_holder('single', basename)

    def test_f1_real_zombie_leader_live_lock_holder_stops(self):
        self.verify_holder('zombie', '.stage.lock')


if __name__ == '__main__':
    unittest.main(verbosity=2)
