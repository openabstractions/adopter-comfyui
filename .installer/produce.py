#!/usr/bin/env python3
"""Build an adopter's installer unsigned, in the stages redist's app-signing route signs.

Owner policy 2026-12-02: adopters build unsigned in their own repositories and redist
signs. One signing run covers one sign plan: redist signs the plan's inner files, runs
`package` from the admitted commit with no signing secret, then signs the outer MSI.

Every stage takes --adopter A --source SRC --tools REDIST --version V --out DIR.

  produce.py upstream     [--core-version C]       pinned third-party inputs; for ComfyUI the
                                                   public OA modules its plugin carries, at vC
  produce.py dependencies --package-set DIR        OpenCode's lock-bound npm cache
  produce.py inputs       OpenCode: --package-set DIR --node ZIP --parser TGZ --dependency-cache DIR
                          ComfyUI: --include-root DIR
  produce.py prepare      --inputs FILE
  produce.py package      --unsigned DIR (--signed DIR | --preview) [--desktop EXE]
  produce.py adopt-watcher --signed FILE           commit redist's signed watcher.node and its pin

OpenCode is its integration MSI. ComfyUI is its plugin-only extension MSI (ruling q129): the
node, OA's Python clients, the connector and the host-folder action; no backend and no Desktop.
SRC is the adopter repository root. REDIST is a redist checkout (windows/, scripts/), or this
repository's root, whose app builder, WiX helpers and npm packer the stages use. prepare writes
DIR/sign-plan.json listing the inner files and the package stage; package writes the MSI and
its own one-file plan. The native stage needs an x64 MSVC developer environment.

package --preview builds a preview MSI from the unsigned folder itself: the inner files are the
planned unsigned ones, rechecked against the sign plan's pins (architect ruling 2026-12-06,
comfy-msi-in-preview). A release run passes --signed; msi.yml never passes --preview.
"""
import argparse
import struct
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

HERE = Path(__file__).resolve().parent
INNER = {'opencode': ('installer_host.dll', 'desktop_preflight.exe'),
         'comfyui': ('comfyui-connector.exe', 'hostfolder.dll')}
NATIVE_ROLES = {'installer_host.dll': 'installer-host', 'desktop_preflight.exe': 'preflight'}
WATCHER = 'watcher/watcher.node'


def authenticode_signed(path):
    """Whether a PE file carries a certificate table (signature verification is redist's)."""
    data = Path(path).read_bytes()
    offset = struct.unpack_from('<I', data, 0x3C)[0]
    magic = struct.unpack_from('<H', data, offset + 24)[0]
    directory = offset + 24 + (112 if magic == 0x20B else 96) + 4 * 8
    return struct.unpack_from('<II', data, directory) != (0, 0)


def load(path, name):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.path.insert(0, str(Path(path).parent))
    try:
        spec.loader.exec_module(module)
    finally:
        sys.path.remove(str(Path(path).parent))
    return module


def app_signing():
    for path in (HERE.parent / 'app_signing.py', HERE.parents[2] / 'research/org-edits/redist/app_signing.py'):
        if path.is_file():
            return load(path, 'adopter_produce_app_signing')
    raise FileNotFoundError('app_signing.py is missing beside .installer')


def sha256(path):
    with open(path, 'rb') as stream:
        return hashlib.file_digest(stream, 'sha256').hexdigest()


def pin(path):
    return dict(path=str(Path(path).resolve()), sha256=sha256(path), bytes=Path(path).stat().st_size)


class Layout:
    """Where an adopter source and the redist tooling keep what the stages call."""

    def __init__(self, adopter, source, tools):
        if adopter not in INNER:
            raise SystemExit(f'{adopter}: no unsigned producer yet; produce.py builds {", ".join(INNER)}')
        self.adopter, self.source, self.tools = adopter, Path(source).resolve(), Path(tools).resolve()
        nested = self.source / 'adopters' / adopter
        self.app = nested if nested.is_dir() else self.source
        windows = self.tools / 'windows'
        self.windows = windows if windows.is_dir() else self.tools / 'installer'
        self.builder = self.app / 'installer/build_installer.py'
        self.app_builder = self.windows / 'apps/build_app.py'
        self.extension_builder = self.windows / 'apps/build_extension.py'
        installer = self.source / '.installer/extension.json'
        self.extension = installer if installer.is_file() else self.app / 'extension.json'

    def run(self, *args):
        subprocess.run([sys.executable, '-B', str(self.builder), '--app-builder', str(self.app_builder), *map(str, args)],
                       check=True, cwd=self.app)


