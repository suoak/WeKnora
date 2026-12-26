"""Sanitized pure-proc extraction from candidate remote_entry.py (exact AST segments).
No SQL, no DB driver, no SSH channel, no credentials, no production identities.
"""
import os
import re
import time

MAX_PROVEN_EXITED_PROCS = 64


PROC_STAT_MAX_BYTES = 4096


PROC_CMDLINE_MAX_BYTES = 131072


PROC_LOCK_BASENAMES = ('.resource-execution.lock', '.stage.lock')


PROC_CONFLICT_PATTERN = re.compile(
    r'budget-(app|fe)|run_app_stage|run_app_replace|run_fe_stage|run_fe_replace|'
    r'knowhub_retention|upstream-v091-release-material|build-prod|pg_dump|'
    r'pg_basebackup|pg_restore|go build|go test', re.I
)


PROC_DEAD_STATES = ('Z', 'X', 'x')


PROC_SUPPORTED_ABIS = frozenset({
    ('linux', 'x86_64', 8, 'little'),
    ('linux', 'aarch64', 8, 'little'),
    ('linux', 'arm64', 8, 'little'),
})


PROC_DIRENT64_RECLEN_OFFSET = 16


PROC_DIRENT64_NAME_OFFSET = 19


PROC_DIRENT64_MIN_RECLEN = 20


def _check_proc_abi(sysname=None, machine=None, ptr_size=None, byteorder=None, has_readdir64=None):
    """Fail-closed ABI guard; refuses non-allowlisted platforms or missing readdir64."""
    import ctypes
    import sys as _sys
    if sysname is None:
        if not hasattr(os, 'uname'):
            return (False, 'PROC_ABI_UNSUPPORTED')
        sysname = os.uname().sysname
    if machine is None:
        machine = os.uname().machine
    if ptr_size is None:
        ptr_size = ctypes.sizeof(ctypes.c_void_p)
    if byteorder is None:
        byteorder = _sys.byteorder
    abi_key = (str(sysname).lower(), str(machine).lower(), ptr_size, str(byteorder).lower())
    if abi_key not in PROC_SUPPORTED_ABIS:
        return (False, 'PROC_ABI_UNSUPPORTED')
    if ctypes.sizeof(ctypes.c_uint16) != 2 or ctypes.sizeof(ctypes.c_int) != 4:
        return (False, 'PROC_ABI_UNSUPPORTED')
    if has_readdir64 is None:
        try:
            libc = ctypes.CDLL(None, use_errno=True)
            has_readdir64 = getattr(libc, 'readdir64', None) is not None
        except Exception:
            return (False, 'PROC_ABI_UNSUPPORTED')
    if not has_readdir64:
        return (False, 'PROC_ABI_UNSUPPORTED')
    return (True, None)


def _load_linux_libc():
    """Load fdopendir/readdir64/closedir strictly after ABI guard; NO readdir fallback."""
    ok, reason = _check_proc_abi()
    if not ok:
        raise OSError(reason)
    import ctypes
    libc = ctypes.CDLL(None, use_errno=True)
    fdopendir = libc.fdopendir
    fdopendir.argtypes = [ctypes.c_int]
    fdopendir.restype = ctypes.c_void_p
    readdir64 = getattr(libc, 'readdir64', None)
    if readdir64 is None:
        raise OSError('PROC_ABI_UNSUPPORTED')
    readdir64.argtypes = [ctypes.c_void_p]
    readdir64.restype = ctypes.c_void_p
    closedir = libc.closedir
    closedir.argtypes = [ctypes.c_void_p]
    closedir.restype = ctypes.c_int
    return ctypes, fdopendir, readdir64, closedir


