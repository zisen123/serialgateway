#!/usr/bin/env python3
"""离线契约测试：mock Go/runner/SCP，不执行 SSH 或 PowerShell。
运行：python3 -I /absolute/path/test-office-hotload.py
"""
import json
import os
from pathlib import Path
import subprocess
import sys
import shlex
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
MOCK = r'''
import json, os, pathlib, shutil, sys
kind = pathlib.Path(sys.argv[0]).name
args = sys.argv[1:]
mode = os.environ.get('MOCK_MODE', 'ok')
root = pathlib.Path(os.environ['MOCK_REMOTE'])
with open(os.environ['MOCK_CALLS'], 'a') as f:
    f.write(json.dumps([kind, args])+'\n')
if kind == 'go':
    print('mock build stdout'); print('mock build stderr', file=sys.stderr)
    if mode == 'buildfail': sys.exit(23)
    pathlib.Path(args[args.index('-o')+1]).write_bytes(b'MZ-mock-Windows-executable')
    sys.exit(0)
if kind == 'scp':
    downloading = '-r' in args
    print('mock scp log', file=sys.stderr)
    if mode == ('downloadfail' if downloading else 'uploadfail'): sys.exit(17)
    if downloading:
        if (root/'evidence').exists():
            shutil.copytree(root/'evidence', pathlib.Path(args[-1])/'evidence')
    else:
        for item in args[3:-1]: shutil.copy(item, root/pathlib.Path(item).name)
    sys.exit(0)
if kind == 'runner':
    assert args[:2] == ['--ssh', os.environ.get('MOCK_ALIAS', 'office-pc')]
    result = pathlib.Path(args[args.index('--result')+1])
    if '-c' in args:
        print("HOTLOAD_DIR=C:/Users/Mock User's $/AppData/Local/Temp/serialgateway-hotload.ABC123")
        result.write_text('0\n')
        if mode == 'setupfail': sys.exit(255)
        sys.exit(0)
    assert '--ps5' in args
    ps = args[args.index('--result')+2:]
    assert len(ps) == 4 and ps[0].endswith('.ps1') and ps[1].endswith('.ABC123')
    assert len(ps[3]) == 64
    evidence = root/'evidence'; evidence.mkdir()
    (evidence/'tests.stdout.log').write_text('PASS\n')
    (evidence/'tests.stderr.log').write_text('mock native stderr preserved\n')
    summary = dict(success=True, hashes_verified=True, fixture_coverage_verified=True,
                   smoke_verified=True, original_processes_preserved=True,
                   original_listeners_preserved=True, test_processes_stopped=True,
                   exit_code='0', fixture_exit_code='0', count=int(ps[2]))
    if mode == 'failed': summary['success'] = False
    if mode == 'emptycode': summary['fixture_exit_code'] = None
    if mode == 'wrongcount': summary['count'] += 1
    if mode == 'missingguard': del summary['test_processes_stopped']
    if os.environ.get('MOCK_DISCOVERY') == '1':
        summary.update(discovery=True, discovery_fixture_verified=True, discovery_cli_verified=True,
                       discovery_suppression_verified=True, discovery_restore_verified=True)
        if mode == 'nodiscoverycli': summary['discovery_cli_verified'] = False
        if mode == 'nodiscoverykey': del summary['discovery_restore_verified']
    if mode == 'unexpecteddiscovery': summary['discovery'] = True
    if mode == 'nativefail':
        summary['success'] = False; summary['fixture_exit_code'] = '-1073741819'
    if mode != 'passonly':
        (evidence/'summary.json').write_text('{' if mode == 'badjson' else json.dumps(summary), encoding='utf-8-sig')
    if mode != 'missingfull': result.write_text('-1073741819\n' if mode == 'nativefail' else '0\n')
    print('mock test output PASS'); print('mock runner stderr', file=sys.stderr)
    sys.exit(125 if mode == 'nativefail' else 255 if mode == 'runtransport' else 0)
raise SystemExit('SSH must never be called in these tests')
'''


