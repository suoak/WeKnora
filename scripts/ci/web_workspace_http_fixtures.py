"""HTTP fixtures for the isolated Web workspace acceptance deployment.

Only open_verified_fixture_api may establish the mutation transport. It verifies
the pinned remote host, task/project container labels and loopback publication.
Passwords and tokens remain in memory; safe_summary never returns them. This
helper does not deploy, access unrelated databases, or claim model QA acceptance.
"""
from __future__ import annotations

import contextlib
from dataclasses import dataclass, field
import json
import re
import secrets
import select
import shlex
import socketserver
import threading
import urllib.error
import urllib.parse
import urllib.request

from office_test_remote import connect


class FixtureHTTPError(RuntimeError):
    def __init__(self, method: str, path: str, status: int):
        super().__init__(f"Fixture HTTP {method} {path.split('?')[0]} returned {status}")
        self.status = status


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, request, file, code, message, headers, new_url):
        return None


@dataclass
class FixtureActor:
    user_id: str
    email: str
    tenant_id: int
    password: str = field(repr=False)
    token: str = field(repr=False)
    refresh_token: str = field(default="", repr=False)


class FixtureAPI:
    def __init__(self, origin: str, provenance: dict):
        parsed = urllib.parse.urlparse(origin)
        if parsed.scheme != "http" or parsed.hostname != "127.0.0.1" or not provenance.get("verified"):
            raise ValueError("Verified isolated loopback fixture transport required")
        self.origin = origin.rstrip("/")
        self.provenance = provenance
        self.requests: list[dict] = []
        self.transport = urllib.request.build_opener(urllib.request.ProxyHandler({}), _NoRedirect())

    def request(self, method: str, path: str, body=None, actor: FixtureActor | None = None,
                expected=(200, 201, 204)):
        if not path.startswith("/api/v1/") or ".." in path or "://" in path:
            raise ValueError("Unexpected fixture API path")
        headers = {"Accept": "application/json"}
        if actor:
            headers["Authorization"] = "Bearer " + actor.token
            if actor.tenant_id:
                headers["X-Tenant-ID"] = str(actor.tenant_id)
        encoded = None
        if body is not None:
            encoded = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        request = urllib.request.Request(self.origin + path, data=encoded, headers=headers, method=method)
        try:
            with self.transport.open(request, timeout=45) as response:
                status, data = response.status, response.read()
        except urllib.error.HTTPError as error:
            status, data = error.code, error.read()
        self.requests.append({"method": method, "path": path.split("?")[0], "status": status})
        if status not in expected:
            # Never include a login, user-creation or key response body in errors.
            raise FixtureHTTPError(method, path, status)
        return json.loads(data) if data else {}

    def register(self, username: str, email: str) -> FixtureActor:
        # Keep the generated credential inside the server's 8-32 character policy.
        password = "Qa!" + secrets.token_urlsafe(18) + "8"
        self.request("POST", "/api/v1/auth/register", {
            "username": username, "email": email, "password": password,
        })
        return self.login(email, password)

    def login(self, email: str, password: str) -> FixtureActor:
        response = self.request("POST", "/api/v1/auth/login", {"email": email, "password": password})
        user = response.get("user") or {}
        tenant = response.get("active_tenant") or {}
        if not response.get("success") or not response.get("token") or not user.get("id"):
            raise RuntimeError("Fixture login response has no authenticated identity")
        return FixtureActor(str(user["id"]), email, int(tenant.get("id") or 0), password,
                            response["token"], response.get("refresh_token", ""))

    def switch(self, actor: FixtureActor, tenant: int) -> None:
        response = self.request("POST", "/api/v1/auth/switch-tenant", {
            "tenant_id": tenant, "refresh_token": actor.refresh_token,
        }, actor)
        if not response.get("token") or int((response.get("active_tenant") or {}).get("id") or 0) != tenant:
            raise RuntimeError("Fixture workspace switch did not return the requested authenticated workspace")
        actor.tenant_id = tenant
        actor.token = response["token"]
        actor.refresh_token = response.get("refresh_token", actor.refresh_token)

    def create_space(self, owner: FixtureActor, name: str) -> int:
        result = self.request("POST", "/api/v1/tenants", {
            "name": name, "description": "Controlled cross-workspace acceptance fixture",
        }, owner)
        tenant = int((result.get("data") or {}).get("id") or 0)
        if tenant <= 0:
            raise RuntimeError("Fixture space creation did not return an ID")
        return tenant

    def grant(self, owner: FixtureActor, subject: FixtureActor, tenant: int, role="viewer") -> None:
        self.switch(owner, tenant)
        self.request("POST", f"/api/v1/tenants/{tenant}/members", {"email": subject.email, "role": role}, owner)

    def revoke(self, owner: FixtureActor, subject: FixtureActor, tenant: int) -> None:
        self.switch(owner, tenant)
        self.request("DELETE", f"/api/v1/tenants/{tenant}/members/{subject.user_id}", actor=owner)

    def catalog(self, actor: FixtureActor) -> list[dict]:
        result = self.request("GET", "/api/v1/sessions/knowledge-scope/catalog", actor=actor)
        data = result.get("data") or {}
        workspaces = data.get("workspaces")
        if result.get("success") is not True or not isinstance(workspaces, list):
            raise RuntimeError("Fixture knowledge catalog contract unavailable")
        if set(data) != {"workspaces"}:
            raise RuntimeError("Unexpected catalog metadata outside the authorized workspace projection")
        return workspaces


