"""Validate an independently reviewed core release pin and its named files."""

import hashlib
import json
import os
import re
import subprocess
from pathlib import Path

from distribution import Refusal, decode_core_pin

CORE_REPO = 'openabstractions/redist'
PIN = 'core-pin.json'
NAME = re.compile(r'[A-Za-z0-9][A-Za-z0-9._+-]*')
HEX = re.compile(r'[0-9a-f]{64}')
VERSION = re.compile(r'(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)')
GO_VERSION = re.compile(r'v[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?')
MODULE = re.compile(r'github\.com/openabstractions/[a-z][a-z0-9-]*(?:/[a-zA-Z0-9_-]+)*')
GO_HASH = re.compile(r'h1:[A-Za-z0-9+/]{43}=')
SURFACES = ('messages', 'agent', 'asks')
SDK_SUFFIX = {'npm': '.tgz', 'wheel': '.whl'}


def release_url(repo, version):
    return f'https://github.com/{repo}/releases/tag/v{version}'


def download_url(repo, version, name):
    return f'https://github.com/{repo}/releases/download/v{version}/{name}'


def sha256(path):
    digest = hashlib.sha256()
    with Path(path).open('rb') as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b''):
            digest.update(block)
    return digest.hexdigest()


def read_pin(path, *, repo=CORE_REPO, version=None, expected_sha256=None):
    """Decode a closed CorePin and bind it to the exact release and optional reviewed digest."""
    with Path(path).open('rb') as stream:
        raw = stream.read((2 * 1024 * 1024) + 1)
    if len(raw) > 2 * 1024 * 1024:
        raise RuntimeError(f'{path} exceeds the CorePin size limit')
    if expected_sha256 is not None and hashlib.sha256(raw).hexdigest() != expected_sha256:
        raise RuntimeError(f'{path} differs from the reviewed CorePin SHA-256')
    try:
        pin = decode_core_pin(raw)
    except Refusal as exc:
        raise RuntimeError(f'{path} is not a valid CorePin ({exc})') from exc
    if (pin.schema != 1 or not VERSION.fullmatch(pin.version)
            or (version is not None and pin.version != version)
            or pin.release != release_url(repo, pin.version)):
        raise RuntimeError(f'{path} does not name the expected {repo} core release')

    setup = pin.setup
    if setup.name != f'OpenAbstractions-Setup-{pin.version}.exe':
        raise RuntimeError(f'{path} does not name the expected Setup')
    signer = setup.signer
    if (not re.fullmatch('[0-9A-F]{40}', signer.sha1) or not re.fullmatch('[0-9A-F]{64}', signer.sha256)
            or not signer.subject or not signer.issuer):
        raise RuntimeError(f'{path} names no valid Setup signer')

    names = {PIN}
    for row in [setup, *pin.assets]:
        if (row.name.casefold() in names or not NAME.fullmatch(row.name) or not HEX.fullmatch(row.sha256)
                or row.bytes <= 0 or row.url != download_url(repo, pin.version, row.name)):
            raise RuntimeError(f'{path} has a malformed or duplicate file row for {row.name!r}')
        names.add(row.name.casefold())
    for row in pin.assets:
        if row.kind in SDK_SUFFIX:
            if not row.name.endswith(SDK_SUFFIX[row.kind]) or not row.package or not row.version or row.surface:
                raise RuntimeError(f'{path} has a malformed SDK row for {row.name!r}')
        elif (row.kind != 'mcp-tools' or row.surface not in SURFACES or row.name != row.surface + '-tools.json'
              or row.package or row.version):
            raise RuntimeError(f'{path} has a malformed catalogue row for {row.name!r}')

    modules = set()
    for row in pin.modules:
        if (row.module in modules or not MODULE.fullmatch(row.module) or not GO_VERSION.fullmatch(row.version)
                or not GO_HASH.fullmatch(row.sum) or not GO_HASH.fullmatch(row.gomodsum)):
            raise RuntimeError(f'{path} has a malformed or duplicate module row for {row.module!r}')
        modules.add(row.module)
    return pin


def verify_file(directory, row):
    path = Path(directory) / row.name
    if not path.is_file() or path.stat().st_size != row.bytes or sha256(path) != row.sha256:
        raise RuntimeError(f'{row.name} differs from {PIN}')
    return path


def authenticode_signer(path):
    """status, signer thumbprint and signer certificate SHA-256 of path, from Windows' own signature check."""
    if os.name != 'nt':
        raise RuntimeError('the signer is read with Get-AuthenticodeSignature on Windows')
    script = ("$s = Get-AuthenticodeSignature -LiteralPath $env:OA_SIGNED_FILE; $c = $s.SignerCertificate; "
              "$h = if ($c) { -join ([Security.Cryptography.SHA256]::Create().ComputeHash($c.RawData) | "
              "ForEach-Object { $_.ToString('X2') }) } else { '' }; "
              "[pscustomobject]@{status=[string]$s.Status; thumbprint=[string]$c.Thumbprint; sha256=$h} | ConvertTo-Json")
    out = subprocess.run(['powershell.exe', '-NoProfile', '-NonInteractive', '-Command', script], check=True,
                         capture_output=True, text=True, env=dict(os.environ, OA_SIGNED_FILE=str(path))).stdout
    return json.loads(out)


def verify_setup_signer(path, signer, read=None):
    observed = (read or authenticode_signer)(path)
    if (observed.get('status') != 'Valid' or observed.get('thumbprint', '').upper() != signer.sha1
            or observed.get('sha256', '').upper() != signer.sha256):
        raise RuntimeError(f'{Path(path).name} is not validly signed by the CorePin signer ({signer.sha1})')
