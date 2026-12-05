"""Tests for scripts/collect-licenses.py (docs/design/configuration.md, section 11.3).

Run: python3 -I -B -m unittest discover -s scripts -p test_collect_licenses.py
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT = Path(__file__).resolve().parent / 'collect-licenses.py'
REPO = SCRIPT.parent.parent
SITE = 'detector/python/lib/python3.12/site-packages'
# The test module builds offline: its one dependency is a local replace.
GO_ENV = dict(os.environ, GOWORK='off', GOTOOLCHAIN='local', GOPROXY='off', GOFLAGS='-mod=mod')
MIT = 'MIT License\n\nPermission is hereby granted, free of charge, to any person obtaining a copy\n'


def write(path, text):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text)
    return path


class CollectLicensesTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.res = self.root / 'Resources'
        write(self.res / 'detector/python/lib/python3.12/LICENSE.txt', 'PSF LICENSE AGREEMENT\n')
        write(self.res / SITE / 'pkg-1.0.dist-info/METADATA',
              'Metadata-Version: 2.4\nName: Pkg_Name\nVersion: 1.0\nLicense-Expression: MIT\n')
        write(self.res / SITE / 'pkg-1.0.dist-info/licenses/LICENSE', 'MIT License\n')
        write(self.res / SITE / 'pkg-1.0.dist-info/licenses/sub/COPYING', 'Vendored notice\n')
        write(self.res / SITE / 'old-2.0.dist-info/METADATA',
              'Metadata-Version: 2.1\nName: old\nVersion: 2.0\n'
              'Classifier: License :: OSI Approved :: BSD License\n')
        write(self.res / SITE / 'old-2.0.dist-info/LICENSE', 'BSD License\n')
        write(self.res / 'detector/model/LICENSE', '                                 Apache License\n'
              '                           Version 2.0, January 2004\n')
        write(self.res / 'detector/model/NOTICE', 'Modified weights.\n')
        write(self.res / 'detector/model-manifest.json',
              json.dumps({'model': 'org/model-1b', 'revision': 'abc123', 'files': {}}))
        self.tor = self.root / 'tor-docs'
        for name in ('tor.txt', 'libevent.txt', 'openssl.txt'):
            write(self.tor / name, name + ' notice\n')
        self.gpl = write(self.root / 'gpl-3.0.txt', 'GNU GENERAL PUBLIC LICENSE\nVersion 3, 29 June 2007\n')
        self.mit = write(self.root / 'LICENSE-MIT', 'MIT for Foundry\n')
        self.apache = write(self.root / 'LICENSE-APACHE', 'Apache for Foundry\n')
        self.helios = write(self.root / 'helios/LICENSE', 'MIT for Helios\n')
        # The libraries inside libpython3.12.dylib, each with its pinned license file.
        self.pylibs = {lib: write(self.root / 'pylibs' / lib / name, f'{lib} license text\n') for lib, name in (
            ('openssl', 'LICENSE.txt'), ('bzip2', 'LICENSE'), ('expat', 'COPYING'), ('mpdecimal', 'COPYRIGHT.txt'),
            ('liblzma', 'COPYING.0BSD'), ('libffi', 'LICENSE'), ('libuuid', 'uuid.h'))}
        # CPython's own notices for the software it incorporates, and the HACL* license.
        self.cpython_notices = [write(self.root / 'cpython' / 'license.rst', 'Mersenne Twister and cfuhash notices\n'),
                                write(self.root / 'cpython' / 'hacl-star-LICENSE.txt', 'MIT License for HACL*\n')]
        self.pylib_versions = {'openssl': '3.5.9', 'bzip2': '1.0.8', 'expat': '2.11.0', 'mpdecimal': '4.0.0',
                               'liblzma': '5.8.4', 'libffi': '3.8.1', 'libuuid': '1.0.3'}

        # A Go program with one module dependency. csrc holds C sources and a Go file that no build
        # selects, so it is part of the linked package dep. sub is another package, not linked.
        self.go_root = self.root / 'gomod/app'
        write(self.go_root / 'go.mod', 'module example.com/app\n\ngo 1.26\n\nrequire example.com/dep v1.0.0\n\n'
              'replace example.com/dep => ../dep\n')
        write(self.go_root / 'main.go', 'package main\n\nimport "example.com/dep"\n\nfunc main() { dep.F() }\n')
        self.dep = self.root / 'gomod/dep'
        write(self.dep / 'go.mod', 'module example.com/dep\n\ngo 1.26\n')
        write(self.dep / 'dep.go', 'package dep\n\nfunc F() {}\n')
        write(self.dep / 'license.go', 'package dep\n\n// License is no license file.\nconst License = "MIT"\n')
        write(self.dep / 'LICENSE', MIT)
        write(self.dep / 'AUTHORS', 'A. Person\n')
        write(self.dep / 'csrc/COPYING', 'Vendored C notice\n')
        write(self.dep / 'csrc/dummy.go', '//go:build dummy\n\npackage csrc\n')
        write(self.dep / 'sub/sub.go', 'package sub\n')
        write(self.dep / 'sub/LICENSE', 'Not linked\n')
        write(self.dep / 'testdata/LICENSE', 'Test data\n')
        self.go_bin = self.root / 'bin/app'
        r = subprocess.run(['go', 'build', '-trimpath', '-o', str(self.go_bin), '.'], cwd=self.go_root, env=GO_ENV,
                           capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stderr)

        # npm packages: a and @s/c are production dependencies, b is a dev dependency.
        self.npm = self.root / 'web'
        write(self.npm / 'package-lock.json', json.dumps({'name': 'web', 'lockfileVersion': 3, 'packages': {
            '': {'name': 'web', 'dependencies': {'a': '^1.0.0', '@s/c': '^2.0.0'}, 'devDependencies': {'b': '^3.0.0'}},
            'node_modules/a': {'version': '1.0.0', 'license': 'MIT'},
            'node_modules/@s/c': {'version': '2.0.0', 'license': 'BSD-2-Clause'},
            'node_modules/b': {'version': '3.0.0', 'dev': True, 'license': 'MIT'}}}))
        write(self.npm / 'node_modules/a/package.json', json.dumps({'name': 'a', 'version': '1.0.0', 'license': 'MIT'}))
        write(self.npm / 'node_modules/a/LICENSE', 'MIT License for a\n')
        write(self.npm / 'node_modules/a/AUTHORS', 'A. Person\n')
        write(self.npm / 'node_modules/@s/c/package.json',
              json.dumps({'name': '@s/c', 'version': '2.0.0', 'license': 'BSD-2-Clause'}))
        write(self.npm / 'node_modules/@s/c/LICENSE.md', 'BSD for c\n')
        write(self.npm / 'node_modules/b/package.json', json.dumps({'name': 'b', 'version': '3.0.0'}))

    def tearDown(self):
        self.tmp.cleanup()

    def run_collector(self, *extra, go_root=None, binaries=None, npm_roots=None, env=GO_ENV, pylibs=None,
                      cpython_notices=None):
        args = [sys.executable, '-I', '-B', str(SCRIPT), '--resources', str(self.res),
                '--tor-docs', str(self.tor), '--tor-version', '0.4.9.17', '--tor-bundle-version', '16.0.3',
                '--tor-archive-url', 'https://example.org/tor-expert-bundle-16.0.3.tar.gz',
                '--tor-archive-sha256', 'ab' * 32, '--gpl', str(self.gpl),
                '--foundry-version', 'v1.10.0', '--foundry-license', str(self.mit), '--foundry-license', str(self.apache),
                '--helios-version', '0.12.1', '--helios-license', str(self.helios),
                '--python-version', '3.12.16+20261124', '--go-module-root', str(go_root or self.go_root)]
        for b in binaries or [self.go_bin]:
            args += ['--go-binary', str(b)]
        for n in npm_roots or [self.npm]:
            args += ['--npm-root', str(n)]
        for f in self.cpython_notices if cpython_notices is None else cpython_notices:
            args += ['--cpython-notice', str(f)]
        for lib in self.pylibs if pylibs is None else pylibs:
            args += ['--python-library', f'{lib}={self.pylib_versions[lib]}={self.pylibs[lib]}']
        return subprocess.run(args + list(extra), capture_output=True, text=True, env=env)

    def index(self):
        return {e['id']: e for e in json.loads((self.res / 'licenses/index.json').read_text())}

    def test_index_lists_every_component_with_files_in_the_bundle(self):
        r = self.run_collector()
        self.assertEqual(r.returncode, 0, r.stderr)
        idx = self.index()
        self.assertEqual(sorted(idx), ['cpython', 'cpython-bzip2', 'cpython-expat', 'cpython-libffi', 'cpython-liblzma',
                                       'cpython-libuuid', 'cpython-mpdecimal', 'cpython-openssl', 'foundry', 'go',
                                       'go-example.com-dep', 'helios', 'model', 'npm-a', 'npm-s-c', 'python-old',
                                       'python-pkg-name', 'tor'])
        for e in idx.values():
            self.assertEqual(sorted(e), ['files', 'id', 'license', 'name', 'version'])
            self.assertNotIn('/', e['id'])
            self.assertNotIn('..', e['id'])
            self.assertTrue(e['files'], e['id'])
            for f in e['files']:
                self.assertFalse(f.startswith('/') or '..' in f.split('/'), f)
                self.assertTrue((self.res / f).is_file(), f)
        pkg = idx['python-pkg-name']
        self.assertEqual((pkg['name'], pkg['version'], pkg['license']), ('Pkg_Name', '1.0', 'MIT'))
        # A notice that the bundle already holds is listed in place, not copied.
        self.assertEqual(pkg['files'], [SITE + '/pkg-1.0.dist-info/licenses/LICENSE',
                                        SITE + '/pkg-1.0.dist-info/licenses/sub/COPYING'])
        self.assertEqual(idx['python-old']['files'], [SITE + '/old-2.0.dist-info/LICENSE'])
        self.assertEqual(idx['python-old']['license'], 'BSD License')
        self.assertEqual(idx['cpython']['files'], ['detector/python/lib/python3.12/LICENSE.txt',
                                                   'licenses/cpython/hacl-star-LICENSE.txt', 'licenses/cpython/license.rst'])
        self.assertEqual(idx['model']['files'], ['detector/model/LICENSE', 'detector/model/NOTICE'])
        self.assertEqual((idx['model']['name'], idx['model']['version'], idx['model']['license']),
                         ('org/model-1b', 'abc123', 'Apache-2.0'))
        self.assertEqual(idx['foundry']['files'], ['licenses/foundry/LICENSE-APACHE', 'licenses/foundry/LICENSE-MIT'])
        self.assertEqual(idx['helios']['files'], ['licenses/helios/LICENSE'])
        self.assertEqual((self.res / 'licenses/foundry/LICENSE-MIT').read_text(), 'MIT for Foundry\n')

    def test_each_library_inside_libpython_ships_its_license(self):
        r = self.run_collector()
        self.assertEqual(r.returncode, 0, r.stderr)
        idx = self.index()
        want = {'openssl': 'Apache-2.0', 'bzip2': 'bzip2-1.0.6', 'expat': 'MIT', 'mpdecimal': 'BSD-2-Clause',
                'liblzma': '0BSD', 'libffi': 'MIT', 'libuuid': 'BSD-3-Clause'}
        for lib, lic in want.items():
            e = idx['cpython-' + lib]
            self.assertEqual((e['version'], e['license']), (self.pylib_versions[lib], lic), lib)
            self.assertIn('bundled Python', e['name'])
            self.assertEqual(e['files'], [f'licenses/cpython-{lib}/{self.pylibs[lib].name}'])
            self.assertEqual((self.res / e['files'][0]).read_text(), f'{lib} license text\n')

    def test_cpython_ships_the_notices_of_the_software_it_holds(self):
        r = self.run_collector()
        self.assertEqual(r.returncode, 0, r.stderr)
        files = self.index()['cpython']['files']
        self.assertIn('licenses/cpython/license.rst', files)
        self.assertIn('licenses/cpython/hacl-star-LICENSE.txt', files)
        self.assertEqual((self.res / 'licenses/cpython/license.rst').read_text(), 'Mersenne Twister and cfuhash notices\n')
        self.assertEqual((self.res / 'licenses/cpython/hacl-star-LICENSE.txt').read_text(), 'MIT License for HACL*\n')
        for name, notices in (('none', []), ('missing file', [self.root / 'missing.rst'])):
            with self.subTest(name):
                shutil.rmtree(self.res / 'licenses', ignore_errors=True)
                r = self.run_collector(cpython_notices=notices)
                self.assertNotEqual(r.returncode, 0)
                self.assertFalse((self.res / 'licenses').exists())

    def test_a_missing_or_unknown_python_library_fails_the_run(self):
        for name, libs, extra in (
                ('missing', [lib for lib in self.pylibs if lib != 'expat'], ()),
                ('unknown', list(self.pylibs), ('--python-library', f'zstd=1.6.0={self.pylibs["libffi"]}')),
                ('twice', list(self.pylibs) + ['openssl'], ()),
                ('no file', list(self.pylibs), ('--python-library', f'openssl=3.5.9={self.root / "missing"}'))):
            with self.subTest(name):
                shutil.rmtree(self.res / 'licenses', ignore_errors=True)
                r = self.run_collector(*extra, pylibs=libs)
                self.assertNotEqual(r.returncode, 0)
                self.assertFalse((self.res / 'licenses').exists())

    def test_tor_ships_its_notices_the_gpl_text_and_where_its_source_is(self):
        r = self.run_collector()
        self.assertEqual(r.returncode, 0, r.stderr)
        tor = self.index()['tor']
        self.assertEqual(tor['files'], ['licenses/tor/tor.txt', 'licenses/tor/libevent.txt', 'licenses/tor/openssl.txt',
                                        'licenses/tor/gpl-3.0.txt', 'licenses/tor/source-directions.txt'])
        self.assertIn('GPL-3.0', tor['license'])
        self.assertEqual((self.res / 'licenses/tor/gpl-3.0.txt').read_text(), self.gpl.read_text())
        directions = (self.res / 'licenses/tor/source-directions.txt').read_text()
        for want in ('0.4.9.17', '16.0.3', 'https://example.org/tor-expert-bundle-16.0.3.tar.gz', 'ab' * 32, 'gpl-3.0.txt',
                     'https://archive.torproject.org/tor-package-archive/tor-0.4.9.17.tar.gz',
                     'https://gitlab.torproject.org/tpo/applications/tor-browser-build/-/tags?search=tbb-16.0.3'):
            self.assertIn(want, directions)
        self.assertNotIn('offer', directions.lower())

    def test_a_package_without_a_license_file_fails_the_run(self):
        write(self.res / SITE / 'bare-3.0.dist-info/METADATA', 'Metadata-Version: 2.4\nName: bare\nVersion: 3.0\n')
        r = self.run_collector()
        self.assertNotEqual(r.returncode, 0)
        self.assertIn('bare', r.stderr)
        self.assertFalse((self.res / 'licenses').exists(), 'a failed run left a licenses folder')

    def test_asset_license_lists_a_bundled_file_with_its_license_text(self):
        ofl = write(self.root / 'font/OFL.txt', 'SIL OPEN FONT LICENSE Version 1.1\n')
        r = self.run_collector('--asset-license', f'font-archivo=Archivo=variable=OFL-1.1={ofl}')
        self.assertEqual(r.returncode, 0, r.stderr)
        font = self.index()['font-archivo']
        self.assertEqual((font['name'], font['version'], font['license']), ('Archivo', 'variable', 'OFL-1.1'))
        self.assertEqual(font['files'], ['licenses/font-archivo/OFL.txt'])
        self.assertEqual((self.res / 'licenses/font-archivo/OFL.txt').read_text(), 'SIL OPEN FONT LICENSE Version 1.1\n')

    def test_asset_license_without_a_license_file_fails(self):
        r = self.run_collector('--asset-license', f'font-archivo=Archivo=variable=OFL-1.1={self.root}/missing.txt')
        self.assertNotEqual(r.returncode, 0)
        self.assertIn('--asset-license', r.stderr)
        self.assertFalse((self.res / 'licenses').exists(), 'a failed run left a licenses folder')

    def test_package_license_gives_a_package_its_pinned_file(self):
        write(self.res / SITE / 'bare-3.0.dist-info/METADATA',
              'Metadata-Version: 2.4\nName: bare\nVersion: 3.0\nClassifier: License :: OSI Approved :: Apache Software License\n')
        pinned = write(self.root / 'pinned/LICENSE', 'Apache License for bare\n')
        r = self.run_collector('--package-license', f'bare={pinned}')
        self.assertEqual(r.returncode, 0, r.stderr)
        bare = self.index()['python-bare']
        self.assertEqual(bare['files'], ['licenses/python-bare/LICENSE'])
        self.assertEqual(bare['license'], 'Apache Software License')
        self.assertEqual((self.res / 'licenses/python-bare/LICENSE').read_text(), 'Apache License for bare\n')

    def test_a_package_license_for_a_package_that_has_one_fails(self):
        pinned = write(self.root / 'pinned/LICENSE', 'extra\n')
        r = self.run_collector('--package-license', f'pkg-name={pinned}')
        self.assertNotEqual(r.returncode, 0)
        self.assertIn('pkg-name', r.stderr)

    def test_a_contributor_list_in_a_dist_info_fails_the_run(self):
        # The detector build strips contributor lists, so one that reaches the notices is a build fault.
        for rel in ('pkg-1.0.dist-info/licenses/AUTHORS', 'old-2.0.dist-info/CONTRIBUTORS.txt'):
            with self.subTest(rel=rel):
                path = write(self.res / SITE / rel, 'A. Person\n')
                r = self.run_collector()
                path.unlink()
                left = (self.res / 'licenses').exists()
                shutil.rmtree(self.res / 'licenses', ignore_errors=True)
                self.assertNotEqual(r.returncode, 0)
                self.assertIn('contributor list', r.stderr)
                self.assertFalse(left, 'a failed run left a licenses folder')

    def test_a_license_that_names_its_contributor_list_gets_a_note(self):
        write(self.res / SITE / 'hl-2.0.dist-info/METADATA',
              'Metadata-Version: 2.4\nName: hl\nVersion: 2.0\nLicense-Expression: BSD-2-Clause\n')
        write(self.res / SITE / 'hl-2.0.dist-info/licenses/LICENSE',
              'Copyright (c) 2006-2022 by the respective authors (see AUTHORS file).\nAll rights reserved.\n\n'
              'IN NO EVENT SHALL THE AUTHORS BE LIABLE\n')
        r = self.run_collector()
        self.assertEqual(r.returncode, 0, r.stderr)
        idx = self.index()
        self.assertEqual(idx['python-hl']['files'], [SITE + '/hl-2.0.dist-info/licenses/LICENSE',
                                                     'licenses/python-hl/contributors.txt'])
        note = (self.res / 'licenses/python-hl/contributors.txt').read_text()
        self.assertIn('Copyright (c) 2006-2022 by the respective authors (see AUTHORS file).', note)
        self.assertIn('hl 2.0', note)
        self.assertNotIn('LIABLE', note)
        # A license that names its authors only in the disclaimer gets no note.
        self.assertEqual(idx['python-pkg-name']['files'], [SITE + '/pkg-1.0.dist-info/licenses/LICENSE',
                                                           SITE + '/pkg-1.0.dist-info/licenses/sub/COPYING'])

    def test_each_linked_go_module_ships_its_license_files(self):
        r = self.run_collector()
        self.assertEqual(r.returncode, 0, r.stderr)
        idx = self.index()
        dep = idx['go-example.com-dep']
        self.assertEqual((dep['name'], dep['version'], dep['license']), ('example.com/dep', 'v1.0.0', 'MIT'))
        # The module's own license and the notice beside the C files of its linked package. Not the
        # contributor list, the license of a package that is not linked, or test data.
        self.assertEqual(dep['files'], ['licenses/go-example.com-dep/LICENSE', 'licenses/go-example.com-dep/csrc/COPYING'])
        self.assertEqual((self.res / 'licenses/go-example.com-dep/LICENSE').read_text(), MIT)
        self.assertEqual((self.res / 'licenses/go-example.com-dep/csrc/COPYING').read_text(), 'Vendored C notice\n')
        version = subprocess.run(['go', 'env', 'GOVERSION'], capture_output=True, text=True, env=GO_ENV).stdout.strip()
        go = idx['go']
        self.assertEqual((go['version'], go['license']), (version, 'BSD-3-Clause'))
        self.assertEqual(go['files'][0], 'licenses/go/LICENSE')
        self.assertIn('The Go Authors', (self.res / 'licenses/go/LICENSE').read_text())

    def test_an_lgpl_module_ships_both_license_texts(self):
        (self.dep / 'LICENSE').unlink()
        write(self.dep / 'COPYING.LESSER', '                   GNU LESSER GENERAL PUBLIC LICENSE\n'
              '                       Version 3, 29 June 2007\n')
        write(self.dep / 'COPYING', '                    GNU GENERAL PUBLIC LICENSE\n                       Version 3, 29 June 2007\n')
        r = self.run_collector()
        self.assertEqual(r.returncode, 0, r.stderr)
        dep = self.index()['go-example.com-dep']
        self.assertEqual(dep['license'], 'LGPL-3.0')
        self.assertEqual(dep['files'], ['licenses/go-example.com-dep/COPYING', 'licenses/go-example.com-dep/COPYING.LESSER',
                                        'licenses/go-example.com-dep/csrc/COPYING'])

    def test_a_go_module_without_a_license_file_fails_the_run(self):
        (self.dep / 'LICENSE').unlink()
        (self.dep / 'csrc/COPYING').unlink()
        r = self.run_collector()
        self.assertNotEqual(r.returncode, 0)
        self.assertIn('example.com/dep', r.stderr)
        self.assertFalse((self.res / 'licenses').exists(), 'a failed run left a licenses folder')

    def test_a_program_whose_modules_go_list_does_not_name_fails_the_run(self):
        # The program links example.com/dep, and the source now names no module.
        write(self.go_root / 'main.go', 'package main\n\nfunc main() {}\n')
        r = self.run_collector()
        self.assertNotEqual(r.returncode, 0)
        self.assertIn('example.com/dep', r.stderr)
        self.assertFalse((self.res / 'licenses').exists(), 'a failed run left a licenses folder')

    def test_each_production_npm_package_ships_its_license_files(self):
        r = self.run_collector()
        self.assertEqual(r.returncode, 0, r.stderr)
        idx = self.index()
        self.assertEqual((idx['npm-a']['name'], idx['npm-a']['version'], idx['npm-a']['license'], idx['npm-a']['files']),
                         ('a', '1.0.0', 'MIT', ['licenses/npm-a/LICENSE']))
        self.assertEqual((idx['npm-s-c']['name'], idx['npm-s-c']['license'], idx['npm-s-c']['files']),
                         ('@s/c', 'BSD-2-Clause', ['licenses/npm-s-c/LICENSE.md']))
        self.assertNotIn('b', [e['name'] for e in idx.values()])

    def test_an_npm_package_without_a_license_file_fails_the_run(self):
        (self.npm / 'node_modules/a/LICENSE').unlink()
        r = self.run_collector()
        self.assertNotEqual(r.returncode, 0)
        self.assertIn('node_modules/a', r.stderr)

    def test_npm_license_gives_a_package_its_pinned_file(self):
        (self.npm / 'node_modules/a/LICENSE').unlink()
        pinned = write(self.root / 'pinned/LICENSE', 'MIT License for a, at its release tag\n')
        r = self.run_collector('--npm-license', f'a@1.0.0={pinned}')
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.index()['npm-a']['files'], ['licenses/npm-a/LICENSE'])
        self.assertEqual((self.res / 'licenses/npm-a/LICENSE').read_text(), 'MIT License for a, at its release tag\n')

    def test_npm_license_can_name_a_readme_in_the_package(self):
        (self.npm / 'node_modules/a/LICENSE').unlink()
        write(self.npm / 'node_modules/a/README.md', '# a\n\n## License\n\nPermission is hereby granted...\n')
        r = self.run_collector('--npm-license', 'a@1.0.0=README.md')
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(self.index()['npm-a']['files'], ['licenses/npm-a/README.md'])

    def test_npm_license_refusals(self):
        pinned = write(self.root / 'pinned/LICENSE', 'extra\n')
        for args, want in (
            (['--npm-license', f'a@1.0.0={pinned}'], 'already holds a license file'),
            (['--npm-license', f'zz@1.0.0={pinned}'], 'zz@1.0.0: no such package'),
            (['--npm-license', f'a={pinned}'], 'NAME@VERSION=FILE'),
            (['--npm-license', 'a@1.0.0=../LICENSE'], 'file name in the package folder'),
        ):
            with self.subTest(args=args):
                r = self.run_collector(*args)
                self.assertNotEqual(r.returncode, 0)
                self.assertIn(want, r.stderr)
                self.assertFalse((self.res / 'licenses').exists(), 'a failed run left a licenses folder')

    def test_an_npm_package_at_two_versions_gets_two_entries_and_a_repeat_is_listed_once(self):
        lock = json.loads((self.npm / 'package-lock.json').read_text())
        lock['packages']['node_modules/@s/c/node_modules/a'] = {'version': '0.9.0', 'license': 'MIT'}
        lock['packages']['node_modules/d/node_modules/a'] = {'version': '1.0.0', 'license': 'MIT'}
        write(self.npm / 'package-lock.json', json.dumps(lock))
        write(self.npm / 'node_modules/@s/c/node_modules/a/package.json', json.dumps({'name': 'a', 'version': '0.9.0', 'license': 'MIT'}))
        write(self.npm / 'node_modules/@s/c/node_modules/a/LICENSE', 'MIT License for old a\n')
        write(self.npm / 'node_modules/d/node_modules/a/package.json', json.dumps({'name': 'a', 'version': '1.0.0', 'license': 'MIT'}))
        write(self.npm / 'node_modules/d/node_modules/a/LICENSE', 'MIT License for a\n')
        r = self.run_collector()
        self.assertEqual(r.returncode, 0, r.stderr)
        idx = self.index()
        self.assertEqual(sorted(i for i in idx if i.startswith('npm-a')), ['npm-a-0.9.0', 'npm-a-1.0.0'])
        self.assertEqual((self.res / 'licenses/npm-a-0.9.0/LICENSE').read_text(), 'MIT License for old a\n')

    def test_npm_bundled_ships_only_the_listed_packages(self):
        listed = write(self.root / 'bundled.txt', '# generated\nnode_modules/@s/c\n')
        (self.npm / 'node_modules/a/LICENSE').unlink()
        r = self.run_collector('--npm-bundled', f'{self.npm}={listed}')
        self.assertEqual(r.returncode, 0, r.stderr)
        names = [e['name'] for e in self.index().values()]
        self.assertIn('@s/c', names)
        self.assertNotIn('a', names)

    def test_npm_bundled_refuses_a_package_outside_the_lock_or_a_dev_package(self):
        for line in ('node_modules/zz', 'node_modules/b'):
            with self.subTest(line=line):
                listed = write(self.root / 'bundled.txt', line + '\n')
                r = self.run_collector('--npm-bundled', f'{self.npm}={listed}')
                self.assertNotEqual(r.returncode, 0)
                self.assertIn(line, r.stderr)

    def test_an_npm_package_that_differs_from_the_lock_fails_the_run(self):
        write(self.npm / 'node_modules/a/package.json', json.dumps({'name': 'a', 'version': '1.0.1', 'license': 'MIT'}))
        r = self.run_collector()
        self.assertNotEqual(r.returncode, 0)
        self.assertIn('node_modules/a', r.stderr)

    @unittest.skipUnless(sys.platform == 'darwin', 'cmd/desktop builds only on macOS')
    def test_the_notices_cover_every_module_linked_into_the_apps(self):
        """Builds cmd/desktop and cmd/helperhost as scripts/build-macos-app.sh does, and checks that
        the notices list every module that the build info of either program names."""
        bins = []
        env = dict(os.environ, CGO_ENABLED='1', GOOS='darwin', GOARCH='arm64')
        for name in ('desktop', 'helperhost'):
            out = self.root / 'bin' / name
            r = subprocess.run(['go', 'build', '-tags', 'purego', '-trimpath', '-buildvcs=false', '-ldflags=-s -w',
                                '-o', str(out), f'./cmd/{name}'], cwd=REPO, env=env, capture_output=True, text=True)
            self.assertEqual(r.returncode, 0, r.stderr)
            bins.append(out)
        # The wallet bridge's notices need the pinned files of the build cache; the build covers them.
        r = self.run_collector(go_root=REPO, binaries=bins, npm_roots=[REPO / 'frontend'], env=os.environ)
        self.assertEqual(r.returncode, 0, r.stderr)
        by_name = {e['name']: e for e in self.index().values()}
        linked = {}
        for b in bins:
            info = subprocess.run(['go', 'version', '-m', str(b)], capture_output=True, text=True, check=True).stdout
            for line in info.splitlines():
                f = line.split('\t')
                if len(f) > 3 and f[1] == 'dep':
                    linked[f[2]] = f[3]
        self.assertIn('github.com/ethereum/go-ethereum', linked)
        for path, version in sorted(linked.items()):
            e = by_name.get(path)
            self.assertIsNotNone(e, f'no notice for the linked module {path}')
            self.assertEqual(e['version'], version, path)
            self.assertTrue(e['id'].startswith('go-'), path)
            for f in e['files']:
                self.assertGreater((self.res / f).stat().st_size, 0, f)
                self.assertNotRegex(f.rsplit('/', 1)[-1], r'(?i)^(AUTHORS|CONTRIBUTORS)', f)
        geth = by_name['github.com/ethereum/go-ethereum']
        self.assertEqual(geth['license'], 'LGPL-3.0')
        for want in ('COPYING', 'COPYING.LESSER', 'crypto/secp256k1/libsecp256k1/COPYING'):
            self.assertIn(f'licenses/{geth["id"]}/{want}', geth['files'])
        self.assertIn('Go (standard library and runtime)', by_name)
        lock = json.loads((REPO / 'frontend/package-lock.json').read_text())
        for key, meta in lock['packages'].items():
            if key and not meta.get('dev'):
                name = key.rsplit('node_modules/', 1)[1]
                self.assertIn(name, by_name, f'no notice for the npm package {key}')
                self.assertEqual(by_name[name]['version'], meta['version'], key)

    def test_an_existing_licenses_folder_is_refused(self):
        write(self.res / 'licenses/keep', 'x')
        r = self.run_collector()
        self.assertNotEqual(r.returncode, 0)
        self.assertEqual((self.res / 'licenses/keep').read_text(), 'x')


if __name__ == '__main__':
    unittest.main()
