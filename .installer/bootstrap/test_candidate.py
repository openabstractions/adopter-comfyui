"""Run with py -3.12 -m unittest discover -s adopters/shared-runtime/installer."""

import hashlib
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest import mock
import zipfile

import build_bootstrap
import candidate


class Candidate(unittest.TestCase):
    def test_msi_comes_only_from_redist_signing_for_this_source(self):
        repo, source = 'openabstractions/adopter-comfyui', 'a' * 40
        msi = b'signed installer'
        record = dict(kind='adopter', repository=repo, source=source, version='0.9.0', signing=dict(run=5, attempt=1),
                      files=[dict(name='comfyui-0.9.0.msi', sha256=hashlib.sha256(msi).hexdigest(), bytes=len(msi),
                                  unsigned_sha256='3' * 64)])
        buffer = io.BytesIO()
        with zipfile.ZipFile(buffer, 'w') as capsule:
            capsule.writestr('comfyui-0.9.0.msi', msi)
            capsule.writestr('app-signing.json', json.dumps(record))
        data = buffer.getvalue()
        digest = hashlib.sha256(data).hexdigest()
        base = 'repos/openabstractions/redist/actions/'
        responses = {base + 'runs/5': dict(id=5, path='.github/workflows/app-signing.yml', event='workflow_dispatch',
                                           repository=dict(full_name='openabstractions/redist'), head_branch='main',
                                           status='completed', conclusion='success', run_attempt=1,
                                           actor=dict(login='ReinisLusis'), triggering_actor=dict(login='ReinisLusis')),
                     base + 'artifacts/6': dict(id=6, expired=False, name='app-signed-adopter-comfyui-0.9.0-1',
                                                digest='sha256:' + digest, workflow_run=dict(id=5)),
                     base + 'artifacts/6/zip': data}
        api = lambda endpoint, raw=False: responses[endpoint]
        with tempfile.TemporaryDirectory() as temporary:
            out = Path(temporary) / 'comfyui-0.9.0.msi'
            proof = candidate.signed_file(repo, source, 5, 6, digest, '0.9.0', out.name, out, api=api)
            self.assertEqual((out.read_bytes(), proof['unsigned_sha256']), (msi, '3' * 64))
            with self.assertRaisesRegex(ValueError, 'another repository, commit'):
                candidate.signed_file(repo, 'f' * 40, 5, 6, digest, '0.9.0', out.name, Path(temporary) / 'x', api=api)

    @unittest.skipUnless(os.name == 'nt', 'builds a Windows executable with the installed Go compiler')
    def test_build_binds_receipt_and_compiles_windows_launcher(self):
        with tempfile.TemporaryDirectory() as temporary:
            folder = Path(temporary)
            pin_file, msi, output = (folder / name for name in
                ('core-pin.json', 'comfyui-0.9.0.msi', 'comfyui-setup-0.9.0.exe'))
            certificate = dict(sha1='A' * 40, sha256='B' * 64, subject='Test publisher', issuer='Test issuer')
            setup = 'OpenAbstractions-Setup-0.9.0.exe'
            repo = 'https://github.com/openabstractions/redist/releases/'
            pin = dict(schema=1, version='0.9.0', release=repo + 'tag/v0.9.0', modules=[], assets=[],
                       setup=dict(name=setup, url=repo + 'download/v0.9.0/' + setup,
                                  sha256='1' * 64, bytes=400, signer=certificate))
            pin_file.write_text(json.dumps(pin), encoding='utf-8')
            msi.write_bytes(b'example installer')
            policy = folder / 'policy.json'
            policy.write_text(json.dumps({'certificate': certificate}), encoding='utf-8')
            observed = dict(status='Valid', thumbprint=certificate['sha1'], sha256=certificate['sha256'])
            with mock.patch.object(build_bootstrap, 'authenticode_signer', return_value=observed):
                record = build_bootstrap.build(adopter='comfyui', version='0.9.0', pin_file=pin_file,
                    pin_digest=build_bootstrap.sha256(pin_file), msi=msi, policy=policy, output=output, go='go')
            self.assertEqual(record['MSI']['SHA256'], hashlib.sha256(msi.read_bytes()).hexdigest())
            self.assertEqual(output.read_bytes()[:2], b'MZ')


if __name__ == '__main__':
    unittest.main()
