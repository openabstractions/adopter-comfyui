"""Take exact installer and SDK inputs from the reviewed public core release."""

import argparse
import hashlib
import json
from pathlib import Path
import re
import shutil
import sys
import tempfile
import urllib.request

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent.parent.parent
FACADE = ROOT / 'openabstractions-flat/abstraction-facade/py/abstraction/facade'
if HERE == ROOT / 'adopters/shared-runtime/ci':
    sys.path[:0] = [str(ROOT / 'release'), str(FACADE)]
    try:
        import core_pin_inputs
    finally:
        sys.path.remove(str(ROOT / 'release'))
        sys.path.remove(str(FACADE))
else:
    # A projection may live under the private repository that created it.
    projected = HERE / 'distribution'
    members = [projected / name for name in ('__init__.py', '_codec.py', 'inputs.py')]
    if any(not path.is_file() or path.resolve() != path for path in members):
        raise ImportError('projected CorePin distribution files are missing or redirected')
    sys.path.insert(0, str(HERE))
    try:
        import distribution
        if not distribution.__file__ or Path(distribution.__file__).resolve() != projected / '__init__.py':
            raise ImportError('projected CorePin distribution must load from beside the intake script')
        from distribution import _codec, inputs as core_pin_inputs
        if (Path(_codec.__file__).resolve() != projected / '_codec.py'
                or Path(core_pin_inputs.__file__).resolve() != projected / 'inputs.py'):
            raise ImportError('projected CorePin verifier and codec must load from beside the intake script')
    finally:
        sys.path.remove(str(HERE))

PIN_LIMIT = 2 * 1024 * 1024
API_LIMIT = 4 * 1024 * 1024


def public_api(path):
    request = urllib.request.Request('https://api.github.com/' + path,
        headers={'User-Agent': 'OpenAbstractions adopter release', 'Accept': 'application/vnd.github+json'})
    with urllib.request.urlopen(request, timeout=60) as response:
        raw = response.read(API_LIMIT + 1)
    if len(raw) > API_LIMIT:
        raise RuntimeError('GitHub metadata exceeded the response size limit')
    return json.loads(raw)


def approved_preview(version, tag, run_id, source, *, fetch=public_api):
    """Receive the core candidate through its approved, separate public prerelease."""
    if (type(run_id) is not int or run_id < 1 or not re.fullmatch(r'[0-9a-f]{40}', source)
            or tag != f'preview-{version}-{run_id}'):
        raise RuntimeError('rehearsal requires its exact separate preview tag, candidate run and source commit')
    prefix = 'repos/' + core_pin_inputs.CORE_REPO
    run = fetch(f'{prefix}/actions/runs/{run_id}')
    release = fetch(f'{prefix}/releases/tags/{tag}')
    tag_ref = fetch(f'{prefix}/git/ref/tags/{tag}')
    obj = tag_ref.get('object', {})
    if obj.get('type') == 'tag' and re.fullmatch(r'[0-9a-f]{40}', str(obj.get('sha'))):
        obj = fetch(f'{prefix}/git/tags/{obj["sha"]}').get('object', {})
    if (run.get('id') != run_id or run.get('head_sha') != source
            or run.get('repository', {}).get('full_name') != core_pin_inputs.CORE_REPO
            or run.get('head_repository', {}).get('full_name') != core_pin_inputs.CORE_REPO
            or run.get('head_branch') != 'release/' + version or run.get('path') != '.github/workflows/candidate.yml'
            or run.get('event') != 'workflow_dispatch' or run.get('status') != 'completed'
            or run.get('conclusion') != 'success'
            or release.get('tag_name') != tag or release.get('prerelease') is not True or release.get('draft') is not False
            or tag_ref.get('ref') != f'refs/tags/{tag}' or (obj.get('type'), obj.get('sha')) != ('commit', source)):
        raise RuntimeError('rehearsal release is not the approved successful core candidate at the selected source')
    uploaded = [row for row in release['assets'] if row.get('state') == 'uploaded']
    assets = {row['name']: row for row in uploaded}
    if len(assets) != len(uploaded):
        raise RuntimeError('rehearsal release contains ambiguous asset names')
    return assets


def preview_url(assets, tag, name, sha, size=None):
    row = assets.get(name, {})
    url = f'https://github.com/{core_pin_inputs.CORE_REPO}/releases/download/{tag}/{name}'
    if (row.get('browser_download_url') != url or row.get('digest') not in (None, 'sha256:' + sha)
            or size is not None and row.get('size') != size):
        raise RuntimeError(f'rehearsal release lacks the exact reviewed asset {name}')
    return url


def download(url, path, limit, expected, *, length=None):
    request = urllib.request.Request(url, headers={'User-Agent': 'OpenAbstractions adopter release'})
    digest, count = hashlib.sha256(), 0
    with urllib.request.urlopen(request, timeout=60) as response, path.open('xb') as out:
        while block := response.read(min(1024 * 1024, limit + 1 - count)):
            count += len(block)
            if count > limit:
                raise RuntimeError(f'{path.name} exceeds the pinned download size')
            digest.update(block)
            out.write(block)
    if digest.hexdigest() != expected or (length is not None and count != length):
        raise RuntimeError(f'{path.name} differs from the pinned SHA-256 or size')


