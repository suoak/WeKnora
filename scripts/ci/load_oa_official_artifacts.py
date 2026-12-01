"""Future CI only: authenticate official artifact metadata, verify bytes, load IDs.

The ephemeral GitHub token is read only inside main(), never by offline tests.
No deployment credentials, hosts, environment files or staff identity are used.
"""
import argparse
import hashlib
import json
import os
import pathlib
import shutil
import subprocess
import urllib.error
import urllib.parse
import urllib.request
import zipfile

from oa_artifact_startup import MAIN

API = 'https://api.github.com/repos/suoak/WeKnora/'


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def digest(path):
    value = hashlib.sha256()
    with path.open('rb') as stream:
        for data in iter(lambda: stream.read(4 * 1024 ** 2), b''):
            value.update(data)
    return value.hexdigest()


def extract_verified(path, directory, sha, component):
    with zipfile.ZipFile(path) as archive:
        if len(archive.infolist()) > 20 or len(set(archive.namelist())) != len(archive.namelist()):
            raise ValueError('Unexpected artifact members')
        for member in archive.infolist():
            if member.filename != pathlib.PurePosixPath(member.filename).name or \
                    '\\' in member.filename or member.file_size > 4 * 1024 ** 3 or \
                    member.filename in ['.', '..'] or member.is_dir():
                raise ValueError('Artifact must contain bounded flat regular files')
            with archive.open(member) as source, (directory / member.filename).open('xb') as dest:
                shutil.copyfileobj(source, dest, 4 * 1024 ** 2)
    if (directory / 'source-sha.txt').read_text().strip() != sha:
        raise ValueError('Artifact source mismatch')
    identity = json.loads((directory / 'image-inspect.json').read_text())[0]
    if identity['Config']['Labels']['org.opencontainers.image.revision'] != sha:
        raise ValueError('Artifact OCI source mismatch')
    image_archive = directory / (component + '-' + sha[:9] + '.tar.gz')
    expected = (directory / 'archive-sha256.txt').read_text().split()[0]
    if digest(image_archive) != expected:
        raise ValueError('Image archive digest mismatch')
    return identity, image_archive, expected


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--run-id', required=True, type=int)
    parser.add_argument('--source', required=True, choices=[MAIN])
    parser.add_argument('--output', required=True, type=pathlib.Path)
    args = parser.parse_args()
    if os.environ.get('GITHUB_ACTIONS') != 'true' or os.environ.get('RUNNER_ENVIRONMENT') != 'github-hosted':
        raise ValueError('GitHub disposable runner only')
    token = os.environ['GH_TOKEN']

    def request(path):
        return urllib.request.Request(API + path, headers={
            'Authorization': 'Bearer ' + token, 'Accept': 'application/vnd.github+json', 'User-Agent': 'OA-synthetic-CI'})

    def api(path):
        with urllib.request.urlopen(request(path), timeout=30) as response:
            return json.load(response)

    run = api('actions/runs/' + str(args.run_id))
    if run['head_sha'] != args.source or run['conclusion'] != 'success' or \
            run['head_branch'] != 'main' or run['event'] != 'workflow_dispatch' or \
            run['path'] != '.github/workflows/knowledge-folder-images.yml':
        raise ValueError('Exact official successful main image workflow required')
    artifacts = api('actions/runs/' + str(args.run_id) + '/artifacts?per_page=100')['artifacts']
    os.umask(0o077)
    args.output.mkdir(mode=0o700, parents=True, exist_ok=False)
    receipt = {'source_sha': args.source, 'run_id': args.run_id, 'images': {}}
    for component in ['app', 'frontend']:
        selected = [a for a in artifacts if a['name'] == 'knowledge-folder-release-' + component + '-' + args.source
                    and not a['expired']]
        if len(selected) != 1:
            raise ValueError('Exact official artifact missing or ambiguous')
        artifact = selected[0]
        try:
            urllib.request.build_opener(NoRedirect()).open(
                request('actions/artifacts/' + str(artifact['id']) + '/zip'), timeout=30)
        except urllib.error.HTTPError as error:
            if error.code != 302:
                raise ValueError('Artifact download redirect missing') from None
            url = error.headers['Location']
        else:
            raise ValueError('Expected artifact redirect')
        parsed = urllib.parse.urlsplit(url)
        if parsed.scheme != 'https' or not (parsed.hostname or '').endswith(
                ('.blob.core.windows.net', '.actions.githubusercontent.com', '.results.githubusercontent.com')):
            raise ValueError('Untrusted artifact download host')
        archive_path = args.output / (component + '.zip')
        # Signed URL gets no Authorization header. Neither URL nor token persists.
        with urllib.request.urlopen(url, timeout=120) as response, archive_path.open('xb') as dest:
            total = 0
            for chunk in iter(lambda: response.read(4 * 1024 ** 2), b''):
                total += len(chunk)
                if total > artifact['size_in_bytes']:
                    raise ValueError('Artifact size exceeded')
                dest.write(chunk)
        expected_zip = artifact['digest'].removeprefix('sha256:')
        if total != artifact['size_in_bytes'] or digest(archive_path) != expected_zip:
            raise ValueError('Official artifact ZIP digest mismatch')
        directory = args.output / component
        directory.mkdir(mode=0o700)
        identity, image_archive, archive_hash = extract_verified(archive_path, directory, args.source, component)
        loaded = subprocess.run(['docker', 'load', '-i', str(image_archive)], capture_output=True, timeout=600)
        (directory / 'load.private.log').write_bytes(loaded.stdout + loaded.stderr)
        if loaded.returncode:
            raise ValueError('Verified image load failed')
        tag = 'knowhub-folder-release/' + component + ':' + args.source[:9]
        actual = json.loads(subprocess.check_output(['docker', 'image', 'inspect', tag]))[0]
        keys = ['Env', 'Entrypoint', 'Cmd', 'Labels', 'WorkingDir', 'User', 'ExposedPorts', 'Volumes']
        if actual['RootFS'] != identity['RootFS'] or any(
                (actual['Config'].get(k) or None) != (identity['Config'].get(k) or None) for k in keys):
            raise ValueError('Loaded image rootfs/config mismatch')
        receipt['images'][component] = {'image': actual['Id'], 'source_sha': args.source,
            'artifact_id': artifact['id'], 'artifact_sha256': expected_zip, 'archive_sha256': archive_hash,
            'archive_config_digest': identity['Id'], 'rootfs_equal': True, 'config_equal': True}
    (args.output / 'provenance.json').write_text(json.dumps(receipt, indent=2))
    with open(os.environ['GITHUB_OUTPUT'], 'a') as stream:
        for component, value in receipt['images'].items():
            stream.write(component + '=' + value['image'] + '\n')


if __name__ == '__main__':
    main()
