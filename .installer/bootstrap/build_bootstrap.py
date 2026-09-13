"""Build the Windows adopter launcher around an approved CorePin and signed MSI."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent.parent.parent
FACADE = ROOT / 'openabstractions-flat/abstraction-facade'
if HERE == ROOT / 'adopters/shared-runtime/installer':
    codec = str(FACADE / 'py/abstraction/facade')
    sys.path[:0] = [str(ROOT / 'release'), codec]
    try:
        import core_pin_inputs
    finally:
        sys.path.remove(str(ROOT / 'release'))
        sys.path.remove(codec)
    GO_CODEC = FACADE / 'go/abstraction/facade/distribution/rec.go'
else:
    projected = HERE.parent / 'distribution'
    members = [projected / name for name in ('__init__.py', '_codec.py', 'inputs.py')]
    if any(not path.is_file() or path.resolve() != path for path in members):
        raise ImportError('projected CorePin distribution files are missing or redirected')
    GO_CODEC = HERE / 'distribution/rec.go'
    if not GO_CODEC.is_file() or GO_CODEC.resolve() != GO_CODEC:
        raise ImportError('projected CorePin Go codec is missing or redirected')
    sys.path.insert(0, str(HERE.parent))
    try:
        import distribution
        if not distribution.__file__ or Path(distribution.__file__).resolve() != projected / '__init__.py':
            raise ImportError('projected CorePin distribution must load from beside the installer')
        from distribution import _codec, inputs as core_pin_inputs
        if (Path(_codec.__file__).resolve() != projected / '_codec.py'
                or Path(core_pin_inputs.__file__).resolve() != projected / 'inputs.py'):
            raise ImportError('projected CorePin verifier and codec must load from beside the installer')
    finally:
        sys.path.remove(str(HERE.parent))

HEX = core_pin_inputs.HEX
VERSION = core_pin_inputs.VERSION
authenticode_signer = core_pin_inputs.authenticode_signer
read_pin = core_pin_inputs.read_pin
sha256 = core_pin_inputs.sha256

ADOPTERS = ('comfyui', 'opencode')


def stage(source, destination):
    for name in ('bootstrap.go', 'bootstrap_test.go', 'main_windows.go', 'platform_windows.go',
                 'platform_windows_test.go'):
        shutil.copyfile(source / name, destination / name)
    (destination / 'distribution').mkdir()
    shutil.copyfile(GO_CODEC, destination / 'distribution/rec.go')
    (destination / 'go.mod').write_text('module openabstractions/adopter-bootstrap\n\ngo 1.26.0\n', encoding='utf-8')


def compiler_environment():
    environment = {key: value for key, value in os.environ.items() if not key.upper().startswith(('GO', 'CGO'))}
    return dict(environment, GOWORK='off', GOENV='off', GOPROXY='off', GOSUMDB='off', GOTOOLCHAIN='local',
                GOTELEMETRY='off', CGO_ENABLED='0')


def build(*, adopter, version, pin_file, pin_digest, msi, policy, output, go):
    if adopter not in ADOPTERS or not VERSION.fullmatch(version) or not HEX.fullmatch(pin_digest):
        raise ValueError('use an exact adopter release version and reviewed CorePin digest')
    pin = read_pin(pin_file, expected_sha256=pin_digest)
    expected_name = f'{adopter}-{version}.msi'
    if msi.name != expected_name:
        raise ValueError(f'the signed MSI must be named {expected_name}')
    certificate = json.loads(policy.read_bytes())['certificate']
    signer = authenticode_signer(msi)
    if (signer.get('status') != 'Valid' or signer.get('sha256') != certificate['sha256']
            or signer.get('thumbprint') != certificate['sha1']):
        raise ValueError(f'{msi.name} is not validly signed by the approved adopter certificate')
    size = msi.stat().st_size
    if not 0 < size < 2 * 1024 * 1024 * 1024:
        raise ValueError(f'{msi.name} exceeds the allowed release asset size')
    record = dict(Adopter=adopter, Version=version, CorePinSHA256=pin_digest,
                  MSI=dict(Name=msi.name, Bytes=size, SHA256=sha256(msi), Certificate=certificate['sha256'],
                           URL=f'https://github.com/openabstractions/adopter-{adopter}/releases/download/v{version}/{msi.name}'))
    output = output.resolve()
    if output.name != f'{adopter}-setup-{version}.exe':
        raise ValueError('name the launcher for its exact public adopter release')
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='oa-bootstrap-', dir=output.parent) as temporary:
        root = Path(temporary)
        stage(HERE, root)
        (root / 'core-pin.json').write_bytes(pin_file.read_bytes())
        read_pin(root / 'core-pin.json', version=pin.version, expected_sha256=pin_digest)
        (root / 'adopter-seal.json').write_text(json.dumps(record, sort_keys=True), encoding='utf-8')
        (root / 'embedded.go').write_text('''package main

import _ "embed"

//go:embed core-pin.json
var embeddedCorePin []byte

//go:embed adopter-seal.json
var embeddedAdopterSeal []byte

func init() {
    corePinBytes = embeddedCorePin
    adopterSealBytes = embeddedAdopterSeal
}
''', encoding='utf-8')
        temporary_exe = root / output.name
        subprocess.run([go, 'build', '-trimpath', '-buildvcs=false', '-ldflags=-s -w -H windowsgui',
                        '-o', str(temporary_exe), '.'], cwd=root, check=True, timeout=600,
                       env=dict(compiler_environment(), GOOS='windows', GOARCH='amd64'))
        temporary_exe.replace(output)
    return record


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--go', default='go')
    parser.add_argument('--test', action='store_true')
    parser.add_argument('--adopter', choices=ADOPTERS)
    parser.add_argument('--version')
    parser.add_argument('--pin', type=Path)
    parser.add_argument('--pin-sha256')
    parser.add_argument('--msi', type=Path)
    parser.add_argument('--policy', type=Path)
    parser.add_argument('--out', type=Path)
    args = parser.parse_args()
    if args.test:
        with tempfile.TemporaryDirectory(prefix='oa-bootstrap-test-') as temporary:
            stage(HERE, Path(temporary))
            subprocess.run([args.go, 'test', './...'], cwd=temporary, env=compiler_environment(), check=True, timeout=300)
        return
    if not all((args.adopter, args.version, args.pin, args.pin_sha256, args.msi, args.policy, args.out)):
        parser.error('the exact adopter, release version, CorePin, signed MSI, signing policy and output are required')
    print(json.dumps(build(adopter=args.adopter, version=args.version, pin_file=args.pin, pin_digest=args.pin_sha256,
                           msi=args.msi, policy=args.policy, output=args.out, go=args.go), sort_keys=True))


if __name__ == '__main__':
    main()
