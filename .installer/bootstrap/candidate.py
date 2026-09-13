"""Seal an adopter candidate from redist's signed MSI and an exact CorePin.

prepare takes the MSI redist's app-signing run signed for this repository and commit,
builds the unsigned launcher and its sign plan. The owner signs the launcher through
redist's app-signing run; finish binds that signed launcher to this candidate. Signing
secrets stay in redist (owner policy 2026-12-02).
"""

import argparse
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import tempfile

import build_bootstrap
from build_bootstrap import HEX, VERSION, sha256

HERE = Path(__file__).resolve().parent
WINDOWS = HERE.parent / 'windows'


def projection():
    repo, source = os.environ['GITHUB_REPOSITORY'], os.environ['GITHUB_SHA']
    adopter = repo.removeprefix('openabstractions/adopter-')
    if (adopter not in build_bootstrap.ADOPTERS or repo != 'openabstractions/adopter-' + adopter
            or not re.fullmatch(r'[0-9a-f]{40}', source)
            or os.environ['GITHUB_REF'] != 'refs/heads/main'):
        raise ValueError('adopter candidate requires its own published main source')
    return adopter, repo, source


def app_signing():
    """redist's app_signing.py: .installer/app_signing.py in an adopter repository."""
    for path in (HERE.parent / 'app_signing.py',
                 HERE.parents[2] / 'research/org-edits/redist/app_signing.py'):
        if path.is_file():
            spec = importlib.util.spec_from_file_location('adopter_app_signing', path)
            module = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(module)
            return module
    raise FileNotFoundError('app_signing.py is missing from .installer')


def signed_file(repo, source, run_id, artifact_id, digest, version, name, out, *, api=None):
    """Take one file redist's app-signing run signed for this repository and commit."""
    signing = app_signing()
    options = {} if api is None else dict(api=api)
    with tempfile.TemporaryDirectory(prefix='oa-signed-intake-', dir=out.parent) as work:
        record = signing.accept(run_id, artifact_id, digest, version, Path(work) / 'signed',
                                repository=repo, source=source, **options)
        files = [item for item in record['files'] if item['name'] == name]
        if record.get('kind') != 'adopter' or len(files) != 1:
            raise ValueError(f'redist signing run carries no signed {name} for this adopter')
        shutil.copyfile(Path(work) / 'signed' / name, out)
    return dict(run=run_id, attempt=record['signing']['attempt'], artifact=artifact_id, sha256=digest,
                unsigned_sha256=files[0]['unsigned_sha256'], signed_sha256=files[0]['sha256'])


def prepare(args):
    adopter, repo, source = projection()
    if (not VERSION.fullmatch(args.version) or not HEX.fullmatch(args.msi_digest)
            or not HEX.fullmatch(args.pin_sha256) or min(args.msi_run, args.msi_artifact) < 1):
        raise ValueError('candidate requires exact release version, producer, artifact digest and CorePin digest')
    args.out.mkdir(parents=True)
    msi = args.out / f'{adopter}-{args.version}.msi'
    provenance = signed_file(repo, source, args.msi_run, args.msi_artifact, args.msi_digest, args.version, msi.name, msi)
    launcher = args.out / f'{adopter}-setup-{args.version}.exe'
    seal = build_bootstrap.build(adopter=adopter, version=args.version, pin_file=args.pin,
                                  pin_digest=args.pin_sha256, msi=msi, policy=WINDOWS / 'certum_simplysign.json',
                                  output=launcher, go=args.go)
    intake = json.loads(args.core_acquisition.read_bytes())
    if Path(intake['pin']).resolve() != args.pin.resolve():
        raise ValueError('core intake receipt differs from the launcher pin')
    core_input = intake.get('rehearsal', {'tag': 'v' + build_bootstrap.read_pin(args.pin).version})
    (args.out / 'candidate.json').write_text(json.dumps(dict(schema=1, repository=repo, source=source,
        run=int(os.environ['GITHUB_RUN_ID']), attempt=int(os.environ['GITHUB_RUN_ATTEMPT']),
        msi_producer=provenance, seal=seal, core_acquisition=core_input,
        unsigned_bootstrap_sha256=sha256(launcher)), sort_keys=True) + '\n',
        encoding='utf-8')
    app_signing().plan(args.out, [launcher.name])


def finish(args):
    """Bind redist's signed launcher to this candidate's unsigned receipt; no signing secret is used here."""
    adopter, repo, source = projection()
    receipt = json.loads((args.out / 'candidate.json').read_bytes())
    if receipt.get('schema') != 1 or receipt.get('repository') != repo or receipt.get('source') != source:
        raise ValueError('candidate receipt names another repository or commit')
    version = receipt['seal']['Version']
    if not VERSION.fullmatch(version) or receipt['seal']['Adopter'] != adopter:
        raise ValueError('candidate adopter release identity differs')
    launcher = args.out / f'{adopter}-setup-{version}.exe'
    msi = args.out / f'{adopter}-{version}.msi'
    if (sha256(launcher) != receipt['unsigned_bootstrap_sha256']
            or (sha256(msi), msi.stat().st_size) != (receipt['seal']['MSI']['SHA256'], receipt['seal']['MSI']['Bytes'])):
        raise ValueError('the candidate bytes changed before signing')
    signed = args.out / (launcher.name + '.signed')
    proof = signed_file(repo, source, args.signing_run, args.signing_artifact, args.signing_digest, version,
                        launcher.name, signed)
    if proof['unsigned_sha256'] != receipt['unsigned_bootstrap_sha256']:
        raise ValueError('redist signed another launcher than this candidate built')
    signed.replace(launcher)
    receipt['launcher_signing'] = proof
    with (args.out / 'signed-candidate.json').open('x', encoding='utf-8') as stream:
        json.dump(receipt, stream, sort_keys=True, indent=2)
        stream.write('\n')
    (args.out / 'candidate.json').unlink()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    stages = parser.add_subparsers(dest='operation', required=True)
    intake = stages.add_parser('prepare')
    intake.add_argument('--version', required=True)
    intake.add_argument('--msi-run', type=int, required=True)
    intake.add_argument('--msi-artifact', type=int, required=True)
    intake.add_argument('--msi-digest', required=True)
    intake.add_argument('--pin', type=Path, required=True)
    intake.add_argument('--pin-sha256', required=True)
    intake.add_argument('--core-acquisition', type=Path, required=True)
    intake.add_argument('--go', default='go')
    finishing = stages.add_parser('finish')
    finishing.add_argument('--signing-run', type=int, required=True)
    finishing.add_argument('--signing-artifact', type=int, required=True)
    finishing.add_argument('--signing-digest', required=True)
    for stage in (intake, finishing):
        stage.add_argument('--out', type=Path, required=True)
    args = parser.parse_args()
    {'prepare': prepare, 'finish': finish}[args.operation](args)


if __name__ == '__main__':
    main()