@dataclass
class FourSpaceFixture:
    api: FixtureAPI = field(repr=False)
    admin: FixtureActor = field(repr=False)
    subject: FixtureActor = field(repr=False)
    spaces: dict[str, int]
    prefix: str

    def assert_catalog(self, expected: set[str]) -> list[dict]:
        rows = self.api.catalog(self.subject)
        actual = {int(row["tenant_id"]) for row in rows}
        wanted = {self.spaces[name] for name in expected}
        if actual != wanted:
            raise AssertionError("Live authorized catalog does not match actual fixture memberships")
        if "D" not in expected and self.prefix + "-D" in json.dumps(rows):
            raise AssertionError("Non-member workspace metadata leaked into the catalog")
        for row in rows:
            for kb in row.get("knowledge_bases") or []:
                if int(kb.get("tenant_id") or 0) != int(row["tenant_id"]):
                    raise AssertionError("Catalog KB has an inconsistent owner")
        return rows

    def safe_summary(self) -> dict:
        return {"fixture": self.prefix, "subject_user_id": self.subject.user_id,
                "management_tenant_id": self.subject.tenant_id, "spaces": dict(self.spaces),
                "provenance": self.api.provenance, "requests": list(self.api.requests),
                "portal_public_knowledge_verified": False, "model_qa_verified": False}


def create_four_space_fixture(api: FixtureAPI, bootstrap_email: str, run_id: str,
                              bootstrap_admin=None) -> FourSpaceFixture:
    if not re.fullmatch(r"[a-z0-9-]{4,24}", run_id):
        raise ValueError("Invalid isolated run ID")
    prefix = "scope-" + run_id
    admin = api.register(prefix + "-admin", bootstrap_email)
    if bootstrap_admin is not None:
        bootstrap_admin(api, admin)
    admin_me = api.request("GET", "/api/v1/auth/me", actor=admin)
    admin_identity = admin_me.get("user") or (admin_me.get("data") or {}).get("user") or {}
    if admin_identity.get("is_system_admin") is not True:
        raise RuntimeError("Isolated bootstrap administrator was not enabled")
    subject = api.register(prefix + "-reader", prefix + "-reader@example.invalid")
    # Use the subject's real provisioned home workspace as A, avoiding an extra
    # authorized personal workspace that would invalidate an A/B/C-only fixture.
    if subject.tenant_id <= 0:
        raise RuntimeError("Acceptance stack must provision a real personal home workspace for the subject")
    me = api.request("GET", "/api/v1/auth/me", actor=subject)
    identity = me.get("user") or (me.get("data") or {}).get("user") or {}
    if identity.get("id") != subject.user_id or identity.get("is_system_admin") is not False or \
            identity.get("can_access_all_tenants") is not False:
        raise AssertionError("Acceptance subject must be a normal user")
    spaces = {"A": subject.tenant_id}
    api.request("PUT", f"/api/v1/tenants/{spaces['A']}", {"name": prefix + "-A"}, subject)
    for name in ("B", "C", "D"):
        spaces[name] = api.create_space(admin, prefix + "-" + name)
    for name in ("B", "C"):
        api.grant(admin, subject, spaces[name])
    fixture = FourSpaceFixture(api, admin, subject, spaces, prefix)
    fixture.assert_catalog({"A", "B", "C"})
    return fixture


@contextlib.contextmanager
def open_verified_fixture_api(manifest: dict):
    project = manifest.get("project", "")
    if not re.fullmatch(r"knowhub-cross-space-live-[a-z0-9-]{4,24}", project):
        raise ValueError("Not an isolated cross-workspace deployment manifest")
    port = int(manifest["app_loopback_port"])
    if not 39700 <= port <= 39999 or not manifest.get("started"):
        raise ValueError("Isolated fixture app is not started on an approved loopback test port")
    container = project + "-app"
    code = (
        "import json,os,socket,subprocess\n"
        "assert socket.gethostname()=='aqyfzx10' and os.geteuid()==1000\n"
        f"c=json.loads(subprocess.check_output(['docker','inspect',{container!r}],text=True))[0]\n"
        "labels=c['Config'].get('Labels') or {}\n"
        "assert labels.get('knowhub.task')=='cross-workspace-qa'\n"
        f"assert labels.get('com.docker.compose.project')=={project!r} and c['State']['Running']\n"
        "assert c['State'].get('Health',{}).get('Status')=='healthy'\n"
        f"assert c['Config']['Image']=={manifest['images']['app']!r}\n"
        f"assert any(p['HostIp']=='127.0.0.1' and int(p['HostPort'])=={port} "
        "for p in c['NetworkSettings']['Ports'].get('8080/tcp',[]))\n"
        "print(json.dumps({'verified':True,'image_id':c['Image']}))\n"
    )
    with connect() as client:
        _, out, err = client.exec_command("python3 -c " + shlex.quote(code), timeout=30)
        data = out.read()
        if out.channel.recv_exit_status():
            raise RuntimeError("Isolated fixture deployment verification failed")
        provenance = json.loads(data)
        provenance.update(project=project, source_sha=manifest["source_sha"])
        transport = client.get_transport()

        class Forward(socketserver.BaseRequestHandler):
            def handle(self):
                channel = transport.open_channel("direct-tcpip", ("127.0.0.1", port), self.client_address)
                try:
                    while True:
                        readable, _, _ = select.select([self.request, channel], [], [], 1)
                        for source in readable:
                            part = source.recv(65536)
                            if not part:
                                return
                            (channel if source is self.request else self.request).sendall(part)
                finally:
                    channel.close()

        class Server(socketserver.ThreadingTCPServer):
            daemon_threads = True

        server = Server(("127.0.0.1", 0), Forward)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        try:
            yield FixtureAPI(f"http://127.0.0.1:{server.server_address[1]}", provenance)
        finally:
            server.shutdown()
            server.server_close()
