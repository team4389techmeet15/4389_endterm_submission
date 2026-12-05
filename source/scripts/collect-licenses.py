#!/usr/bin/env python3
"""Writes the license notices of the app bundle (docs/design/configuration.md, section 11.3).

It writes RESOURCES/licenses/index.json, one entry for each bundled third-party component:
{"id", "name", "version", "license", "files"}. Each file is a path relative to RESOURCES.
A notice that the bundle already holds is listed in place: the license files of each Python
package in its dist-info, the CPython license, and the model's LICENSE and NOTICE. The script
copies into RESOURCES/licenses only the notices that the bundle does not hold otherwise: the Tor
notices, the GPL-3.0 text and the directions to the source of Tor, the license files of Foundry and
Helios, the pinned license file of each library that libpython links (--python-library), CPython's
own notices for the software it incorporates and the HACL* license (--cpython-notice), and a pinned
license file for a Python package whose wheel holds none.
The detector build strips contributor lists, so a dist-info that still holds one fails the run.
When a package's license names its contributor list, as in "(see AUTHORS file)", the script writes
a note with that copyright line into RESOURCES/licenses.
A Python package with no license file fails the run, and a failed run writes nothing.

It also copies the license files of the code that the app's Go programs hold:
- Each module that `go list -deps` names for the main package of each --go-binary, with the build
  tags and platform that the program's build information records. The build information must name
  the same modules at the same versions, so the notices cover every linked module. `go list -m
  -json all` gives each module's folder in the module cache. The files are those in the module's
  root folder and in each folder of a linked package, with its subfolders that hold no package of
  that build, such as C sources that cgo builds.
- The Go standard library and runtime, from the Go distribution that built the programs.
- Each production package in the package-lock.json of each --npm-root, from its node_modules. For
  a root that --npm-bundled ROOT=FILE names, only the packages whose lock keys FILE lists: the
  packages that the root's bundles hold.
  A package that two roots or two folders hold at one version is listed once. A package held at
  more than one version gets one entry for each version, with the version in its id.
--asset-license lists a bundled file that no package manager carries, such as the app's font, with its
license text.
Contributor lists (AUTHORS, CONTRIBUTORS) are not copied. A module or package with no license file
fails the run, unless --npm-license NAME@VERSION=FILE gives an npm package its notice: a pinned
file, or, for a relative FILE, the file of that name in the package's folder (a README whose
license section is the package's only license text). Each --npm-license must name a package that
holds no license file of its own.

Usage: collect-licenses.py --resources DIR --tor-docs DIR --tor-version V --tor-bundle-version V
       --tor-archive-url URL --tor-archive-sha256 SHA --gpl FILE --foundry-version V
       --foundry-license FILE... --helios-version V --helios-license FILE --python-version V
       --python-library ID=VERSION=FILE... --cpython-notice FILE... --go-module-root DIR
       --go-binary FILE... --npm-root DIR...
       [--package-license NAME=FILE]... [--npm-license NAME@VERSION=FILE]... [--npm-bundled ROOT=FILE]...
       [--asset-license ID=NAME=VERSION=LICENSE=FILE]...
"""
import argparse
import email.parser
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

ID = re.compile(r'[a-z0-9][a-z0-9.-]*')
ROOT_NOTICE = re.compile(r'(LICEN[CS]E|COPYING|NOTICE)', re.IGNORECASE)
CONTRIBUTOR_LIST = re.compile(r'(AUTHORS|CONTRIBUTORS|CREDITS|THANKS|MAINTAINERS|ACKS)(\.[^.]+)?', re.IGNORECASE)
CONTRIBUTOR_REF = re.compile(r'\bsee (?:the )?((?:AUTHORS|CONTRIBUTORS|CREDITS|THANKS|MAINTAINERS|ACKS)(?:\.\w+)?) file\b',
                             re.IGNORECASE)