def fetch(url, target, *, sha256_hex=None, sha512_hex=None, limit, headers=None):
    import urllib.request
    request = urllib.request.Request(url, headers=headers or {})
    digest = hashlib.sha512() if sha512_hex else hashlib.sha256()
    size = 0
    # The producing job's timeout-minutes is the caller's budget for the fetch.
    with urllib.request.urlopen(request) as response, open(target, 'xb') as output:
        while block := response.read(1 << 20):
            size += len(block)
            if size > limit:
                raise ValueError(f'{url} exceeds its reviewed size')
            digest.update(block)
            output.write(block)
    if digest.hexdigest() != (sha512_hex or sha256_hex):
        Path(target).unlink()
        raise ValueError(f'{url} differs from its reviewed digest')


def upstream(args):
    """The pinned third-party inputs: Node for the config worker, jsonc-parser and the Desktop installer."""
    import base64
    layout = Layout(args.adopter, args.source, args.tools)
    out = args.out.resolve()
    out.mkdir(parents=True)
    if args.adopter == 'comfyui':
        return comfyui_sources(layout, args.core_version, out / 'include-root')
    node = load(layout.tools / 'scripts/node_build_inputs.py', 'adopter_produce_node_inputs')
    node.download(node.NODE_WINDOWS_URL, out / node.NODE_WINDOWS_NAME, node.NODE_WINDOWS_SHA256, 48 << 20)
    lock = json.loads((layout.app / 'package-lock.json').read_text(encoding='utf-8'))['packages']['node_modules/jsonc-parser']
    algorithm, encoded = lock['integrity'].split('-', 1)
    if algorithm != 'sha512':
        raise ValueError('jsonc-parser lock lacks its SHA-512')
    fetch(lock['resolved'], out / 'jsonc-parser.tgz', sha512_hex=base64.b64decode(encoded).hex(), limit=1 << 20)
    builder = load(layout.builder, 'adopter_produce_builder')
    desktop = builder.UPSTREAM['desktop']
    token = os.environ.get('GH_TOKEN', '')
    fetch(f'https://api.github.com/repos/anomalyco/opencode/releases/assets/{desktop["asset"]}', out / 'desktop.exe',
          sha256_hex=desktop['sha256'], limit=desktop['bytes'],
          headers={'Accept': 'application/octet-stream', **({'Authorization': 'Bearer ' + token} if token else {})})


def comfyui_sources(layout, core_version, root):
    """The public OA repositories the plugin's extension.json includes, at the pinned core's tag."""
    if not core_version:
        raise ValueError('ComfyUI sources need --core-version')
    root.mkdir()
    extension = json.loads(layout.extension.read_text(encoding='utf-8'))
    for repository in sorted({entry['from'].split('/', 1)[0] for entry in extension['include']}):
        if repository == 'adopter-comfyui':
            shutil.copytree(layout.source, root / repository, ignore=shutil.ignore_patterns('.git'))
            continue
        subprocess.run(['git', 'clone', '--quiet', '--depth', '1', '--branch', 'v' + core_version,
                        f'https://github.com/openabstractions/{repository}.git', str(root / repository)], check=True)


def dependencies(args):
    """The plugin's lock-bound npm cache, with the core's SDK packages linked from their archives."""
    import tarfile
    layout = Layout(args.adopter, args.source, args.tools)
    out = args.out.resolve()
    linked_root = out.with_name(out.name + '-sdk')
    linked = []
    for archive in sorted(Path(args.package_set).glob('openabstractions-*.tgz')):
        target = linked_root / archive.stem
        with tarfile.open(archive) as bundle:
            bundle.extractall(target, filter='data')
        linked.append(str(target / 'package'))
    runner = load(layout.app / 'test/run_node_tests.py', 'adopter_produce_node_tests')
    runner.prepare_dependency_cache(layout.app, layout.tools, out, linked=tuple(linked))