def receive(directory, *, version, pin_sha256, assets, setup=False, source=None, preview=None):
    directory = Path(directory)
    if not core_pin_inputs.VERSION.fullmatch(version) or not core_pin_inputs.HEX.fullmatch(pin_sha256):
        raise RuntimeError('the exact core version and the reviewed CorePin SHA-256 are required')
    if len(assets) != len(set(assets)):
        raise RuntimeError('choose each requested asset once')
    source = Path(source) if source is not None else None
    if source is not None and preview is not None:
        raise RuntimeError('select either local or public rehearsal input transport')
    if preview is not None:
        tag, run_id, core_source = preview
        reviewed_assets = approved_preview(version, tag, run_id, core_source)
        pin_url = preview_url(reviewed_assets, tag, core_pin_inputs.PIN, pin_sha256)
    else:
        pin_url = core_pin_inputs.download_url(core_pin_inputs.CORE_REPO, version, core_pin_inputs.PIN)
    directory.mkdir(parents=True, exist_ok=True)
    pin_file = directory / core_pin_inputs.PIN
    if not pin_file.exists():
        with tempfile.TemporaryDirectory(dir=directory) as work:
            candidate = Path(work) / core_pin_inputs.PIN
            if source is None:
                download(pin_url, candidate, PIN_LIMIT, pin_sha256)
            else:
                with (source / core_pin_inputs.PIN).open('rb') as stream:
                    candidate.write_bytes(stream.read(PIN_LIMIT + 1))
                if candidate.stat().st_size > PIN_LIMIT:
                    raise RuntimeError(f'{core_pin_inputs.PIN} exceeds the download size limit')
            core_pin_inputs.read_pin(candidate, version=version, expected_sha256=pin_sha256)
            candidate.replace(pin_file)
    pin = core_pin_inputs.read_pin(pin_file, version=version, expected_sha256=pin_sha256)

    by_name = {row.name: row for row in pin.assets}
    unknown = set(assets) - by_name.keys()
    if unknown:
        raise RuntimeError('CorePin does not name ' + ', '.join(sorted(unknown)))
    selected = [by_name[name] for name in assets] + ([pin.setup] if setup else [])
    paths = {}
    for row in selected:
        url = row.url if preview is None else preview_url(reviewed_assets, tag, row.name, row.sha256, row.bytes)
        path = directory / row.name
        if path.exists():
            core_pin_inputs.verify_file(directory, row)
            if row is pin.setup:
                core_pin_inputs.verify_setup_signer(path, pin.setup.signer)
        else:
            with tempfile.TemporaryDirectory(dir=directory) as work:
                candidate = Path(work) / row.name
                if source is None:
                    download(url, candidate, row.bytes, row.sha256, length=row.bytes)
                else:
                    shutil.copyfile(core_pin_inputs.verify_file(source, row), candidate)
                    core_pin_inputs.verify_file(candidate.parent, row)
                if row is pin.setup:
                    core_pin_inputs.verify_setup_signer(candidate, pin.setup.signer)
                candidate.replace(path)
        paths[row.name] = str(path.resolve())
    result = {'pin': str(pin_file.resolve()), 'assets': paths}
    if preview is not None:
        result['rehearsal'] = dict(tag=tag, run=run_id, source=core_source)
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--version', required=True, help='exact public core version')
    parser.add_argument('--pin-sha256', required=True, help='SHA-256 from release review')
    parser.add_argument('--out', required=True, type=Path)
    parser.add_argument('--asset', action='append', default=[], help='exact asset name from CorePin')
    parser.add_argument('--setup', action='store_true', help='also verify the signed Windows Setup')
    parser.add_argument('--local-source', type=Path, help='already downloaded files for offline intake')
    parser.add_argument('--preview-tag', help='approved public core prerelease for pre-cut rehearsal')
    parser.add_argument('--preview-run', type=int, help='qualified redist candidate run ID')
    parser.add_argument('--preview-source', help='qualified redist producer commit')
    args = parser.parse_args()
    supplied = (args.preview_tag, args.preview_run, args.preview_source)
    if any(value is not None for value in supplied) and not all(value is not None for value in supplied):
        parser.error('rehearsal requires --preview-tag, --preview-run and --preview-source together')
    try:
        print(json.dumps(receive(args.out, version=args.version, pin_sha256=args.pin_sha256,
                                 assets=args.asset, setup=args.setup, source=args.local_source,
                                 preview=supplied if args.preview_tag is not None else None), sort_keys=True))
    except (OSError, RuntimeError) as exc:
        parser.exit(1, f'{exc}\n')


if __name__ == '__main__':
    main()
