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
                require(not stderr, 'NONEMPTY_STDERR')
            if self.process.stdout in ready:
                chunk = os.read(self.process.stdout.fileno(), 4096)
                require(bool(chunk), 'PSQL_EOF_OR_FAILURE')
                self.account(len(chunk)); data += chunk
                lines = data.splitlines()
                if data.endswith(b'\n') and lines and lines[-1] == marker:
                    return b'\n'.join(lines[:-1]).decode('utf-8', 'strict')
            require(self.process.poll() is None, 'PSQL_EXITED')

    def execute(self, sql, end):
        require(not self.exchange(sql, end).strip(), 'UNEXPECTED_COMMAND_OUTPUT')

    def query(self, sql, end):
        text = self.exchange(sql, end)
        return strict_json(text)

    def finish(self, end):
        check_time(self.clock, end)
        self.process.stdin.write(b'\\q\n'); self.process.stdin.flush()
        stdout, stderr = self.process.communicate(timeout=max(.001, end - self.clock.monotonic()))
        require(self.process.returncode == 0 and not stdout and not stderr, 'PSQL_FINAL_STATUS_UNKNOWN')

    def close(self, successful):
        if self.process is not None and self.process.poll() is None:
            # Only this diagnostic docker client, never App/DB containers or server backends.
            self.process.kill()
        for handle in (() if self.process is None else (self.process.stdin,self.process.stdout,self.process.stderr)):
            if handle is not None:
                handle.close()