def inputs(args):
    """Pack the plugin from this source at the release version and record every pinned input."""
    layout = Layout(args.adopter, args.source, args.tools)
    out = args.out.resolve()
    out.mkdir(parents=True)
    if args.adopter == 'comfyui':
        if not args.include_root:
            raise ValueError('ComfyUI inputs need --include-root')
        record = dict(include_root=str(Path(args.include_root).resolve()))
        (out / 'inputs.json').write_text(json.dumps(record, indent=2) + '\n', encoding='utf-8', newline='\n')
        return record
    packages = load(layout.tools / 'scripts/npm_packages.py', 'adopter_produce_npm_packages')
    closure = load(layout.app / 'npm_closure.py', 'adopter_produce_npm_closure')
    stage = out / 'plugin-stage'
    stage.mkdir()
    directory = packages.stage_source(stage, 'opencode', layout.app, args.version, layout.source / 'LICENSE')
    closure.write_shrinkwrap(directory)
    name, required = packages.required_entries(directory)
    tarball = packages.pack(directory, out)
    packages.verify(name, tarball, required)
    closure.verify_shrinkwrap(name, tarball, directory)
    plugin = out / 'opencode-plugin.tgz'
    os.replace(tarball, plugin)
    shutil.rmtree(stage)
    package_set = out / 'package-set'
    package_set.mkdir()
    for archive in sorted(Path(args.package_set).glob('*.tgz')):
        shutil.copyfile(archive, package_set / archive.name)
    shutil.copyfile(plugin, package_set / f'openabstractions-opencode-{args.version}.tgz')
    record = dict(plugin=pin(plugin), parser=pin(args.parser), node=pin(args.node),
                  package_set=str(package_set), dependency_cache=str(Path(args.dependency_cache).resolve()))
    (out / 'inputs.json').write_text(json.dumps(record, indent=2) + '\n', encoding='utf-8', newline='\n')
    return record


def prepare(args):
    """Build the payload and the unsigned native files; plan their signing and the package stage."""
    layout = Layout(args.adopter, args.source, args.tools)
    record = json.loads(Path(args.inputs).read_text(encoding='utf-8'))
    out = args.out.resolve()
    out.mkdir(parents=True)
    prepared = out / 'prepared'
    names = [f'prepared/{name}' for name in INNER[args.adopter]]
    if args.adopter == 'comfyui':
        comfyui_prepare(layout, record, prepared)
    else:
        names += opencode_prepare(layout, args, record, out, prepared)
    files = app_signing().plan(out, names)
    plan = json.loads((out / 'sign-plan.json').read_text(encoding='utf-8'))
    plan['package'] = dict(adopter=args.adopter, version=args.version, msi=f'{args.adopter}-{args.version}.msi')
    (out / 'sign-plan.json').write_text(json.dumps(plan, indent=2) + '\n', encoding='utf-8', newline='\n')
    return files


def comfyui_prepare(layout, record, prepared):
    """The connector, the host-folder action and the plugin payload with its OA modules resolved."""
    builder = load(layout.extension_builder, 'adopter_produce_extension_builder')
    prepared.mkdir()
    # The core's pinned Go toolchain builds every OA Go program.
    core = load(layout.windows / 'build.py', 'adopter_produce_core_build')
    environment, _, _ = core.windows_go_environment(dict(os.environ, CGO_ENABLED='0', GOOS='windows', GOARCH='amd64'))
    go = str(Path(environment['GOROOT']) / 'bin/go.exe')
    subprocess.run([go, 'build', '-trimpath', '-buildvcs=false', '-ldflags=' + core.ldflags('console'),
                    '-o', str(prepared / INNER['comfyui'][0]), '.'],
                   cwd=layout.app / 'connector', env=environment, check=True)
    builder.build_action(prepared, 'cl')
    extension = builder.read_extension(layout.extension)
    files = builder.payload_files(extension['payload'])
    included = builder.include_files(extension['include'], files, Path(record['include_root']))
    wrapper = prepared / 'wrapper'
    for relative in files:
        target = wrapper / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(extension['payload'] / relative, target)
    for relative, source in included.items():
        target = wrapper / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(source, target)
    descriptor = json.loads(layout.extension.read_text(encoding='utf-8'))
    descriptor.update(payload='wrapper', include=[])
    (prepared / 'extension.json').write_text(json.dumps(descriptor, indent=2) + '\n', encoding='utf-8', newline='\n')
    for leftover in prepared.iterdir():
        if leftover.is_file() and leftover.name not in (*INNER['comfyui'], 'extension.json'):
            leftover.unlink()