class _PosixProcFS:
    def abi_check(self):
        if not (os.name == 'posix' and hasattr(os, 'O_DIRECTORY') and
                hasattr(os, 'O_CLOEXEC') and os.open in os.supports_dir_fd and
                os.readlink in os.supports_dir_fd and os.listdir in os.supports_fd):
            return (False, 'PROC_UNSUPPORTED_PROCFS')
        return _check_proc_abi()

    def supported(self):
        return self.abi_check()[0]

    def getpid(self):
        return os.getpid()

    def getppid(self):
        return os.getppid()

    def list_pids(self):
        return os.listdir('/proc')

    def open_dir(self, path, dir_fd=None):
        flags = os.O_RDONLY | os.O_DIRECTORY | os.O_CLOEXEC
        if dir_fd is None:
            return os.open(path, flags)
        return os.open(path, flags, dir_fd=dir_fd)

    def close(self, fd):
        os.close(fd)

    def list_dir(self, dir_fd):
        return os.listdir(dir_fd)

    def open_fd_dir_and_list(self, proc_fd, is_self):
        """Return (raw_fd, names, close_handle).

        For self_pid, use libc fdopendir/readdir directly on raw_fd so no
        internal dup() temporary FD is created (unlike CPython os.listdir(fd)).
        """
        raw_fd = self.open_dir('fd', dir_fd=proc_fd)
        if not is_self:
            try:
                names = os.listdir(raw_fd)
                return (raw_fd, names, ('fd', raw_fd))
            except BaseException:
                os.close(raw_fd)
                raise
        try:
            ctypes, fdopendir, readdir64, closedir = _load_linux_libc()
        except Exception as exc:
            os.close(raw_fd)
            raise OSError('PROC_SELF_FD_ENUM_UNAVAILABLE') from exc
        ctypes.set_errno(0)
        dirp = fdopendir(raw_fd)
        if not dirp:
            err = ctypes.get_errno()
            os.close(raw_fd)
            if err in (2, 3):  # ENOENT / ESRCH
                raise FileNotFoundError(err, os.strerror(err))
            if err in (1, 13):  # EPERM / EACCES
                raise PermissionError(err, os.strerror(err))
            raise OSError(err, os.strerror(err))
        # dirp now owns raw_fd; closedir() closes raw_fd in close_fd_dir().
        close_handle = ('dirp', dirp, closedir)
        names = []
        try:
            while True:
                ctypes.set_errno(0)
                ent = readdir64(dirp)
                if not ent:
                    err = ctypes.get_errno()
                    if err != 0:
                        if err in (2, 3):
                            raise FileNotFoundError(err, os.strerror(err))
                        if err in (1, 13):
                            raise PermissionError(err, os.strerror(err))
                        raise OSError(err, os.strerror(err))
                    break
                # Linux dirent64 verified by _check_proc_abi() (readdir64 only).
                reclen = ctypes.c_uint16.from_address(ent + PROC_DIRENT64_RECLEN_OFFSET).value
                if reclen < PROC_DIRENT64_MIN_RECLEN:
                    raise OSError('PROC_DIRENT_INVALID')
                raw_name = ctypes.string_at(
                    ent + PROC_DIRENT64_NAME_OFFSET, reclen - PROC_DIRENT64_NAME_OFFSET
                ).split(b'\x00', 1)[0]
                if raw_name in (b'.', b'..'):
                    continue
                if not raw_name.isdigit():
                    raise OSError('PROC_DIRENT_INVALID')
                names.append(raw_name.decode('ascii'))
            return (raw_fd, names, close_handle)
        except BaseException:
            self.close_fd_dir(close_handle)
            raise

    def close_fd_dir(self, close_handle):
        kind = close_handle[0]
        if kind == 'fd':
            os.close(close_handle[1])
        else:
            rc = close_handle[2](close_handle[1])
            if rc != 0:
                raise OSError('PROC_CLOSEDIR_FAILED')

    def readlink(self, name, dir_fd):
        return os.readlink(name, dir_fd=dir_fd)

    def read_file(self, dir_fd, name, limit):
        fd = os.open(name, os.O_RDONLY | os.O_CLOEXEC, dir_fd=dir_fd)
        try:
            chunks = []
            total = 0
            while True:
                chunk = os.read(fd, min(8192, limit + 1 - total))
                if not chunk:
                    break
                chunks.append(chunk)
                total += len(chunk)
                if total > limit:
                    raise OverflowError('PROC_FILE_LIMIT')
            return b''.join(chunks)
        finally:
            os.close(fd)


_PROCFS = _PosixProcFS()