# A license file of a Go module or an npm package. A source file such as license.go is none.
NOTICE_FILE = re.compile(r'(LICEN[CS]E|COPYING|NOTICE|PATENTS)([-._].*)?', re.IGNORECASE)
CODE_SUFFIXES = {'.go', '.s', '.c', '.h', '.js', '.mjs', '.cjs', '.ts', '.json', '.py'}
# The main license file of a Go module or npm package, in the order that picks its label.
# COPYING.LESSER comes first: the LGPL-3.0 adds permissions to the GPL-3.0 text beside it.
MAIN_LICENSE = ('copying.lesser', 'license', 'license.txt', 'license.md', 'licence', 'copying', 'copying.txt')
# The label of a main license text: the first entry whose phrases the text holds all of.
LABELS = (
    ('LGPL-3.0', ('GNU LESSER GENERAL PUBLIC LICENSE', 'Version 3')),
    ('GPL-3.0', ('GNU GENERAL PUBLIC LICENSE', 'Version 3')),
    ('Apache-2.0', ('Apache License', 'Version 2.0')),
    ('MPL-2.0', ('Mozilla Public License Version 2.0',)),
    ('MIT', ('Permission is hereby granted, free of charge',)),
    ('ISC', ('Permission to use, copy, modify, and/or distribute this software for any purpose',)),
    ('BSD-3-Clause', ('Redistribution and use in source and binary forms', 'to endorse or promote')),
    ('BSD-2-Clause', ('Redistribution and use in source and binary forms',)),
)

# The libraries that python-build-standalone links into libpython3.12.dylib: their names and licenses.
# The build passes the version and the pinned license file of each (cmd/desktop/helpers/binaries.lock).
PYTHON_LIBRARIES = {
    'openssl': ('OpenSSL', 'Apache-2.0'),
    'bzip2': ('bzip2', 'bzip2-1.0.6'),
    'expat': ('Expat', 'MIT'),
    'mpdecimal': ('mpdecimal', 'BSD-2-Clause'),
    'liblzma': ('liblzma (XZ Utils)', '0BSD'),
    'libffi': ('libffi', 'MIT'),
    'libuuid': ('libuuid', 'BSD-3-Clause'),
}

SOURCE_DIRECTIONS = """Where to get the source code of Tor

This app bundles the tor program {tor_version} from the Tor Expert Bundle {bundle_version} for macOS arm64.
The build downloaded that bundle from {url}
with the SHA-256 {sha}.
The build does not change the program, except that it signs it again with an ad hoc signature, so that macOS runs it.

The command `tor --version` of this program says that this build of Tor is covered by the GNU General Public License, version 3.
The text of that license is in gpl-3.0.txt, next to this file.

The Tor Project publishes the Corresponding Source of this program at no charge, under the licenses in this folder:
- the source code of the Tor {tor_version} release:
  https://archive.torproject.org/tor-package-archive/tor-{tor_version}.tar.gz
- the build recipes of the Tor Expert Bundle {bundle_version} release, in the tor-browser-build repository:
  https://gitlab.torproject.org/tpo/applications/tor-browser-build/-/tags?search=tbb-{bundle_version}
"""

CONTRIBUTOR_NOTE = """{name} {version}: its contributor list

The license of {name} {version} names its {file} file, a list of the people who contributed to it.
This app leaves every contributor list out of its bundle, so the bundle does not hold that file.
The copyright line of that license stays in the license file above, and reads:

{lines}
"""


def fail(msg):
    print(f'collect-licenses: {msg}', file=sys.stderr)
    sys.exit(1)


def normalize(name):
    return re.sub(r'[-_.]+', '-', name).lower()


def run(cmd, cwd, **env):
    r = subprocess.run(cmd, cwd=cwd, capture_output=True, text=True, env=dict(os.environ, **env))
    if r.returncode != 0:
        fail(f'{" ".join(cmd)} failed: {r.stderr.strip()}')
    return r.stdout


