"""Synthetic mount and bundle rejection tests; no host inspection or network."""
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch
from mount_policy import check_mounts
from prepare_bundle import FILES, stage

BASE = '''1 0 0:1 / / ro - overlay overlay ro
2 1 8:1 /home/runner/work/public/public/.ci/pure-proc-v5 /bundle ro - ext4 /dev/root rw
3 1 0:2 / /tmp rw,nosuid,nodev - tmpfs tmpfs rw
4 1 0:3 / /proc rw - proc proc rw
5 1 0:4 / /sys/fs/cgroup ro - cgroup2 cgroup ro
'''

class IsolationTests(unittest.TestCase):
    def test_only_bundle_bind_allows_runner_source_path(self):
        self.assertEqual(check_mounts(BASE)['approved_data_bind_count'], 1)

    def test_sensitive_and_extra_mounts_rejected(self):
        for point in ('/var/run/docker.sock', '/etc/shadow', '/root/.ssh', '/home/runner',
                      '/app/config', '/data', '/extra', '/bundle/nested'):
            with self.subTest(point=point), self.assertRaises(ValueError):
                check_mounts(BASE + '6 1 8:1 /sensitive ' + point + ' ro - ext4 /dev/root rw\n')

    def test_duplicate_bundle_mount_rejected(self):
        with self.assertRaises(ValueError):
            check_mounts(BASE + '6 1 8:1 /other /bundle ro - ext4 /dev/root rw\n')

    def test_writable_bundle_or_root_rejected(self):
        for original in ('/bundle ro', '/ ro'):
            with self.subTest(original=original), self.assertRaises(ValueError):
                check_mounts(BASE.replace(original, original[:-2] + 'rw'))

    def test_noexec_tmp_rejected(self):
        with self.assertRaises(ValueError):
            check_mounts(BASE.replace('/tmp rw,nosuid,nodev', '/tmp rw,nosuid,nodev,noexec'))

    def test_extra_file_rejected_before_copy(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'extra').write_text('synthetic', encoding='ascii')
            with self.assertRaises(ValueError):
                stage(root, root / 'target')

    def test_symlink_directory_rejected(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            with patch.object(Path, 'is_symlink', return_value=True), self.assertRaises(ValueError):
                stage(root, root / 'target')

    def test_symlink_file_rejected_before_manifest_read(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / 'source'
            root.mkdir()
            for name in FILES | {'SHA256SUMS.txt'}:
                (root / name).write_text('synthetic', encoding='ascii')
            if os.name == 'posix':
                (root / 'proc_only.py').unlink()
                (root / 'proc_only.py').symlink_to(Path(directory) / 'outside')
                with self.assertRaises(ValueError):
                    stage(root, Path(directory) / 'target')
            else:
                with patch.object(Path, 'is_symlink', lambda p: p.name == 'proc_only.py'), self.assertRaises(ValueError):
                    stage(root, Path(directory) / 'target')

if __name__ == '__main__':
    unittest.main(verbosity=2)
