"""Offline CLI contracts; run with python -B -m unittest discover -s scripts -v."""
# fork-requirement: QWEN-18

import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import runpy
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

SCRIPTS = Path(__file__).resolve().parent
SDK_MODULE = 'github.com/router-for-me/CLIProxyAPI/v8'
RECEIPT = 'CPA_QWEN_SOURCE.json'


def file_hash(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def run_cli(script, *args):
    out, err = io.StringIO(), io.StringIO()
    with patch.object(sys, 'argv', [str(script), *map(str, args)]), contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
        try:
            runpy.run_path(str(script), run_name='__main__')
        except SystemExit as exit:
            return exit.code, out.getvalue(), err.getvalue()
    raise AssertionError(f'{script.name} did not exit through its CLI')


def git(root, *args):
    return subprocess.check_output(['git', '-C', str(root), *args], stdin=subprocess.DEVNULL,
                                   creationflags=getattr(subprocess, 'CREATE_NO_WINDOW', 0)).decode().strip()


def commit_fixture(root):
    git(root, 'init', '--quiet')
    git(root, 'add', '--all')
    git(root, '-c', 'user.name=Qwen fixture', '-c', 'user.email=qwen@example.invalid',
        '-c', 'core.hooksPath=nonexistent-fixture-hooks', '-c', 'commit.gpgSign=false', 'commit', '-qm', 'fixture')


class ToolchainTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix='qwen-toolchain-')
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.source = self.root / 'qwen source'
        self.core = self.root / 'core sdk'
        (self.source / 'scripts').mkdir(parents=True)
        (self.core / 'sdk/pluginapi').mkdir(parents=True)
        (self.core / 'sdk/pluginapi/fixture.go').write_bytes(b'package pluginapi\n')
        (self.core / 'go.mod').write_bytes(f'module {SDK_MODULE}\n'.encode())
        self.mod = b'module cpa-credential-qwen\n'
        self.sum = b'fixture go.sum\n'
        (self.source / 'go.mod').write_bytes(self.mod)
        (self.source / 'go.sum').write_bytes(self.sum)

    def source_script(self, name):
        return Path(shutil.copyfile(SCRIPTS / name, self.source / 'scripts' / name))

    def module_bytes(self):
        return tuple((root / name).read_bytes() for root, name in
                     [(self.source, 'go.mod'), (self.source, 'go.sum'), (self.core, 'go.mod')])

    def test_check_go_modes_use_private_modfiles_and_propagate_exit(self):
        script = self.source_script('check-go.py')
        original = self.module_bytes()
        for mode, flags, wanted_exit in [('test', ['-run', '^TestFixture$', '-count=1'], 0), ('vet', [], 37)]:
            with self.subTest(mode=mode):
                modfiles = []

                def observed_go(command, *, cwd, env, check=False):
                    self.assertEqual(cwd, self.source)
                    self.assertEqual((env['GOWORK'], env['GOTOOLCHAIN']), ('off', 'local'))
                    self.assertEqual(command[0], 'go')
                    if not modfiles:
                        self.assertEqual(command[1:3], ['mod', 'edit'])
                        mod = Path(command[3].removeprefix('-modfile='))
                        self.assertFalse(mod.is_relative_to(self.source) or mod.is_relative_to(self.core))
                        self.assertEqual(command[4:], [f'-replace={SDK_MODULE}={self.core}'])
                        self.assertEqual(mod.read_bytes(), self.mod)
                        self.assertEqual(mod.with_suffix('.sum').read_bytes(), self.sum)
                        self.assertTrue(check)
                        modfiles.append(mod)
                        mod.write_bytes(b'private edited module\n')
                        mod.with_suffix('.sum').write_bytes(b'private edited checksums\n')
                        return subprocess.CompletedProcess(command, 0)
                    mod, = modfiles
                    self.assertEqual(command[1:], [mode, f'-modfile={mod}', '-mod=mod', *flags, './...'])
                    self.assertEqual(mod.read_bytes(), b'private edited module\n')
                    return subprocess.CompletedProcess(command, wanted_exit)

                with patch('subprocess.run', side_effect=observed_go) as go:
                    code, out, err = run_cli(script, '--core-source', self.core, '--mode', mode, '--', *flags)
                self.assertEqual((code, out, err), (wanted_exit, '', ''))
                self.assertEqual(go.call_count, 2)
                mod, = modfiles
                self.assertFalse(mod.exists() or mod.with_suffix('.sum').exists())
                self.assertEqual(self.module_bytes(), original)
        with patch('subprocess.run') as go:
            code, _, err = run_cli(script, '--core-source', self.root / 'invalid sdk')
        self.assertEqual(code, 2)
        self.assertIn('compatible CPA Core plugin SDK', err)
        go.assert_not_called()

    def test_build_artifacts_publish_only_fingerprinted_candidates(self):
        script = self.source_script('build-artifacts.py')
        commit_fixture(self.source)
        commit_fixture(self.core)
        original = self.module_bytes()
        products = {'cpa-credential-qwen.dll': ('.', True), 'aliyun-bss-quota.dll': ('./cmd/aliyun-bss-quota-plugin', True),
                    'bailian-quota.exe': ('./cmd/bailian-quota', False)}

        def check_build_env(env):
            self.assertEqual({key: env[key] for key in ('GOTOOLCHAIN', 'GOWORK', 'GOPROXY', 'GOVCS', 'GOPRIVATE')},
                             {'GOTOOLCHAIN': 'local', 'GOWORK': 'off', 'GOPROXY': 'off', 'GOVCS': '*:off', 'GOPRIVATE': ''})

        def build(output, fail=False):
            mod = output / 'build-inputs/source.mod'
            real_check_output = subprocess.check_output

            def version_or_git(command, **kwargs):
                if command[0] == 'git':
                    return real_check_output(command, **kwargs)
                self.assertEqual(command, ['synthetic-go', 'version'])
                check_build_env(kwargs['env'])
                return 'go version go1.26.10 windows/amd64\n'

            def compiler(command, *, cwd, env, stdout, stderr):
                self.assertEqual((cwd, command[0]), (self.source, 'synthetic-go'))
                check_build_env(env)
                self.assertEqual((env['CGO_ENABLED'], env['GOOS'], env['GOARCH']), ('1', 'windows', 'amd64'))
                step = command[1]
                if step == 'mod':
                    self.assertEqual(command[2:], ['edit', f'-modfile={mod}', f'-replace={SDK_MODULE}={self.core}'])
                    self.assertEqual(mod.read_bytes(), self.mod)
                    self.assertEqual(mod.with_suffix('.sum').read_bytes(), self.sum)
                    mod.write_bytes(b'private build modfile\n')
                elif step == 'env':
                    stdout.write(b'{"GOOS":"windows","GOARCH":"amd64","CGO_ENABLED":"1"}')
                elif step == 'build':
                    artifact = Path(command[-2])
                    package, native = products[artifact.name]
                    self.assertEqual(artifact.parent, output)
                    self.assertEqual(command[2:], [f'-modfile={mod}', '-mod=mod', '-trimpath',
                                                  *(['-buildmode=c-shared'] if native else []), '-o', str(artifact), package])
                    if fail and artifact.name == 'aliyun-bss-quota.dll':
                        stderr.write(b'synthetic compiler failure\n')
                        return subprocess.CompletedProcess(command, 42)
                    artifact.write_bytes(artifact.name.encode())
                else:
                    self.fail(f'unexpected compiler invocation: {command}')
                return subprocess.CompletedProcess(command, 0)

            # Existing CLI --go seam: substitute only the external compiler;
            # preserve real Git, filesystem, argument parsing and publication.
            real_run = subprocess.run
            with patch('subprocess.check_output', side_effect=version_or_git), \
                    patch('subprocess.run', side_effect=lambda command, **kw: real_run(command, **kw) if command[0] == 'git' else compiler(command, **kw)), \
                    patch.dict(os.environ, {'GOOS': 'windows', 'GOARCH': 'amd64', 'GOPRIVATE': 'sentinel.invalid'}):
                return run_cli(script, '--core-source', self.core, '--output', output, '--go', 'synthetic-go')

        good = self.root / 'good candidate'
        code, stdout, stderr = build(good)
        self.assertEqual((code, stderr), (0, ''))
        self.assertEqual(json.loads(stdout)['status'], 'built_not_deployed')
        manifest = json.loads((good / 'manifest.json').read_bytes())
        self.assertEqual(manifest['status'], 'built_not_deployed')
        self.assertEqual(manifest['target'], {'os': 'windows', 'arch': 'amd64'})
        self.assertEqual({entry['path'] for entry in manifest['artifacts']}, set(products))
        for entry in manifest['artifacts']:
            artifact = good / entry['path']
            self.assertEqual((entry['sha256'], entry['bytes']), (file_hash(artifact), len(entry['path'])))
        for key, repo, expected_files in [('source', self.source, {'go.mod', 'go.sum', 'scripts/build-artifacts.py'}),
                                          ('coreSDK', self.core, {'go.mod', 'sdk/pluginapi/fixture.go'})]:
            self.assertEqual(manifest[key]['head'], git(repo, 'rev-parse', 'HEAD'))
            self.assertEqual(manifest[key]['status'], '')
            self.assertEqual(manifest[key]['files'], {name: file_hash(repo / name) for name in expected_files})
        self.assertEqual(manifest['moduleInputs'], {name: file_hash(good / 'build-inputs' / name) for name in ('source.mod', 'source.sum')})
        self.assertEqual([step['exitCode'] for step in manifest['commands']], [0] * 5)
        before = {p.relative_to(good): file_hash(p) for p in good.rglob('*') if p.is_file()}
        code, _, err = build(good, fail=True)
        self.assertEqual(code, 2)
        self.assertIn('refusing to overwrite a candidate', err)
        bad = self.root / 'failed candidate'
        code, _, err = build(bad, fail=True)
        self.assertEqual(code, 1)
        self.assertIn('build step failed: aliyun-quota-compat', err)
        self.assertFalse((bad / 'manifest.json').exists())
        failure = json.loads((bad / 'FAILED.json').read_bytes())
        self.assertEqual(failure['status'], 'failed_not_deployed')
        self.assertEqual(failure['commands'][-1]['exitCode'], 42)
        self.assertEqual((bad / 'logs/aliyun-quota-compat.stderr.log').read_bytes(), b'synthetic compiler failure\n')
        self.assertEqual({p.relative_to(good): file_hash(p) for p in good.rglob('*') if p.is_file()}, before)
        self.assertEqual(self.module_bytes(), original)

    def test_verify_snapshot_rejects_drift_and_never_overwrites_receipts(self):
        commit_fixture(self.source)
        snapshot = self.root / 'manager snapshot'
        snapshot.mkdir()
        for name in ('go.mod', 'go.sum'):
            shutil.copyfile(self.source / name, snapshot / name)
        receipt = snapshot / RECEIPT
        command = (SCRIPTS / 'verify-manager-snapshot.py', '--canonical-source', self.source, '--snapshot', snapshot)
        code, _, _ = run_cli(*command)
        self.assertEqual(code, 2, 'read-only verification must demand a receipt')
        self.assertFalse(receipt.exists())
        for name, fixture, expected in [('different', 'go.sum', b'one different byte\n'),
                                        ('extra', 'unexpected.txt', b'extra\n'), ('missing', 'go.sum', None)]:
            with self.subTest(kind=name):
                path = snapshot / fixture
                if expected is None:
                    path.unlink()
                else:
                    path.write_bytes(expected)
                code, stdout, stderr = run_cli(*command, '--write-receipt')
                self.assertEqual((code, stderr), (1, ''))
                self.assertEqual(json.loads(stdout)[name], [fixture])
                self.assertFalse(receipt.exists())
                if name == 'extra':
                    path.unlink()
                else:
                    shutil.copyfile(self.source / fixture, path)
        nested = snapshot / 'nested'
        nested.mkdir()
        (nested / '.git').mkdir()
        code, _, err = run_cli(*command, '--write-receipt')
        self.assertEqual(code, 2)
        self.assertIn('nested git metadata', err)
        self.assertFalse(receipt.exists())
        (nested / '.git').rmdir()
        target = self.root / 'external directory'
        target.mkdir()  # empty: removing link checks must not merely fail on extra files
        link = nested / 'linked'
        if os.name == 'nt':
            # Junctions need no developer mode/elevation; unlink with rmdir,
            # never recursively remove the reparse point or its target.
            import _winapi
            _winapi.CreateJunction(str(target), str(link))
        else:
            link.symlink_to(target, target_is_directory=True)
        try:
            code, _, err = run_cli(*command, '--write-receipt')
            self.assertEqual(code, 2)
            self.assertIn('linked directory', err)
            self.assertFalse(receipt.exists())
        finally:
            link.rmdir() if os.name == 'nt' else link.unlink()
        code, stdout, err = run_cli(*command, '--write-receipt')
        self.assertEqual((code, err), (0, ''))
        self.assertEqual(json.loads(stdout)['status'], 'verified')
        expected = {'schemaVersion': 1, 'canonical': {'repository': 'williamxhero/CPA-Qwen',
                    'commit': git(self.source, 'rev-parse', 'HEAD'), 'tree': git(self.source, 'rev-parse', 'HEAD^{tree}'),
                    'files': {name: file_hash(self.source / name) for name in ('go.mod', 'go.sum')}}}
        good = receipt.read_bytes()
        self.assertEqual(json.loads(good), expected)
        self.assertEqual(run_cli(*command)[0], 0)
        self.assertEqual(run_cli(*command, '--write-receipt')[0], 2)
        self.assertEqual(receipt.read_bytes(), good)
        expected['canonical']['commit'] = '0' * 40
        stale = json.dumps(expected).encode()
        receipt.write_bytes(stale)
        code, _, err = run_cli(*command)
        self.assertEqual(code, 2)
        self.assertIn('does not match the verified canonical commit and files', err)
        self.assertEqual(run_cli(*command, '--write-receipt')[0], 2)
        self.assertEqual(receipt.read_bytes(), stale)