def _parse_proc_stat(raw):
    """Parse (state, num_threads, starttime) from Linux /proc/<pid>/stat."""
    if not isinstance(raw, (bytes, bytearray)):
        return None
    idx = raw.rfind(b')')
    if idx < 0:
        return None
    fields = raw[idx + 1:].split()
    # Field 3 is state -> fields[0]; field 20 is num_threads -> fields[17]; field 22 is starttime -> fields[19].
    if len(fields) < 20 or len(fields[0]) != 1:
        return None
    try:
        state = fields[0].decode('ascii')
        num_threads = int(fields[17].decode('ascii'))
        starttime = int(fields[19].decode('ascii'))
    except (UnicodeDecodeError, ValueError):
        return None
    if not ('A' <= state <= 'Z' or 'a' <= state <= 'z') or num_threads < 1 or starttime < 0:
        return None
    return (state, num_threads, starttime)


def _record_exited(coverage, stage):
    coverage['proven_exited'][stage] = coverage['proven_exited'].get(stage, 0) + 1
    if sum(coverage['proven_exited'].values()) > MAX_PROVEN_EXITED_PROCS:
        coverage['unknowns'].append('PROC_EXITED_CHURN_LIMIT')
        return False
    return True


def _verify_zombie_group_exited(procfs, proc_fd, pid, start_before, num_threads, stage, coverage):
    """Never assume a zombie/dead leader means the whole thread group exited.

    Require num_threads == 1, /proc/<pid>/task either gone or strictly [pid],
    and a final pinned stat confirming the sole task is still Z/X/x with the
    same starttime (or completely reaped).
    """
    if num_threads != 1:
        coverage['thread_group_unknown'] += 1
        coverage['unknowns'].append('PROC_ZOMBIE_LEADER_THREAD_GROUP_UNKNOWN')
        return False
    task_fd = None
    try:
        task_fd = procfs.open_dir('task', dir_fd=proc_fd)
        task_names = procfs.list_dir(task_fd)
    except (FileNotFoundError, ProcessLookupError):
        return _record_exited(coverage, stage + '_group_gone')
    except PermissionError:
        coverage['permission_denied'][stage + '_task'] = 1
        coverage['unknowns'].append('PROC_PERMISSION_DENIED')
        return False
    except OSError:
        coverage['unknowns'].append('PROC_UNEXPECTED_OS_ERROR')
        return False
    finally:
        if task_fd is not None:
            procfs.close(task_fd)
    if task_names != [pid]:
        coverage['thread_group_unknown'] += 1
        coverage['unknowns'].append('PROC_ZOMBIE_LEADER_THREAD_GROUP_UNKNOWN')
        return False
    try:
        raw_final = procfs.read_file(proc_fd, 'stat', PROC_STAT_MAX_BYTES)
    except (FileNotFoundError, ProcessLookupError):
        return _record_exited(coverage, stage + '_reaped')
    except PermissionError:
        coverage['permission_denied'][stage + '_stat_final'] = 1
        coverage['unknowns'].append('PROC_PERMISSION_DENIED')
        return False
    except OverflowError:
        coverage['unknowns'].append('PROC_STAT_UNREADABLE_UNKNOWN')
        return False
    except OSError:
        coverage['unknowns'].append('PROC_UNEXPECTED_OS_ERROR')
        return False
    stat_final = _parse_proc_stat(raw_final)
    if stat_final is None:
        coverage['unknowns'].append('PROC_STAT_UNREADABLE_UNKNOWN')
        return False
    state_final, threads_final, start_final = stat_final
    if start_before is not None and start_final != start_before:
        coverage['pid_reused'] += 1
        coverage['unknowns'].append('PROC_PID_REUSED_COVERAGE_UNKNOWN')
        return False
    if state_final not in PROC_DEAD_STATES or threads_final != 1:
        coverage['thread_group_unknown'] += 1
        coverage['unknowns'].append('PROC_ZOMBIE_LEADER_THREAD_GROUP_UNKNOWN')
        return False
    return _record_exited(coverage, stage + '_single_thread_zombie')