def label(files):
    """The license of a Go module or npm package from its main license file in files."""
    by_name = {f.name.lower(): f for f in files}
    main = next((by_name[n] for n in MAIN_LICENSE if n in by_name), None)
    if main is not None:
        text = ' '.join(main.read_text(errors='replace').split())
        for name, phrases in LABELS:
            if all(p in text for p in phrases):
                return name
    return 'See the license files'


def build_info(binary, root):
    """The Go version, main package, main module, build settings and module dependencies that the
    build information of a Go program records."""
    lines = run(['go', 'version', '-m', str(binary)], root).splitlines()
    info = {'go': lines[0].rsplit(': ', 1)[-1].strip(), 'path': '', 'mod': '', 'build': {}, 'deps': {}}
    for line in lines[1:]:
        f = line.split('\t')
        if len(f) < 3:
            continue
        if f[1] in ('path', 'mod'):
            info[f[1]] = f[2]
        elif f[1] == 'build':
            k, _, v = f[2].partition('=')
            info['build'][k] = v
        elif f[1] == 'dep':
            info['deps'][f[2]] = f[3]
    if not info['path']:
        fail(f'{binary} holds no Go build information')
    return info


def is_notice(p):
    return p.is_file() and NOTICE_FILE.fullmatch(p.name) and p.suffix.lower() not in CODE_SUFFIXES


def go_list(root, info, *args):
    """go list with the build tags and platform that the build information of a program records."""
    b = info['build']
    return run(['go', 'list', '-tags', b.get('-tags', ''), *args], root,
               GOOS=b.get('GOOS', ''), GOARCH=b.get('GOARCH', ''), CGO_ENABLED=b.get('CGO_ENABLED', '0'))


def module_notices(root, info, path, folder, packages):
    """The license files of a Go module for one program: those in its root folder, and those in the
    folder of each linked package and in its subfolders that hold no package of that build, such as
    C sources that cgo builds. testdata, vendor and hidden folders hold no linked code."""
    files = {p for p in folder.iterdir() if is_notice(p)}
    todo = list(packages)
    while todo:
        candidates = {}
        while todo:
            for p in todo.pop().iterdir():
                if is_notice(p):
                    files.add(p)
                elif p.is_dir() and not p.name.startswith(('.', '_')) and p.name not in ('testdata', 'vendor'):
                    if any(c.suffix == '.go' and c.is_file() for c in p.iterdir()):
                        candidates[path + '/' + p.relative_to(folder).as_posix()] = p
                    else:
                        todo.append(p)
        if candidates:
            # A folder whose Go files the build excludes, such as a go mod vendor workaround behind
            # its own build tag, is no package: its files belong to the linked package above it.
            # -find selects each package's files without loading its imports.
            out = go_list(root, info, '-e', '-find', '-f', '{{.ImportPath}}|{{len .GoFiles}}|{{len .CgoFiles}}',
                          *candidates)
            for line in out.splitlines():
                imp, go_files, cgo_files = line.split('|')
                if imp in candidates and go_files == '0' and cgo_files == '0':
                    todo.append(candidates[imp])
    return files


def go_modules(root, infos):
    """Each module linked into the programs: {path: (version, module folder, license files)}."""
    stream = run(['go', 'list', '-m', '-json', 'all'], root)
    listed, dec, i = {}, json.JSONDecoder(), 0
    while True:
        while i < len(stream) and stream[i].isspace():
            i += 1
        if i == len(stream):
            break
        m, i = dec.raw_decode(stream, i)
        listed[m['Path']] = m
    main = next(m['Path'] for m in listed.values() if m.get('Main'))
    mods = {}
    for binary, info in infos:
        if info['mod'] != main:
            fail(f'{binary} was built from the module {info["mod"]}, and {root} holds {main}')
        found = {}
        out = go_list(root, info, '-deps', '-f', '{{with .Module}}{{if not .Main}}{{.Path}}|{{$.Dir}}{{end}}{{end}}',
                      info['path'])
        for line in out.splitlines():
            path, _, pkg = line.partition('|')
            found.setdefault(path, set()).add(Path(pkg))
        if set(found) != set(info['deps']):
            fail(f'{binary}: go list and the build information name different modules: '
                 f'{", ".join(sorted(set(found) ^ set(info["deps"])))}')
        for path, packages in found.items():
            m = listed[path]
            version = m.get('Version', '')
            if version != info['deps'][path]:
                fail(f'{binary} links {path} {info["deps"][path]}, and go list -m names {version}')
            folder = (m.get('Replace') or m).get('Dir')
            if not folder:
                fail(f'{path} {version} is not in the module cache. Run go mod download')
            folder = Path(folder)
            mods.setdefault(path, (version, folder, set()))[2].update(module_notices(root, info, path, folder, packages))
    return mods