def opencode_prepare(layout, args, record, out, prepared):
    """The integration payload and its two native files; OA's watcher.node while it is unsigned."""
    layout.run('--phase', 'prepare-native', '--version', args.version, '--out', prepared,
               '--plugin', record['plugin']['path'], '--plugin-sha256', record['plugin']['sha256'],
               '--plugin-bytes', record['plugin']['bytes'], '--parser-tgz', record['parser']['path'],
               '--node-archive', record['node']['path'], '--package-set', record['package_set'],
               '--dependency-cache', record['dependency_cache'])
    # The package stage runs elsewhere: keep the plugin inputs the receipt pins, by content.
    receipt = json.loads((prepared / 'payload-receipt.json').read_text(encoding='utf-8'))
    composition = receipt['bundled_plugin']
    retained = out / 'retained'
    retained.mkdir()
    for value in (composition, composition['original_plugin'],
                  *[dict(value, path=path) for path, value in composition['packages'].items()]):
        target = retained / (value['sha256'] + '.tgz')
        if not target.exists():
            shutil.copyfile(value['path'], target)
    Path(composition['path']).unlink()
    watcher = layout.app / 'installer/desktop-fix/watcher.node'
    if authenticode_signed(watcher):
        return []
    # Signed once through this plan; adopt-watcher commits the signed bytes and their one pin.
    (out / WATCHER).parent.mkdir()
    shutil.copyfile(watcher, out / WATCHER)
    return [WATCHER]


def package(args):
    """Package the signed native files into the MSI; plan the MSI's signing. With --preview the
    planned unsigned files stand in for the signed ones."""
    layout = Layout(args.adopter, args.source, args.tools)
    signing = app_signing()
    preview = getattr(args, 'preview', False)
    if preview == (getattr(args, 'signed', None) is not None):
        raise ValueError('package takes exactly one of --signed and --preview')
    unsigned, out = Path(args.unsigned).resolve(), args.out.resolve()
    plan = json.loads((unsigned / 'sign-plan.json').read_text(encoding='utf-8'))
    if plan.get('package', {}).get('adopter') != args.adopter or plan['package']['version'] != args.version:
        raise ValueError('the unsigned build was planned for another adopter or version')
    planned = signing.planned(unsigned)
    if preview:
        signed, signed_pins = unsigned, {item['name']: item for item in planned}
    else:
        signed = Path(args.signed).resolve()
        record = json.loads((signed / signing.RECORD).read_text(encoding='utf-8'))
        signed_pins = {item['name']: item for item in record['files']}
    if sorted(signed_pins) != sorted(item['name'] for item in plan['files']):
        raise ValueError('the signed files differ from the plan')
    out.mkdir(parents=True)
    work = out / 'prepared'
    shutil.copytree(unsigned / 'prepared', work)
    signed_files = {}
    for name in INNER[args.adopter]:
        item = signed_pins[f'prepared/{name}']
        path = signed / 'prepared' / name
        if (sha256(path), path.stat().st_size) != (item['sha256'], item['bytes']):
            raise ValueError(f'signed {name} differs from its signing record')
        signed_files[name] = (path, item)
    if args.adopter == 'comfyui':
        msi = comfyui_package(layout, args, work, signed_files)
    else:
        msi = opencode_package(layout, args, unsigned, work, signed_files)
    target = out / plan['package']['msi']
    os.replace(msi, target)
    shutil.rmtree(work)
    outer = [target.name]
    if WATCHER in signed_pins and not preview:
        # Already signed: redist's MSI signing reads it back and keeps its signature.
        shutil.copyfile(signed / WATCHER, out / 'watcher.node')
        outer.append('watcher.node')
    return signing.plan(out, outer)