class OfflineContract(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix="hotload-mock ' $ ")
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.repo = self.root/'repo space'
        self.repo.mkdir(); (self.repo/'go.mod').write_text('module mock\n')
        for rel, body in (('internal/core/d_test.go', 'func TestDiscoveryB(t *testing.T) {}\nfunc TestDiscoveryA(t *testing.T) {}\nfunc TestOther(t *testing.T) {}\n'),
                          ('internal/log/l_test.go', 'func TestCompactHandlerB(t *testing.T) {}\nfunc TestCompactHandlerA(t *testing.T) {}\nfunc TestLogOther(t *testing.T) {}\n'),
                          ('internal/config/d_test.go', 'func TestSerialDiscoveryDefaults(t *testing.T) {}\n'),
                          ('cmd/serial-gateway/a_test.go', 'func TestApplicationReady(t *testing.T) {}\nfunc TestWindowsServiceStop(t *testing.T) {}\nfunc TestWindowsPlatformX(t *testing.T) {}\n')):
            path = self.repo/rel; path.parent.mkdir(parents=True); path.write_text('package x\n'+body)
        self.bin = self.root/'bin'; self.bin.mkdir()
        self.remote = self.root/'remote'; self.remote.mkdir()
        self.calls = self.root/'calls.jsonl'
        for name in ('go', 'runner', 'scp', 'ssh'):
            payload = self.bin/(name+'.py')
            payload.write_text(MOCK.replace("pathlib.Path(sys.argv[0]).name", repr(name)))
            path = self.bin/name
            path.write_text('#!/usr/bin/env bash\nexec '+shlex.quote(sys.executable)+' -I '+shlex.quote(str(payload))+' "$@"\n')
            path.chmod(0o755)
        self.output = self.root/"evidence ' $ new"
        self.env = dict(os.environ, PATH=str(self.bin)+os.pathsep+os.environ['PATH'],
                        MOCK_REMOTE=str(self.remote), MOCK_CALLS=str(self.calls))

    def run_script(self, *extra, mode='ok', output=None):
        self.env['MOCK_MODE'] = mode
        return subprocess.run(['bash', str(HERE/'office-hotload-test.sh'),
                               '--repo', str(self.repo), '--go', str(self.bin/'go'),
                               '--runner', str(self.bin/'runner'), '--output', str(output or self.output),
                               *extra], env=self.env, capture_output=True, text=True)

    def call_list(self):
        return [json.loads(line) for line in self.calls.read_text().splitlines()] if self.calls.exists() else []

    def test_plan_only_no_commands_and_refuses_repeat(self):
        result = self.run_script('--plan-only')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.call_list(), [])
        self.assertTrue((self.output/'bundle/office-hotload-test.ps1').read_bytes().startswith(b'\xef\xbb\xbf'))
        template = (self.output/'bundle/isolated.template.yaml').read_text()
        self.assertIn('ports: []', template)
        self.assertNotIn('private_key', template)
        self.assertIn('outcome=planned', (self.output/'result.txt').read_text())
        sentinel = self.output/'sentinel'; sentinel.write_text('preserve')
        self.assertEqual(self.run_script('--plan-only').returncode, 2)
        self.assertEqual(sentinel.read_text(), 'preserve')

    def test_parameter_validation_no_side_effects(self):
        for args in (('--count','0'),('--count','101'),('--count','-1'),('--count','1.0'),
                     ('--count','01'),('--count','999999999999999999'),('--count',''),
                     ('--ssh','-evil'),('--ssh','bad alias'),('--ssh','a;touch'),
                     ('--unknown',),('--count',)):
            with self.subTest(args=args):
                self.assertEqual(self.run_script(*args).returncode, 2)
                self.assertFalse(self.output.exists())
        self.assertEqual(self.call_list(), [])

    def test_refuses_existing_directory_file_and_symlink(self):
        for kind in ('directory','file','symlink'):
            output = self.root/kind
            if kind == 'directory': output.mkdir()
            elif kind == 'file': output.write_text('keep')
            else: output.symlink_to(self.remote, target_is_directory=True)
            with self.subTest(kind=kind):
                self.assertEqual(self.run_script('--plan-only',output=output).returncode, 2)
        self.assertEqual(self.call_list(), [])

    def test_count_boundaries_alias_and_paths(self):
        for count in ('1','100'):
            self.env['MOCK_ALIAS'] = 'office-pc-explicit'
            output = self.root/('output '+count)
            remote = self.root/('remote-count-'+count); remote.mkdir()
            self.env['MOCK_REMOTE'] = str(remote)
            result = self.run_script('--count',count,'--ssh','office-pc-explicit',output=output)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertIn('outcome=passed', (output/'result.txt').read_text())
            self.assertTrue((output/'download/evidence/tests.stderr.log').exists())
            self.assertIn("User's $", (output/'result.txt').read_text())
        calls = self.call_list()
        self.assertFalse(any(kind == 'ssh' for kind, _ in calls))
        self.assertEqual(sum(kind == 'runner' for kind, _ in calls), 4)
        for kind, args in calls:
            if kind == 'runner': self.assertNotIn('-TestDir', args)
            if kind == 'go': self.assertEqual(args[-1] in ('./cmd/serial-gateway/','./internal/http/'), True)

    def test_failures_preserve_logs_and_never_report_success(self):
        cases = {'buildfail':23, 'setupfail':255, 'uploadfail':17, 'downloadfail':17,
                 'nativefail':125, 'runtransport':255, 'failed':1, 'emptycode':1,
                 'wrongcount':1, 'missingguard':1, 'passonly':1, 'badjson':1, 'missingfull':125}
        for mode, expected in cases.items():
            with self.subTest(mode=mode):
                # 每次调用也拥有独立的模拟远端目录。
                remote = self.root/('remote-'+mode); remote.mkdir()
                self.env['MOCK_REMOTE'] = str(remote)
                output = self.root/('output-'+mode)
                before = len(self.call_list())
                result = self.run_script(mode=mode, output=output)
                self.assertEqual(result.returncode, expected, result.stderr)
                self.assertNotIn('outcome=passed', (output/'result.txt').read_text())
                self.assertIn('证据目录:', result.stderr)
                self.assertIn('mock build stderr', (output/'build-gateway.stderr.log').read_text())
                calls = self.call_list()[before:]
                self.assertFalse(any(kind == 'ssh' for kind, _ in calls))
                self.assertLessEqual(sum(kind == 'runner' and '--ps5' in args for kind,args in calls), 1)
                if (remote/'evidence').exists():
                    self.assertEqual((remote/'evidence/tests.stdout.log').read_text(),'PASS\n')
                    self.assertTrue((output/'run.stderr.log').exists())
                    if mode != 'downloadfail':
                        self.assertIn('native stderr', (output/'download/evidence/tests.stderr.log').read_text())
                if mode == 'nativefail':
                    self.assertEqual((output/'run.full.rc').read_text(),'-1073741819\n')
                if mode in ('setupfail','uploadfail','downloadfail'):
                    self.assertIn('outcome=unknown', (output/'result.txt').read_text())

    def test_discovery_plan_adds_scenario_without_changing_default(self):
        default = self.root/'default-plan'
        self.assertEqual(self.run_script('--plan-only', output=default).returncode, 0)
        self.assertFalse((default/'bundle/scenario.json').exists())
        self.assertIn('serial_discovery: {enabled: false}', (default/'bundle/isolated.template.yaml').read_text())
        out = self.root/'discovery-plan'
        self.assertEqual(self.run_script('--discovery', '--plan-only', output=out).returncode, 0)
        self.assertEqual(self.call_list(), [])
        scenario = json.loads((out/'bundle/scenario.json').read_text())
        suites = {item['name']: item for item in scenario['suites']}
        self.assertEqual(suites['core']['expected'], ['TestDiscoveryA', 'TestDiscoveryB'])
        self.assertEqual(suites['config']['run'], '^TestSerialDiscovery')
        self.assertEqual(suites['log']['run'], '^TestCompactHandler')
        self.assertEqual(suites['log']['expected'], ['TestCompactHandlerA', 'TestCompactHandlerB'])
        self.assertEqual([item['name'] for item in scenario['suites']], ['core', 'config', 'log', 'app'])
        self.assertEqual(suites['app']['expected'], ['TestApplicationReady', 'TestWindowsServiceStop'])
        template = (out/'bundle/isolated.discovery.template.yaml').read_text()
        for needle in ('serial_discovery: {enabled: true', 'ports: []', 'reverse_tunnel: {host: ""}',
                       'adb_reverse_tunnel: {host: ""}', 'serial_ssh_tunnel: {host: ""}', 'reverse_tunnels: []'):
            self.assertIn(needle, template)
        self.assertIn('discovery=true', (out/'result.txt').read_text())
        self.assertIn('source_commit=unknown', (out/'plan.txt').read_text())
        self.assertEqual((out/'bundle/source-commit.txt').read_text().strip(), 'unknown dirty_entries=unknown')
        # 真实 SSH 密码不进入模板；PS 每次随机生成。
        self.assertNotIn('isolated-hotload-test', template)

    def test_discovery_missing_source_tests_stop_before_any_command(self):
        (self.repo/'internal/log/l_test.go').unlink()
        result = self.run_script('--discovery', '--plan-only')
        self.assertEqual(result.returncode, 2)
        self.assertEqual(self.call_list(), [])

    def test_discovery_full_flow_builds_extra_tests_and_gates_summary(self):
        self.env['MOCK_DISCOVERY'] = '1'
        output = self.root/'discovery-ok'
        remote = self.root/'remote-discovery-ok'; remote.mkdir()
        self.env['MOCK_REMOTE'] = str(remote)
        result = self.run_script('--discovery', output=output)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('outcome=passed', (output/'result.txt').read_text())
        sums = (output/'bundle/SHA256SUMS').read_text().splitlines()
        self.assertEqual(len(sums), 10)
        for name in ('scenario.json', 'isolated.discovery.template.yaml', 'serialgateway-hotload-core.test.exe',
                     'serialgateway-hotload-config.test.exe', 'serialgateway-hotload-log.test.exe',
                     'serialgateway-hotload-app.test.exe'):
            self.assertTrue(any(line.endswith('  '+name) for line in sums), name)
        pkgs = [args[-1] for kind, args in self.call_list() if kind == 'go']
        self.assertEqual(pkgs, ['./cmd/serial-gateway/', './internal/http/', './internal/core/',
                                './internal/config/', './internal/log/', './cmd/serial-gateway/'])
        runner_ps = [args for kind, args in self.call_list() if kind == 'runner' and '--ps5' in args]
        self.assertEqual(len(runner_ps), 1)
        for mode in ('nodiscoverycli', 'nodiscoverykey'):
            with self.subTest(mode=mode):
                out = self.root/('discovery-'+mode)
                rem = self.root/('remote-'+mode); rem.mkdir(); self.env['MOCK_REMOTE'] = str(rem)
                self.assertEqual(self.run_script('--discovery', mode=mode, output=out).returncode, 1)
                self.assertNotIn('outcome=passed', (out/'result.txt').read_text())
        # 默认流程不能接受带发现标记的 summary，也不能在 --discovery 时丢失发现门禁。
        self.env['MOCK_DISCOVERY'] = '0'
        out = self.root/'default-unexpected-discovery'
        rem = self.root/'remote-default-unexpected'; rem.mkdir(); self.env['MOCK_REMOTE'] = str(rem)
        self.assertEqual(self.run_script(mode='unexpecteddiscovery', output=out).returncode, 1)
        out = self.root/'discovery-without-gates'
        rem = self.root/'remote-discovery-without-gates'; rem.mkdir(); self.env['MOCK_REMOTE'] = str(rem)
        self.assertEqual(self.run_script('--discovery', output=out).returncode, 1)

    def test_powershell_static_discovery_contract(self):
        code = (HERE/'office-hotload-test.ps1').read_bytes().decode('utf-8-sig')
        # 原 20 项 HTTP 测试保持，发现新增 2 项单独登记。
        legacy = code.split('$legacyHttp = @(')[1].split(')\n    $discoveryHttp')[0]
        self.assertEqual(legacy.count("'Test"), 20)
        for name in ('TestPutConfigRejectsDiscoveryChanges', 'TestReloadYAMLIgnoresDiscoverySettings'):
            self.assertIn(name, code)
            self.assertIn('func '+name+'(', (HERE.parents[3]/'internal/http/discovery_test.go').read_text())
        for needle in ("'scenario.json'", "'isolated.discovery.template.yaml'", '-test.list',
                       '测试列表与 expected 不完全一致', 'Compare-Object', "--- (FAIL|SKIP): ", 'RNGCryptoServiceProvider',
                       'discovery_cli_verified', 'discovery_suppression_verified', 'discovery_restore_verified',
                       "'/api/ports'", '$overrideBaud = 19200', "$finalConfig.ssh.auth.password = 'REDACTED'",
                       '发现配置密码抹除失败', 'Diagnostics.Stopwatch', 'elapsed_ms=$elapsedMs', 'samples -ge 2', '随机密码泄漏到文件', 'AssertMappingState', '旧 smoke 网关仍在运行'):
            self.assertIn(needle, code)
        # 发现 smoke 不得认证 SSH、不得调用串口读写接口。
        smoke = code.split('function RunDiscoverySmoke')[1].split('$TestDir = [IO.Path]::GetFullPath')[0]
        for forbidden in ('/write', '/exec', '/tail', 'Open()', 'ssh.exe', 'Stop-Process'):
            self.assertNotIn(forbidden, smoke)
        self.assertNotIn('catch { }', code)
        self.assertEqual(code.count('$readyClock.ElapsedMilliseconds -lt 30000'), 2)
        self.assertNotIn('$i -lt 200;', code)
        self.assertNotIn('$i -lt 100;', code)
        self.assertIn('discovery-ready-phase.json', code)
        self.assertIn("'/api/ports') -TimeoutSec 2", code)
        reserve = code.split('function ReservePort {')[1].split('function ReadBanner')[0]
        for needle in ('$script:portCursor', '30000', '39999', '$i -lt 10000', 'Get-NetTCPConnection -ErrorAction',
                       'ExclusiveAddressUse', '-eq $port -and $port -gt 2200'):
            self.assertIn(needle, code if needle == '$script:portCursor' else reserve)
        self.assertNotIn('IPAddress]::Loopback, 0)', code)
        for forbidden in ('Stop-Process', '.Kill()', 'taskkill'):
            self.assertNotIn(forbidden, reserve)
        self.assertNotIn('ge ($cycles * [Math]::Max', code)
        self.assertIn('ReadBanner', smoke)
        self.assertIn('Method DELETE', smoke)

    def test_powershell_static_safety_contract_not_execution(self):
        raw = (HERE/'office-hotload-test.ps1').read_bytes()
        self.assertTrue(raw.startswith(b'\xef\xbb\xbf'))
        code = raw.decode('utf-8-sig')
        self.assertIn('-Wait -PassThru', code)
        self.assertIn('$fixtureExitCode = $unit.ExitCode', code)
        self.assertIn('creation_time', code)
        self.assertIn('$p.ExecutablePath -ieq $id.executable_path', code)
        self.assertIn('$handle.Kill()', code)
        self.assertNotIn('Stop-Process -Id', code)
        self.assertIn('$fixtureAttempted -or $fixtureCompleted', code)
        self.assertIn("'SHA256SUMS'", code)
        self.assertIn("$_.serial_port -eq $device", code)
        source = (HERE.parents[3]/'internal/http/reload_e2e_test.go').read_text()
        for name in ('TestReloadE2EReverseTCPPreservesExistingConnection',
                     'TestReloadE2ELocalForwardPreservesExistingConnection',
                     'TestReloadE2ESerialSSHAddsPortWithoutOpeningCOM'):
            self.assertIn(name, code); self.assertIn('func '+name+'(',source)
        self.assertIn('TestDeleteTunnel|TestDeleteSerial', code)
        for filename, names in (
            ('tunnel_delete_test.go', ('TestDeleteTunnelReverseE2EReleasesOnlyTargetAndCanReAdd',
                                       'TestDeleteTunnelLocalForwardE2EReleasesPort',
                                       'TestDeleteTunnelSerialE2EStopsAllDeltaChildrenButKeepsMappings')),
            ('serial_delete_test.go', ('TestDeleteSerialSharedForwardKeepsOtherConnections',
                                      'TestDeleteSerialAcrossAllTunnelsAndEmptyLogical',
                                      'TestDeleteSerialYAMLRestoreAndRecorderCleanup',
                                      'TestDeleteSerialTemporaryMappingAndStatus')),
        ):
            source = (HERE.parents[3]/'internal/http'/filename).read_text()
            for name in names:
                self.assertIn(name, code)
                self.assertIn('func '+name+'(', source)
        self.assertIn("($base+'/api/mappings/'+$device) -Method DELETE", code)
        self.assertIn("'after-serial-delete-readd.json'", code)


if __name__ == '__main__':
    unittest.main(verbosity=2)