def npm_packages(root, only=None):
    """Each production package of the package-lock.json in root: (lock key, folder, package.json,
    license files). When only is a set of lock keys, just those packages, each of which must be a
    production package of the lock."""
    lock = json.loads((root / 'package-lock.json').read_text())
    packages = lock.get('packages', {})
    for key in sorted(only or ()):
        meta = packages.get(key)
        if not key or meta is None or meta.get('dev') or meta.get('devOptional'):
            fail(f'{root}: the bundled package {key} is not a production package of package-lock.json')
    for key, meta in sorted(packages.items()):
        if not key or meta.get('dev') or meta.get('devOptional'):
            continue
        if only is not None and key not in only:
            continue
        if not key.startswith('node_modules/') or meta.get('link'):
            fail(f'{root}/package-lock.json: {key} is not a package in node_modules')
        folder = root / key
        if meta.get('optional') and not folder.exists():
            continue
        try:
            pkg = json.loads((folder / 'package.json').read_text())
        except (OSError, ValueError):
            fail(f'{root}: {key} has no package.json. Run npm ci')
        if pkg.get('version') != meta.get('version'):
            fail(f'{root}: {key} holds {pkg.get("version")}, and package-lock.json pins {meta.get("version")}')
        files = sorted(p for p in folder.iterdir() if is_notice(p))
        yield key, folder, pkg, files


def component_id(prefix, name):
    return prefix + re.sub(r'[^a-z0-9.]+', '-', name.lower()).strip('-')


def one(paths, what):
    paths = sorted(paths)
    if len(paths) != 1:
        fail(f'want exactly one {what}, found {len(paths)}')
    return paths[0]


def package_license(meta):
    """The license of a package from its METADATA: the SPDX expression, the License field, or a classifier."""
    if meta.get('License-Expression'):
        return meta['License-Expression'].strip()
    text = (meta.get('License') or '').strip()
    if text and '\n' not in text and len(text) <= 80:
        return text
    for c in meta.get_all('Classifier') or []:
        if c.startswith('License :: '):
            return c.split(' :: ')[-1].strip()
    return 'See the license files'