def comfyui_package(layout, args, work, signed_files):
    builder = load(layout.extension_builder, 'adopter_produce_extension_builder')
    program, _ = signed_files['comfyui-connector.exe']
    action, pinned = signed_files['hostfolder.dll']
    if builder.main(['--extension', str(work / 'extension.json'), '--publisher', 'OpenAbstractions',
                     '--version', args.version, '--out', str(work / 'package'), '--program', str(program),
                     '--action-dll', str(action), '--action-sha256', pinned['sha256'],
                     '--action-bytes', str(pinned['bytes'])]):
        raise ValueError('the ComfyUI plugin MSI did not build')
    return work / 'package' / f'comfyui-{args.version}.msi'


def opencode_package(layout, args, unsigned, work, signed_files):
    desktop = args.desktop
    if desktop is None:
        fetched = work.with_name('upstream')
        upstream(argparse.Namespace(**{**vars(args), 'out': fetched}))
        desktop = fetched / 'desktop.exe'
    natives = []
    for name, (path, item) in signed_files.items():
        role = NATIVE_ROLES[name]
        natives += [f'--{role}', path, f'--{role}-sha256', item['sha256'], f'--{role}-bytes', item['bytes']]
    layout.run('--phase', 'package', '--version', args.version, '--out', work, '--desktop', desktop,
               '--retained-inputs', unsigned / 'retained', *natives)
    return work / f'opencode-{args.version}.msi'


def adopt_watcher(args):
    """Commit redist's signed watcher.node and move its pin, the one record, to the signed bytes."""
    layout = Layout('opencode', args.source, args.tools)
    signed = Path(args.signed)
    if not authenticode_signed(signed):
        raise ValueError('adopt-watcher takes the watcher.node redist signed')
    target = layout.app / 'installer/desktop-fix/watcher.node'
    record_path = next(path for path in (layout.app / 'installer/installer_fixups.json',
                                         layout.source / 'mcp-gateway/product/installer_fixups.json') if path.is_file())
    record = json.loads(record_path.read_text(encoding='utf-8'))
    fixup = record['opencode-official']
    old = sha256(target)
    if fixup['Fixed'] != [old]:
        raise ValueError('the committed watcher.node differs from its pin')
    shutil.copyfile(signed, target)
    fixup['Fixed'] = [sha256(target)]
    fixup['FixedBytes'] = target.stat().st_size
    fixup['Earlier'] = sorted({*fixup['Earlier'], old})
    record_path.write_text(json.dumps(record, indent=2) + '\n', encoding='utf-8', newline='\n')
    notices = layout.app / 'third-party.tsv'
    notices.write_text(notices.read_text(encoding='utf-8').replace(old, fixup['Fixed'][0]), encoding='utf-8', newline='\n')
    return fixup


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__.split('\n')[0])
    stages = parser.add_subparsers(dest='stage', required=True)
    commands = {}
    for name, function in (('upstream', upstream), ('dependencies', dependencies), ('inputs', inputs),
                           ('prepare', prepare), ('package', package), ('adopt-watcher', adopt_watcher)):
        stage = stages.add_parser(name)
        stage.add_argument('--adopter', required=True)
        stage.add_argument('--source', type=Path, required=True)
        stage.add_argument('--tools', type=Path, required=True)
        stage.add_argument('--version', required=name != 'adopt-watcher')
        stage.add_argument('--out', type=Path, required=name != 'adopt-watcher')
        commands[name] = (stage, function)
    stage = commands['inputs'][0]
    for option in ('--package-set', '--node', '--parser', '--dependency-cache', '--include-root'):
        stage.add_argument(option, type=Path)
    commands['upstream'][0].add_argument('--core-version')
    commands['adopt-watcher'][0].add_argument('--signed', type=Path, required=True)
    commands['prepare'][0].add_argument('--inputs', type=Path, required=True)
    commands['dependencies'][0].add_argument('--package-set', type=Path, required=True)
    stage = commands['package'][0]
    stage.add_argument('--unsigned', type=Path, required=True)
    trust = stage.add_mutually_exclusive_group(required=True)
    trust.add_argument('--signed', type=Path)
    trust.add_argument('--preview', action='store_true',
                       help='preview build: package the planned unsigned files; never used by msi.yml')
    stage.add_argument('--desktop', type=Path)
    args = parser.parse_args(argv)
    commands[args.stage][1](args)
    return 0


if __name__ == '__main__':
    sys.exit(main())
