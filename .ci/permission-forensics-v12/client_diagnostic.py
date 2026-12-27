"""Allowlisted protocol core for synthetic empty-table experiments only."""

import json
import os
import re
import select
import subprocess
import time
import uuid

SCHEMA_SQL = "SELECT COALESCE(json_agg(x), '[]'::json) FROM (SELECT marker, flag FROM probe_state) x;"

BEGIN = 'BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;'

SETS = ("SET LOCAL statement_timeout = '8s';", "SET LOCAL lock_timeout = '2s';")

PER_SOURCE = 256 * 1024

TOTAL = 2 * 1024 * 1024

CLIENT_PHASES = frozenset({
    'UNKNOWN', 'CLIENT_START', 'CLIENT_STARTED', 'SCHEMA_BEGIN',
    'SCHEMA_SET_STATEMENT_TIMEOUT', 'SCHEMA_SET_LOCK_TIMEOUT', 'SCHEMA_SELECT',
    'SCHEMA_COMMIT', 'SOURCE_BEGIN', 'SOURCE_SET_STATEMENT_TIMEOUT',
    'SOURCE_SET_LOCK_TIMEOUT', 'SOURCE_SELECT', 'SOURCE_COMMIT',
    'CLIENT_FINISH', 'COMPLETE',
})

SAFE_SQLSTATES = frozenset({
    '08000', '08001', '08003', '08004', '08006', '08007', '08P01',
    '28000', '28P01', '3D000', '3F000', '42501', '42P01', '42703',
    '42601', '40001', '40P01', '55P03', '57014', '25000', '25P01',
    '25006', '25P02', '22023', '53200', '53300', '53400', '58030', 'XX000',
})

def classify_client_stderr(raw):
    """Return only closed categories and an explicitly formatted allowed code.

    This classifies the received client stream, not the underlying root cause.
    Raw text, identifiers, paths and arbitrary five-character tokens are lost.
    """
    if not isinstance(raw, bytes) or not raw:
        return ('UNKNOWN', 'UNKNOWN')
    # Only the literal stdin prefix is recognized; no filename/path is retained.
    raw = re.sub(rb'^psql:<stdin>:[0-9]{1,9}:[ \t]*', b'', raw[:4096], flags=re.M)
    errors = re.findall(rb'^(?:ERROR|FATAL|PANIC):[^\r\n]*', raw, re.M)
    if errors:
        codes = set(re.findall(rb'^(?:ERROR|FATAL|PANIC):[ \t]+([0-9A-Z]{5}):', b'\n'.join(errors), re.M))
        if len(codes) == 1:
            code = next(iter(codes)).decode('ascii')
            if code in SAFE_SQLSTATES:
                return ('SQLSTATE_FORMAT_ALLOWED', code)
        return ('ERROR_FORMAT', 'UNKNOWN')
    # Recognized errors outrank notices/warnings in the same received batch.
    if re.search(rb'^psql: error:', raw, re.M):
        return ('CLIENT_ERROR_FORMAT', 'UNKNOWN')
    if re.search(rb'^(?:docker|env):', raw, re.M):
        return ('WRAPPER_ERROR_FORMAT', 'UNKNOWN')
    if re.search(rb'^(?:WARNING|NOTICE):', raw, re.M):
        codes = set(re.findall(rb'^(?:WARNING|NOTICE):[ \t]+([0-9A-Z]{5}):', raw, re.M))
        if len(codes) == 1:
            code = next(iter(codes)).decode('ascii')
            if code in SAFE_SQLSTATES:
                return ('SQLSTATE_FORMAT_ALLOWED', code)
        return ('WARNING_OR_NOTICE_FORMAT', 'UNKNOWN')
    return ('STDERR_UNCLASSIFIED', 'UNKNOWN')

class Stop(Exception):
    def __init__(self, code, detail=None):
        self.code = code
        self.detail = detail

def require(condition, code):
    if not condition:
        raise Stop(code)

def check_time(clock, deadline):
    require(clock.monotonic() < deadline, 'DEADLINE_EXCEEDED')

def strict_json(text):
    def obj(pairs):
        result = {}
        for key, value in pairs:
            require(key not in result, 'DUPLICATE_JSON_KEY')
            result[key] = value
        return result
    def invalid(value):
        raise Stop('NONFINITE_JSON')
    return json.loads(text, object_pairs_hook=obj, parse_constant=invalid)