def main():
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument('--resources', required=True, type=Path)
    ap.add_argument('--tor-docs', required=True, type=Path)
    ap.add_argument('--tor-version', required=True)
    ap.add_argument('--tor-bundle-version', required=True)
    ap.add_argument('--tor-archive-url', required=True)
    ap.add_argument('--tor-archive-sha256', required=True)
    ap.add_argument('--gpl', required=True, type=Path)
    ap.add_argument('--foundry-version', required=True)
    ap.add_argument('--foundry-license', required=True, type=Path, action='append')
    ap.add_argument('--helios-version', required=True)
    ap.add_argument('--helios-license', required=True, type=Path)
    ap.add_argument('--python-version', required=True)
    ap.add_argument('--python-library', default=[], action='append', metavar='ID=VERSION=FILE')
    ap.add_argument('--cpython-notice', default=[], action='append', type=Path, metavar='FILE')
    ap.add_argument('--package-license', default=[], action='append', metavar='NAME=FILE')
    ap.add_argument('--go-module-root', required=True, type=Path)
    ap.add_argument('--go-binary', required=True, type=Path, action='append')
    ap.add_argument('--npm-root', required=True, type=Path, action='append')
    ap.add_argument('--npm-license', default=[], action='append', metavar='NAME@VERSION=FILE')
    ap.add_argument('--npm-bundled', default=[], action='append', metavar='ROOT=FILE')
    ap.add_argument('--asset-license', default=[], action='append', metavar='ID=NAME=VERSION=LICENSE=FILE')
    args = ap.parse_args()

    res = args.resources.resolve()
    out = res / 'licenses'
    if out.exists() or out.is_symlink():
        fail(f'{out} already exists')
    extra = {}
    for item in args.package_license:
        name, sep, file = item.partition('=')
        if not sep or not name or not Path(file).is_file():
            fail(f'--package-license wants NAME=FILE with an existing file: {item}')
        extra[normalize(name)] = Path(file)
    bundled = {}
    for item in args.npm_bundled:
        root, sep, file = item.partition('=')
        if not sep or not root or not Path(file).is_file():
            fail(f'--npm-bundled wants ROOT=FILE with an existing file: {item}')
        keys = {line.strip() for line in Path(file).read_text().splitlines()}
        bundled[Path(root).resolve()] = {k for k in keys if k and not k.startswith('#')}
    if set(bundled) - {r.resolve() for r in args.npm_root}:
        fail('--npm-bundled names a root that no --npm-root gives')
    npm_pins = {}
    for item in args.npm_license:
        spec, sep, file = item.partition('=')
        name, at, version = spec.rpartition('@')
        if not sep or not at or not name or not version or not file:
            fail(f'--npm-license wants NAME@VERSION=FILE: {item}')
        if Path(file).is_absolute() and not Path(file).is_file():
            fail(f'--npm-license {spec}: no such file {file}')
        if not Path(file).is_absolute() and (len(Path(file).parts) != 1 or file in ('.', '..')):
            fail(f'--npm-license {spec}: a relative FILE must be a file name in the package folder')
        if spec in npm_pins:
            fail(f'--npm-license {spec} given twice')
        npm_pins[spec] = Path(file)
    if not re.fullmatch(r'[0-9a-f]{64}', args.tor_archive_sha256):
        fail('--tor-archive-sha256 is not 64 lowercase hex digits')
    pylibs = {}
    for item in args.python_library:
        lib, version, file = (item.split('=', 2) + ['', ''])[:3]
        if lib not in PYTHON_LIBRARIES or not version or not Path(file).is_file():
            fail(f'--python-library wants ID=VERSION=FILE with a known ID and an existing file: {item}')
        if lib in pylibs:
            fail(f'--python-library {lib} given twice')
        pylibs[lib] = (version, Path(file))
    missing = sorted(set(PYTHON_LIBRARIES) - set(pylibs))
    if missing:
        fail(f'no --python-library for {", ".join(missing)}')
    if not args.cpython_notice:
        fail('no --cpython-notice: CPython holds third-party code whose notices LICENSE.txt does not carry')

    assets = []
    for item in args.asset_license:
        comp, name, version, lic, file = (item.split('=', 4) + [''] * 5)[:5]
        if not all((comp, name, version, lic)) or not Path(file).is_file():
            fail(f'--asset-license wants ID=NAME=VERSION=LICENSE=FILE with an existing file: {item}')
        assets.append((comp, name, version, lic, Path(file)))

    stage = Path(tempfile.mkdtemp(prefix='licenses.', dir=res))
    entries = []

    def copy(comp, src, name=None):
        src = Path(src)
        if not src.is_file() or src.is_symlink():
            fail(f'not a regular file: {src}')
        dest = stage / comp / (name or src.name)
        dest.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(src, dest)
        return 'licenses/' + dest.relative_to(stage).as_posix()

    def in_place(path):
        if not path.is_file() or path.is_symlink():
            fail(f'not a regular file: {path}')
        return path.relative_to(res).as_posix()

    def add(comp, name, version, lic, files):
        if not ID.fullmatch(comp) or '..' in comp:
            fail(f'bad component id {comp!r}')
        if not files:
            fail(f'{name} {version} has no license file')
        entries.append({'id': comp, 'name': name, 'version': version, 'license': lic, 'files': files})

    try:
        tor = [copy('tor', args.tor_docs / n) for n in ('tor.txt', 'libevent.txt', 'openssl.txt')]
        tor.append(copy('tor', args.gpl, 'gpl-3.0.txt'))
        directions = stage / 'tor' / 'source-directions.txt'
        directions.write_text(SOURCE_DIRECTIONS.format(tor_version=args.tor_version, bundle_version=args.tor_bundle_version,
                                                       url=args.tor_archive_url, sha=args.tor_archive_sha256))
        tor.append('licenses/tor/source-directions.txt')
        add('tor', 'Tor', f'{args.tor_version} (Tor Expert Bundle {args.tor_bundle_version})',
            'BSD-3-Clause, with libevent (BSD-3-Clause) and OpenSSL (Apache-2.0). This build declares GPL-3.0.', tor)
        add('foundry', 'Foundry (anvil)', args.foundry_version, 'MIT OR Apache-2.0',
            sorted(copy('foundry', f) for f in args.foundry_license))
        add('helios', 'Helios', args.helios_version, 'MIT', [copy('helios', args.helios_license, 'LICENSE')])

        go_root = args.go_module_root.resolve()
        infos = [(b, build_info(b, go_root)) for b in args.go_binary]
        for path, (version, folder, notices) in sorted(go_modules(go_root, infos).items()):
            if not notices:
                fail(f'the Go module {path} {version} holds no license file')
            found = sorted((p.relative_to(folder).as_posix(), p) for p in notices)
            comp = component_id('go-', path)
            add(comp, path, version, label([p for rel, p in found if '/' not in rel]),
                [copy(comp, p, rel) for rel, p in found])
        goroot = Path(run(['go', 'env', 'GOROOT'], go_root).strip())
        goversion = run(['go', 'env', 'GOVERSION'], go_root).strip()
        for binary, info in infos:
            if info['go'] != goversion:
                fail(f'{binary} was built with {info["go"]}, and the go here is {goversion}')
        # Homebrew keeps the license of the Go distribution one folder above GOROOT.
        golicense = next((p for p in (goroot / 'LICENSE', goroot.parent / 'LICENSE')
                          if p.is_file() and 'The Go Authors' in p.read_text(errors='replace')), None)
        if golicense is None:
            fail(f'no license file of the Go distribution in {goroot} or the folder above it')
        gofiles = [copy('go', golicense, 'LICENSE')]
        if (goroot / 'PATENTS').is_file():
            gofiles.append(copy('go', goroot / 'PATENTS'))
        add('go', 'Go (standard library and runtime)', goversion, label([golicense]), gofiles)

        packages = {}
        for npm_root in args.npm_root:
            for key, folder, pkg, files in npm_packages(npm_root.resolve(), bundled.get(npm_root.resolve())):
                spec = f'{pkg["name"]}@{pkg["version"]}'
                if spec in npm_pins:
                    if files:
                        fail(f'--npm-license {spec}: {npm_root}/{key} already holds a license file')
                    pin = npm_pins[spec]
                    if not pin.is_absolute():
                        pin = folder / pin
                        if not pin.is_file() or pin.is_symlink():
                            fail(f'--npm-license {spec}: {npm_root}/{key} holds no file {pin.name}')
                    files = [pin]
                if not files:
                    fail(f'{npm_root}: {key} {pkg["version"]} has no license file; pin one with --npm-license')
                # The same package at one version, in two roots or two folders, is listed once.
                packages.setdefault(spec, (pkg, files))
        for spec in sorted(set(npm_pins) - set(packages)):
            fail(f'--npm-license {spec}: no such package')
        versions = {}
        for pkg, _ in packages.values():
            versions.setdefault(pkg['name'], set()).add(pkg['version'])
        for spec, (pkg, files) in sorted(packages.items()):
            name = pkg['name']
            comp = component_id('npm-', name if len(versions[name]) == 1 else f'{name}-{pkg["version"]}')
            lic = pkg['license'] if isinstance(pkg.get('license'), str) else label(files)
            add(comp, name, pkg['version'], lic, [copy(comp, f) for f in files])

        for comp, name, version, lic, file in assets:
            add(comp, name, version, lic, [copy(comp, file)])

        py = res / 'detector' / 'python' / 'lib'
        add('cpython', 'CPython (python-build-standalone)', args.python_version, 'PSF-2.0',
            [in_place(one(py.glob('python3.*/LICENSE.txt'), 'CPython LICENSE.txt'))] +
            sorted(copy('cpython', f) for f in args.cpython_notice))
        for lib, (version, file) in sorted(pylibs.items()):
            name, lic = PYTHON_LIBRARIES[lib]
            add(f'cpython-{lib}', f'{name}, linked into the bundled Python', version, lic, [copy(f'cpython-{lib}', file)])
        site = one(py.glob('python3.*/site-packages'), 'site-packages folder')
        seen = set()
        for info in sorted(site.glob('*.dist-info')):
            meta = email.parser.Parser().parsestr((info / 'METADATA').read_text(encoding='utf-8'))
            name, version = meta['Name'], meta['Version']
            if not name or not version:
                fail(f'{info.name} has no Name or Version')
            key = normalize(name)
            seen.add(key)
            for p in sorted(info.rglob('*')):
                if p.is_file() and CONTRIBUTOR_LIST.fullmatch(p.name):
                    fail(f'{p.relative_to(site)} is a contributor list, which the detector build strips')
            files = sorted(in_place(p) for p in (info / 'licenses').rglob('*') if p.is_file()) \
                if (info / 'licenses').is_dir() else []
            files += sorted(in_place(p) for p in info.iterdir() if p.is_file() and ROOT_NOTICE.match(p.name))
            refs = {}
            for f in files:
                for line in (res / f).read_text(errors='replace').splitlines():
                    m = CONTRIBUTOR_REF.search(line)
                    if m:
                        refs.setdefault(m.group(1), []).append(line.strip())
            if len(refs) > 1:
                fail(f'{name} {version}: its license names more than one contributor list')
            for ref, lines in refs.items():
                note = stage / f'python-{key}' / 'contributors.txt'
                note.parent.mkdir(parents=True, exist_ok=True)
                note.write_text(CONTRIBUTOR_NOTE.format(name=name, version=version, file=ref, lines='\n'.join(lines)))
                files.append(f'licenses/python-{key}/contributors.txt')
            if files and key in extra:
                fail(f'--package-license {key}: the package already holds a license file')
            if not files and key in extra:
                files = [copy(f'python-{key}', extra[key])]
            if not files:
                fail(f'the Python package {name} {version} holds no license file; pin one with --package-license')
            add(f'python-{key}', name, version, package_license(meta), files)
        for key in sorted(set(extra) - seen):
            fail(f'--package-license {key}: no such package')

        model = res / 'detector' / 'model'
        manifest = json.loads((res / 'detector' / 'model-manifest.json').read_text())
        head = ' '.join((model / 'LICENSE').read_text(errors='replace').split()[:4])
        add('model', manifest['model'], manifest['revision'],
            'Apache-2.0' if head == 'Apache License Version 2.0,' else 'See the license files',
            [in_place(model / 'LICENSE'), in_place(model / 'NOTICE')])

        ids = [e['id'] for e in entries]
        if len(ids) != len(set(ids)):
            fail('two components have the same id')
        (stage / 'index.json').write_text(json.dumps(sorted(entries, key=lambda e: e['id']), indent=1) + '\n')
        stage.rename(out)
    finally:
        if stage.exists():
            shutil.rmtree(stage)
    print(f'collect-licenses: {len(entries)} components in {out}')


if __name__ == '__main__':
    main()