def _classify_vanished(procfs, proc_fd, pid, stage, start_before, coverage):
    """Single non-looping stat recheck on the pinned task dir_fd."""
    try:
        raw = procfs.read_file(proc_fd, 'stat', PROC_STAT_MAX_BYTES)
    except (FileNotFoundError, ProcessLookupError):
        return _record_exited(coverage, stage)
    except PermissionError:
        coverage['permission_denied'][stage + '_recheck'] = 1
        coverage['unknowns'].append('PROC_PERMISSION_DENIED')
        return False
    except OverflowError:
        coverage['unknowns'].append('PROC_STAT_UNREADABLE_UNKNOWN')
        return False
    except OSError:
        coverage['unknowns'].append('PROC_UNEXPECTED_OS_ERROR')
        return False
    stat_after = _parse_proc_stat(raw)
    if stat_after is None:
        coverage['unknowns'].append('PROC_STAT_UNREADABLE_UNKNOWN')
        return False
    state_after, num_threads_after, start_after = stat_after
    if start_before is not None and start_after != start_before:
        coverage['pid_reused'] += 1
        coverage['unknowns'].append('PROC_PID_REUSED_COVERAGE_UNKNOWN')
        return False
    if state_after in PROC_DEAD_STATES:
        return _verify_zombie_group_exited(procfs, proc_fd, pid, start_before, num_threads_after, stage, coverage)
    coverage['transients'][stage] = 1
    coverage['unknowns'].append('PROC_TRANSIENT_CONFLICT_COVERAGE_UNKNOWN')
    return False


