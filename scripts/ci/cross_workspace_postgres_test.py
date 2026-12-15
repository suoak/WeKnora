"""Run persisted workspace authorization tests against a disposable remote PG.

The existing pinned SSH connector supplies authentication. Only a uniquely named,
labelled test container is created and removed; no existing database is accessed.
The database port binds remote loopback and is forwarded over SSH to local loopback.
Credentials are generated for this invocation and never written to receipts.
"""
import argparse
import datetime
import hashlib
import json
import os
from pathlib import Path
import secrets
import select
import shlex
import socketserver
import subprocess
import threading
import uuid

from office_test_remote import connect


def remote(client, code, timeout=60):
    _, out, err = client.exec_command('python3 -u -c ' + shlex.quote(code), timeout=timeout)
    body, error = out.read(), err.read()
    status = out.channel.recv_exit_status()
    if status:
        # The remote scripts do not print credentials, even on a Docker failure.
        raise RuntimeError('Remote test operation failed: ' + error.decode()[-1500:])
    return json.loads(body)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--go', required=True, help='Go binary matching go.mod')
    parser.add_argument('--output', required=True, type=Path)
    parser.add_argument('--document-filter', action='store_true',
                        help='Also verify Web document ACL prefiltering on SQLite and PostgreSQL')
    parser.add_argument('--stream-evidence', action='store_true',
                        help='Also verify atomic pending stream evidence and terminal sealing')
    args = parser.parse_args()
    root = Path(__file__).resolve().parents[2]
    name = 'knowhub-cross-space-pg-' + uuid.uuid4().hex[:12]
    password = secrets.token_hex(24)
    receipt = {'started_at_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(),
               'container': name, 'status': 'FAIL'}
    receipt['source_sha256'] = {
        name: hashlib.sha256((root / name).read_bytes()).hexdigest()
        for name in ('internal/application/access/web_workspace.go',
                     'internal/types/knowledge_scope.go',
                     'internal/application/repository/web_workspace_access_test.go')
    }
    if args.document_filter:
        for source in ('internal/application/access/web_knowledge.go',
                       'internal/application/repository/web_knowledge_filter_test.go',
                       'internal/application/repository/chunk.go',
                       'internal/application/repository/message.go',
                       'internal/application/repository/web_history_marker_test.go'):
            receipt['source_sha256'][source] = hashlib.sha256((root / source).read_bytes()).hexdigest()
    args.output.mkdir(parents=True, exist_ok=True)
    if args.stream_evidence:
        for source in ('internal/application/repository/message_stream_evidence.go',
                       'internal/application/repository/message_stream_evidence_test.go',
                       'internal/application/repository/message.go',
                       'internal/types/message_stream_evidence.go'):
            receipt['source_sha256'][source] = hashlib.sha256((root / source).read_bytes()).hexdigest()
    # Dedicated test name is the only permissible Docker mutation target.
    with connect() as client:
        server = None
        try:
            image = 'paradedb/paradedb:v0.22.2-pg17'
            prepare = (
                "import json,os,socket,subprocess,time\n"
                "assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000\n"
                "assert os.statvfs('/mnt/sata0').f_bavail*os.statvfs('/mnt/sata0').f_frsize > 10*1024**3\n"
                "memory=dict(line.split(':',1) for line in open('/proc/meminfo'))\n"
                "assert int(memory['MemAvailable'].split()[0]) > 8*1024**2\n"
                f"name={name!r}; password={password!r}; image={image!r}\n"
                "subprocess.run(['docker','image','inspect',image],stdout=subprocess.DEVNULL,check=True,timeout=10)\n"
                "config=['docker','run','--detach','--name',name,'--label','knowhub.task=cross-workspace-qa',"
                "'--memory','1g','--memory-swap','1g','--cpus','2','--pids-limit','128',"
                "'--tmpfs','/var/lib/postgresql/data:rw,size=536870912',"
                "'-p','127.0.0.1::5432','-e','POSTGRES_DB=cross_workspace_test',"
                "'-e','POSTGRES_PASSWORD='+password,image]\n"
                "started=subprocess.run(config,capture_output=True,text=True,timeout=60)\n"
                "assert started.returncode==0, 'temporary PG creation failed'\n"
                "for attempt in range(60):\n"
                " ready=subprocess.run(['docker','exec',name,'pg_isready','-U','postgres','-d','cross_workspace_test'],capture_output=True,timeout=5)\n"
                " if ready.returncode==0: break\n"
                " time.sleep(1)\n"
                "else: raise RuntimeError('temporary PG readiness failed')\n"
                "port=subprocess.check_output(['docker','port',name,'5432/tcp'],text=True,timeout=10).strip()\n"
                "assert port.startswith('127.0.0.1:')\n"
                "print(json.dumps({'port':int(port.rsplit(':',1)[1]),'ready':True}))\n"
            )
            pg = remote(client, prepare, timeout=150)
            transport = client.get_transport()

            class Forward(socketserver.BaseRequestHandler):
                def handle(self):
                    channel = transport.open_channel('direct-tcpip', ('127.0.0.1', pg['port']), self.client_address)
                    try:
                        while True:
                            ready, _, _ = select.select([self.request, channel], [], [], 1)
                            for source in ready:
                                data = source.recv(65536)
                                if not data:
                                    return
                                (channel if source is self.request else self.request).sendall(data)
                    finally:
                        channel.close()

            class Server(socketserver.ThreadingTCPServer):
                daemon_threads = True

            server = Server(('127.0.0.1', 0), Forward)
            threading.Thread(target=server.serve_forever, daemon=True).start()
            environment = os.environ.copy()
            environment['WEKNORA_REPOSITORY_TEST_POSTGRES_DSN'] = (
                f'host=127.0.0.1 port={server.server_address[1]} user=postgres '
                f'password={password} dbname=cross_workspace_test sslmode=disable'
            )
            if os.name == 'nt':
                environment['CGO_LDFLAGS'] = '-lssp'
            test_names = ['TestWebWorkspaceAccessPersistedMemberships']
            if args.stream_evidence:
                test_names.append('TestWebPendingStreamEvidenceAtomicBoundary')
                test_names.append('TestWebCompletedStreamEvidenceSurvivesLateClear')
            if args.document_filter:
                test_names.append('TestWebKnowledgeDocumentPreFilter')
                test_names.append('TestWebKnowledgeHistoryMarkerDetectsLegacyReplayBoundary')
            environment['GOMAXPROCS'] = '2'
            command = [args.go, 'test', '-p', '1', '-v', '-count=1', './internal/application/repository',
                       '-run', '^(' + '|'.join(test_names) + ')$']
            completed = subprocess.run(command, cwd=root, env=environment, capture_output=True, timeout=600)
            output = (completed.stdout + completed.stderr).decode('utf-8', 'replace').replace(password, '[redacted]')
            output = output.replace('\r', '')
            (args.output / 'postgres-test.txt').write_bytes(output.encode('utf-8'))
            receipt.update(exit_code=completed.returncode,
                           status='PASS' if completed.returncode == 0 and
                           all('PASS: ' + name + '/postgres' in output for name in test_names) else 'FAIL')
            print(output)
        finally:
            if server:
                server.shutdown()
                server.server_close()
            cleanup = (
                "import json,os,socket,subprocess\n"
                "assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000\n"
                f"name={name!r}\n"
                "assert name.startswith('knowhub-cross-space-pg-')\n"
                "info=subprocess.run(['docker','inspect','--format','{{index .Config.Labels \"knowhub.task\"}}',name],capture_output=True,text=True,timeout=10)\n"
                "if info.returncode==0:\n"
                " assert info.stdout.strip()=='cross-workspace-qa'\n"
                " subprocess.run(['docker','rm','--force',name],check=True,capture_output=True,timeout=30)\n"
                "print(json.dumps({'test_container_removed':True}))\n"
            )
            receipt.update(remote(client, cleanup))
            receipt['finished_at_utc'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
            (args.output / 'postgres-result.json').write_text(json.dumps(receipt, indent=2) + '\n', encoding='utf-8')
    raise SystemExit(0 if receipt['status'] == 'PASS' else 1)


if __name__ == '__main__':
    main()