class PsqlSession:
    def __init__(self, clock=time, access=None):
        self.clock = clock
        self.access = access
        self.process = None
        self.bytes_total = 0
        self.bytes_source = 0
        self.in_source = False
        self.serial = 0
        self.nonce = uuid.uuid4().hex
        self.diagnostic_phase = 'UNKNOWN'
        self.last_echo_confirmed_phase = 'UNKNOWN'
        self.echo_confirmed_count = 0
        self.client_started = False
        self.stderr_seen = False
        self.stderr_category = 'UNKNOWN'
        self.reported_sqlstate = 'UNKNOWN'
        self.startup_error_class = 'UNKNOWN'
        self.schema_result_validated = False
        self.schema_commit_echo_confirmed = False
        self.finish_confirmed = False

    def set_diagnostic_phase(self, phase):
        require(phase in CLIENT_PHASES, 'CLIENT_DIAGNOSTIC_PHASE_INVALID')
        self.diagnostic_phase = phase

    def mark_schema_validated(self):
        self.schema_result_validated = True

    def diagnostic_snapshot(self):
        # Capture before close/kill; a cleanup-induced code is not the failure code.
        rc = 'UNKNOWN'
        if self.process is not None:
            try:
                value = self.process.poll()
                if type(value) is int and -(2 ** 31) <= value < 2 ** 32:
                    rc = value
            except Exception:
                pass
        return {
            'phase': self.diagnostic_phase if self.diagnostic_phase in CLIENT_PHASES else 'UNKNOWN',
            'last_echo_confirmed_phase': self.last_echo_confirmed_phase if self.last_echo_confirmed_phase in CLIENT_PHASES else 'UNKNOWN',
            'echo_confirmed_count': self.echo_confirmed_count,
            'client_started': self.client_started,
            'client_exit_code_before_cleanup': rc,
            'stderr_seen': self.stderr_seen,
            'stderr_category': self.stderr_category,
            'reported_sqlstate': self.reported_sqlstate,
            'startup_error_class': self.startup_error_class,
            'schema_result_validated': self.schema_result_validated,
            'schema_commit_echo_confirmed': self.schema_commit_echo_confirmed,
            'finish_confirmed': self.finish_confirmed,
        }

    def account(self, size):
        self.bytes_total += size
        self.bytes_source += size if self.in_source else 0
        require(self.bytes_total <= TOTAL, 'TRANSPORT_TOTAL_LIMIT')
        require(not self.in_source or self.bytes_source <= PER_SOURCE, 'TRANSPORT_SOURCE_LIMIT')

    def start_source(self):
        self.in_source = True
        self.bytes_source = 0

    def exchange(self, sql, end):
        check_time(self.clock, end)
        self.serial += 1
        marker = ('E2378_' + self.nonce + '_' + str(self.serial)).encode()
        self.process.stdin.write(sql.encode() + b'\n\\echo ' + marker + b'\n')
        self.process.stdin.flush()
        data = b''
        while True:
            check_time(self.clock, end)
            ready, _, _ = select.select([self.process.stdout, self.process.stderr], [], [], min(.02, end - self.clock.monotonic()))
            if self.process.stderr in ready:
                stderr = os.read(self.process.stderr.fileno(), 4096)
                if stderr:
                    self.stderr_seen = True
                    self.stderr_category, self.reported_sqlstate = classify_client_stderr(stderr)
                    raise Stop('NONEMPTY_STDERR')
            if self.process.stdout in ready:
                chunk = os.read(self.process.stdout.fileno(), 4096)
                require(bool(chunk), 'PSQL_EOF_OR_FAILURE')
                self.account(len(chunk)); data += chunk
                lines = data.splitlines()
                if data.endswith(b'\n') and lines and lines[-1] == marker:
                    self.last_echo_confirmed_phase = self.diagnostic_phase
                    self.echo_confirmed_count += 1
                    return b'\n'.join(lines[:-1]).decode('utf-8', 'strict')
            require(self.process.poll() is None, 'PSQL_EXITED')

    def execute(self, sql, end):
        prefix = 'SOURCE_' if self.in_source else 'SCHEMA_'
        suffix = ('BEGIN' if sql == BEGIN else 'SET_STATEMENT_TIMEOUT' if sql == SETS[0] else
                  'SET_LOCK_TIMEOUT' if sql == SETS[1] else 'COMMIT' if sql == 'COMMIT;' else None)
        self.set_diagnostic_phase(prefix + suffix if suffix is not None else 'UNKNOWN')
        require(not self.exchange(sql, end).strip(), 'UNEXPECTED_COMMAND_OUTPUT')
        if not self.in_source and sql == 'COMMIT;':
            self.schema_commit_echo_confirmed = True

    def query(self, sql, end):
        self.set_diagnostic_phase('SOURCE_SELECT' if self.in_source else 'SCHEMA_SELECT' if sql == SCHEMA_SQL else 'UNKNOWN')
        text = self.exchange(sql, end)
        return strict_json(text)

    def finish(self, end):
        self.set_diagnostic_phase('CLIENT_FINISH')
        check_time(self.clock, end)
        self.process.stdin.write(b'\\q\n'); self.process.stdin.flush()
        stdout, stderr = self.process.communicate(timeout=max(.001, end - self.clock.monotonic()))
        if stderr:
            self.stderr_seen = True
            self.stderr_category, self.reported_sqlstate = classify_client_stderr(stderr)
        require(self.process.returncode == 0 and not stdout and not stderr, 'PSQL_FINAL_STATUS_UNKNOWN')
        self.finish_confirmed = True
        self.set_diagnostic_phase('COMPLETE')

    def close(self, successful):
        if self.process is not None and self.process.poll() is None:
            # Only this diagnostic docker client, never App/DB containers or server backends.
            self.process.kill()
        for handle in (() if self.process is None else (self.process.stdin,self.process.stdout,self.process.stderr)):
            if handle is not None:
                handle.close()