def process_conflicts(deadline=None, clock=time, procfs=None):
    fs = _PROCFS if procfs is None else procfs
    coverage = {
        'reasons': [],
        'unknowns': [],
        'transients': {},
        'proven_exited': {},
        'pid_reused': 0,
        'thread_group_unknown': 0,
        'permission_denied': {},
        'self_temp_fds_skipped': 0,
    }
    if hasattr(fs, 'abi_check'):
        abi_ok, abi_reason = fs.abi_check()
        if not abi_ok:
            coverage['unknowns'].append(abi_reason or 'PROC_ABI_UNSUPPORTED')
            return coverage
    elif not fs.supported():
        coverage['unknowns'].append('PROC_UNSUPPORTED_PROCFS')
        return coverage
    self_pid = str(fs.getpid())
    own = {self_pid, str(fs.getppid())}
    for pid in fs.list_pids():
        if deadline is not None:
            check_time(clock, deadline)
        if not pid.isdigit():
            continue
        proc_fd = None
        fd_close = None
        try:
            stage = 'proc_dir'
            try:
                proc_fd = fs.open_dir('/proc/' + pid)
            except (FileNotFoundError, ProcessLookupError):
                if not _record_exited(coverage, 'proc_dir'):
                    return coverage
                continue
            except PermissionError:
                coverage['permission_denied']['proc_dir'] = 1
                coverage['unknowns'].append('PROC_PERMISSION_DENIED')
                return coverage
            except OSError:
                coverage['unknowns'].append('PROC_UNEXPECTED_OS_ERROR')
                return coverage

            stage = 'stat_before'
            try:
                stat_before = _parse_proc_stat(fs.read_file(proc_fd, 'stat', PROC_STAT_MAX_BYTES))
            except (FileNotFoundError, ProcessLookupError):
                if not _record_exited(coverage, 'stat_before'):
                    return coverage
                continue
            except PermissionError:
                coverage['permission_denied']['stat_before'] = 1
                coverage['unknowns'].append('PROC_PERMISSION_DENIED')
                return coverage
            except OverflowError:
                coverage['unknowns'].append('PROC_STAT_UNREADABLE_UNKNOWN')
                return coverage
            except OSError:
                coverage['unknowns'].append('PROC_UNEXPECTED_OS_ERROR')
                return coverage
            if stat_before is None:
                coverage['unknowns'].append('PROC_STAT_UNREADABLE_UNKNOWN')
                return coverage
            state_before, num_threads_before, start_before = stat_before
            if state_before in PROC_DEAD_STATES:
                if not _verify_zombie_group_exited(
                    fs, proc_fd, pid, start_before, num_threads_before, 'stat_before', coverage
                ):
                    return coverage
                continue

            stage = 'fd_directory'
            try:
                fd_dir_fd, names, fd_close = fs.open_fd_dir_and_list(proc_fd, pid == self_pid)
            except (FileNotFoundError, ProcessLookupError):
                if not _classify_vanished(fs, proc_fd, pid, 'fd_directory', start_before, coverage):
                    return coverage
                continue
            except PermissionError:
                coverage['permission_denied']['fd_directory'] = 1
                coverage['unknowns'].append('PROC_PERMISSION_DENIED')
                return coverage
            except OSError:
                coverage['unknowns'].append('PROC_UNEXPECTED_OS_ERROR')
                return coverage

            own_temp_fds = {str(proc_fd), str(fd_dir_fd)} if pid == self_pid else set()
            exited_in_fd = False
            for name in names:
                if deadline is not None:
                    check_time(clock, deadline)
                if name in own_temp_fds:
                    coverage['self_temp_fds_skipped'] += 1
                    continue
                stage = 'fd_link'
                try:
                    target = fs.readlink(name, fd_dir_fd)
                except (FileNotFoundError, ProcessLookupError):
                    if not _classify_vanished(fs, proc_fd, pid, 'fd_link', start_before, coverage):
                        return coverage
                    exited_in_fd = True
                    break
                except PermissionError:
                    coverage['permission_denied']['fd_link'] = 1
                    coverage['unknowns'].append('PROC_PERMISSION_DENIED')
                    return coverage
                except OSError:
                    coverage['unknowns'].append('PROC_UNEXPECTED_OS_ERROR')
                    return coverage
                if os.path.basename(target) in PROC_LOCK_BASENAMES:
                    coverage['reasons'].append('LOCK_HELD')
                    return coverage
            if exited_in_fd:
                continue

            if pid not in own:
                stage = 'cmdline'
                try:
                    raw_cmd = fs.read_file(proc_fd, 'cmdline', PROC_CMDLINE_MAX_BYTES)
                except (FileNotFoundError, ProcessLookupError):
                    if not _classify_vanished(fs, proc_fd, pid, 'cmdline', start_before, coverage):
                        return coverage
                    continue
                except PermissionError:
                    coverage['permission_denied']['cmdline'] = 1
                    coverage['unknowns'].append('PROC_PERMISSION_DENIED')
                    return coverage
                except OverflowError:
                    coverage['unknowns'].append('PROC_CMDLINE_LIMIT_UNKNOWN')
                    return coverage
                except OSError:
                    coverage['unknowns'].append('PROC_UNEXPECTED_OS_ERROR')
                    return coverage
                command = raw_cmd.decode('utf-8', 'strict')
                if 'E2378_FIXED_DIAG_CANDIDATE_MARKER' not in command and PROC_CONFLICT_PATTERN.search(command):
                    coverage['reasons'].append('RELEASE_BACKUP_BUILD_PROCESS')
                    return coverage

            stage = 'stat_after'
            try:
                stat_after = _parse_proc_stat(fs.read_file(proc_fd, 'stat', PROC_STAT_MAX_BYTES))
            except (FileNotFoundError, ProcessLookupError):
                if not _record_exited(coverage, 'stat_after'):
                    return coverage
                continue
            except PermissionError:
                coverage['permission_denied']['stat_after'] = 1
                coverage['unknowns'].append('PROC_PERMISSION_DENIED')
                return coverage
            except OverflowError:
                coverage['unknowns'].append('PROC_STAT_UNREADABLE_UNKNOWN')
                return coverage
            except OSError:
                coverage['unknowns'].append('PROC_UNEXPECTED_OS_ERROR')
                return coverage
            if stat_after is None:
                coverage['unknowns'].append('PROC_STAT_UNREADABLE_UNKNOWN')
                return coverage
            state_after, num_threads_after, start_after = stat_after
            if start_after != start_before:
                coverage['pid_reused'] += 1
                coverage['unknowns'].append('PROC_PID_REUSED_COVERAGE_UNKNOWN')
                return coverage
            if state_after in PROC_DEAD_STATES and num_threads_after != 1:
                coverage['thread_group_unknown'] += 1
                coverage['unknowns'].append('PROC_ZOMBIE_LEADER_THREAD_GROUP_UNKNOWN')
                return coverage
        finally:
            close_err = None
            if fd_close is not None:
                try:
                    fs.close_fd_dir(fd_close)
                except Exception as exc:
                    close_err = exc
            if proc_fd is not None:
                fs.close(proc_fd)
            if close_err is not None:
                raise close_err
    return coverage


class Stop(Exception):
    def __init__(self, code, detail=None):
        self.code = code
        self.detail = detail


def require(condition, code):
    if not condition:
        raise Stop(code)


def check_time(clock, deadline):
    require(clock.monotonic() < deadline, 'DEADLINE_EXCEEDED')
