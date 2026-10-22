param(
    [Parameter(Mandatory=$true,Position=0)][string]$TestDir,
    [Parameter(Position=1)][ValidateRange(1,100)][int]$Count = 3,
    [Parameter(Mandatory=$true,Position=2)][ValidatePattern('^[a-fA-F0-9]{64}$')][string]$ManifestHash
)
# Windows PowerShell 5.1 需要 UTF-8 BOM；不读取或改写生产配置/密钥。
$ErrorActionPreference = 'Stop'
function Assert($Condition, [string]$Message) { if (-not $Condition) { throw $Message } }
function SaveJson($Value, [string]$Name) {
    $Value | ConvertTo-Json -Depth 10 | Set-Content (Join-Path $Evidence $Name) -Encoding UTF8
}
function SnapshotOriginal {
    $proc = @(Get-CimInstance Win32_Process | Where-Object {
        $_.Name -match '^(serial-gateway|frpc|adb|ssh|tssh)(\.exe)?$'
    } | Select-Object ProcessId,Name,CreationDate,ExecutablePath | Sort-Object ProcessId)
    $ids = @($proc | ForEach-Object { [int]$_.ProcessId })
    $listen = @(Get-NetTCPConnection -State Listen | Where-Object {
        $ids -contains $_.OwningProcess
    } | Select-Object LocalAddress,LocalPort,OwningProcess | Sort-Object OwningProcess,LocalPort,LocalAddress)
    return @{ processes=$proc; listeners=$listen }
}
function ReservePort {
    $ln = New-Object Net.Sockets.TcpListener([Net.IPAddress]::Loopback, 0)
    $ln.Start()
    Assert ($ln.LocalEndpoint.Port -gt 2200) '随机端口不足以映射高 COM 编号'
    return $ln
}
function ReadBanner([int]$Port) {
    $tcp = New-Object Net.Sockets.TcpClient
    try {
        $connect = $tcp.BeginConnect('127.0.0.1',$Port,$null,$null)
        Assert ($connect.AsyncWaitHandle.WaitOne(3000)) '新串口 SSH connect 超时'
        $tcp.EndConnect($connect)
        $stream = $tcp.GetStream(); $stream.ReadTimeout = 3000
        $buffer = New-Object byte[] 256
        $text = ''
        while ($text.IndexOf("`n") -lt 0 -and $text.Length -lt 256) {
            $n = $stream.Read($buffer,0,$buffer.Length)
            Assert ($n -gt 0) '新串口 SSH 提前关闭'
            $text += [Text.Encoding]::ASCII.GetString($buffer,0,$n)
        }
        Assert ($text.StartsWith('SSH-2.0-')) '新串口未返回 SSH banner'
    } finally { $tcp.Close() }
}
$TestDir = [IO.Path]::GetFullPath($TestDir).TrimEnd('\','/')
Assert (Test-Path -LiteralPath $TestDir -PathType Container) '独立上传目录不存在'
Assert ((Split-Path $TestDir -Leaf) -match '^serialgateway-hotload\.[A-Za-z0-9]+$') '拒绝非本任务 Temp 目录'
Assert ([IO.Path]::GetDirectoryName($TestDir) -ieq [IO.Path]::GetFullPath([IO.Path]::GetTempPath()).TrimEnd('\','/')) '拒绝用户 Temp 之外的目录'
$Evidence = Join-Path $TestDir 'evidence'
# 即使上次传输失败后再次调用，也拒绝覆盖已有证据。
New-Item -ItemType Directory -Path $Evidence -ErrorAction Stop | Out-Null
$gatewayPath = Join-Path $TestDir 'serial-gateway-hotload-test.exe'
$fixturePath = Join-Path $TestDir 'serialgateway-hotload-http.test.exe'
$owned = New-Object 'System.Collections.Generic.List[object]'
$reserved = @()
$results = New-Object 'System.Collections.Generic.List[string]'
$failure = $null
$exitCode = [long]1
$fixtureExitCode = $null
$fixtureAttempted = $false
$fixtureCompleted = $false
$hashesVerified = $false
$fixtureCoverageVerified = $false
$smokeVerified = $false
$processesPreserved = $false
$listenersPreserved = $false
$testProcessesStopped = $true
$baseline = $null
try {
    $manifestPath = Join-Path $TestDir 'SHA256SUMS'
    Assert ((Get-FileHash -LiteralPath $manifestPath -Algorithm SHA256).Hash -ieq $ManifestHash) '上传 manifest hash 不一致'
    $names = @('office-hotload-test.ps1','isolated.template.yaml','serial-gateway-hotload-test.exe','serialgateway-hotload-http.test.exe')
    $lines = @(Get-Content -LiteralPath $manifestPath)
    Assert ($lines.Count -eq $names.Count) 'manifest 条目数不符'
    $hashes = @{}
    foreach ($line in $lines) {
        Assert ($line -match '^([a-fA-F0-9]{64})  ([a-zA-Z0-9._-]+)$') 'manifest 格式不符'
        $expected = $Matches[1]; $name = $Matches[2]
        Assert ($names -contains $name -and -not $hashes.ContainsKey($name)) 'manifest 包含未知/重复文件'
        $actual = (Get-FileHash -LiteralPath (Join-Path $TestDir $name) -Algorithm SHA256).Hash
        Assert ($actual -ieq $expected) ('上传文件 hash 不一致: '+$name)
        $hashes[$name] = $actual
    }
    Assert ((Get-FileHash -LiteralPath $PSCommandPath -Algorithm SHA256).Hash -ieq $hashes['office-hotload-test.ps1']) 'runner 执行的 PS 文件与核验文件不同'
    SaveJson $hashes 'hashes.json'
    $hashesVerified = $true
    $baseline = SnapshotOriginal
    SaveJson $baseline 'before.json'
    $originalIds = @(Get-CimInstance Win32_Process | Select-Object -ExpandProperty ProcessId)

    # 本地 SSH relay/echo fixture；不连接办公机外部 relay，不打开真实 COM。
    # PS5 必须 -Wait -PassThru 并立即保存 ExitCode；PASS 文本不是单独成功判据。
    $fixtureAttempted = $true
    $unit = Start-Process -FilePath $fixturePath -WorkingDirectory $TestDir -ArgumentList @(
        '-test.run','^(TestReload|TestPutConfig|TestDeleteTunnel|TestDeleteSerial)','-test.v',('-test.count='+$Count),'-test.timeout=60s'
    ) -Wait -PassThru -WindowStyle Hidden -RedirectStandardOutput (Join-Path $Evidence 'tests.stdout.log') -RedirectStandardError (Join-Path $Evidence 'tests.stderr.log')
    $fixtureExitCode = $unit.ExitCode
    if ($null -ne $fixtureExitCode) { $fixtureExitCode = [long]$fixtureExitCode }
    $unit.Refresh()
    Assert $unit.HasExited 'fixture 返回时仍未退出'
    $fixtureCompleted = $true
    SaveJson @{exit_code=$(if ($null -eq $fixtureExitCode) {$null} else {[string]$fixtureExitCode})} 'fixture-result.json'
    if ($null -ne $fixtureExitCode -and $fixtureExitCode -ne 0) { $exitCode = $fixtureExitCode }
    Assert ($null -ne $fixtureExitCode -and $fixtureExitCode -eq 0) ('Windows fixture 未成功，完整 exit='+$fixtureExitCode)
    $testLog = [IO.File]::ReadAllText((Join-Path $Evidence 'tests.stdout.log'))
    $expectedTests = @(
        'TestReloadE2EReverseTCPPreservesExistingConnection',
        'TestReloadE2ELocalForwardPreservesExistingConnection',
        'TestReloadE2ESerialSSHAddsPortWithoutOpeningCOM',
        'TestReloadAddsPortWithBaudrateAndIsIdempotent',
        'TestReloadRejectsInvalidBatchBeforeStartingPorts',
        'TestReloadRollsBackPortsOnListenFailure',
        'TestReloadFileAndNoPersistence',
        'TestReloadInputValidationAndMethods',
        'TestPutConfigAppliesAdditionsAndRejectsGlobalChanges',
        'TestReloadYAMLDefaultsUseLiveHTTPPort',
        'TestDeleteTunnelReverseE2EReleasesOnlyTargetAndCanReAdd',
        'TestDeleteTunnelLocalForwardE2EReleasesPort',
        'TestDeleteTunnelSerialE2EStopsAllDeltaChildrenButKeepsMappings',
        'TestDeleteTunnelYAMLIsUnchangedAndReloadRestoresLegacySlots',
        'TestDeleteTunnelEscapedNameCanBeAddressed',
        'TestDeleteTunnelRequestValidation',
        'TestDeleteSerialSharedForwardKeepsOtherConnections',
        'TestDeleteSerialAcrossAllTunnelsAndEmptyLogical',
        'TestDeleteSerialYAMLRestoreAndRecorderCleanup',
        'TestDeleteSerialTemporaryMappingAndStatus'
    )
    foreach ($name in $expectedTests) {
        $pattern = '(?m)^--- PASS: '+[regex]::Escape($name)+' \('
        Assert ([regex]::Matches($testLog,$pattern).Count -eq $Count) ('fixture 未实际完成指定次数: '+$name)
    }
    $fixtureCoverageVerified = $true
    $results.Add('Windows hotload/PUT/隧道删除/串口删除 + 本地 SSH 转发 E2E，次数='+$Count)

    $httpReserve = ReservePort; $reserved += $httpReserve
    $serialReserve = ReservePort; $reserved += $serialReserve
    $yamlReserve = ReservePort; $reserved += $yamlReserve
    $httpPort = $httpReserve.LocalEndpoint.Port
    $serialPort = $serialReserve.LocalEndpoint.Port
    $yamlPort = $yamlReserve.LocalEndpoint.Port
    $device = 'COM'+($serialPort-2200)
    $yamlDevice = 'COM'+($yamlPort-2200)
    $physical = @([IO.Ports.SerialPort]::GetPortNames())
    Assert (-not ($physical -contains $device) -and -not ($physical -contains $yamlDevice)) '高 COM 编号对应真实串口，停止测试'
    $configPath = Join-Path $TestDir 'isolated.yaml'
    $template = [IO.File]::ReadAllText((Join-Path $TestDir 'isolated.template.yaml'))
    Assert ($template.Contains('http_port: 0')) '隔离模板缺少端口占位'
    $template.Replace('http_port: 0',('http_port: '+$httpPort)) | Set-Content -LiteralPath $configPath -Encoding UTF8
    Copy-Item -LiteralPath $configPath -Destination (Join-Path $Evidence 'initial.yaml')
    foreach ($ln in $reserved) { $ln.Stop() }; $reserved = @()
    $gateway = Start-Process -FilePath $gatewayPath -WorkingDirectory $TestDir -ArgumentList @('--config','isolated.yaml') -PassThru -WindowStyle Hidden -RedirectStandardOutput (Join-Path $Evidence 'gateway.stdout.log') -RedirectStandardError (Join-Path $Evidence 'gateway.stderr.log')
    # 立即保存原始进程对象；CIM 身份采集失败时不猜测 PID 归属。
    $identity = @{process_id=$gateway.Id; creation_time=$null; executable_path=$gatewayPath}
    $owned.Add(@{identity=$identity; handle=$gateway})
    $testProcessesStopped = $false
    $p = Get-CimInstance Win32_Process -Filter ('ProcessId = '+$gateway.Id)
    Assert ($null -ne $p -and $null -ne $p.CreationDate -and $p.ExecutablePath -ieq $gatewayPath) '测试网关进程身份无法确认'
    $identity.creation_time = $p.CreationDate.ToUniversalTime().ToString('o')
    SaveJson @{process=$identity; http_port=$httpPort; serial_device=$device; serial_ssh_port=$serialPort; yaml_device=$yamlDevice; yaml_ssh_port=$yamlPort} 'test-instance.json'
    Assert (-not ($originalIds -contains $gateway.Id)) '测试 PID 与原进程重叠'
    $base = 'http://127.0.0.1:'+$httpPort
    $ready = $false
    for ($i=0; $i -lt 100; $i++) {
        $gateway.Refresh(); Assert (-not $gateway.HasExited) '测试网关启动即退出'
        try {
            $listener = @(Get-NetTCPConnection -State Listen -LocalPort $httpPort -ErrorAction Stop)
            Assert ($listener.Count -gt 0 -and @($listener | Where-Object {$_.OwningProcess -ne $gateway.Id}).Count -eq 0) 'HTTP 端口不是本次测试网关所有'
            $c = Invoke-RestMethod ($base+'/api/config') -TimeoutSec 2
            $ready = $true; break
        } catch { Start-Sleep -Milliseconds 100 }
    }
    Assert $ready '测试网关 HTTP 未就绪'
    Assert ($c.gateway.http_port -eq $httpPort -and @($c.ports | Where-Object {$null -ne $_}).Count -eq 0 -and @($c.reverse_tunnels | Where-Object {$null -ne $_}).Count -eq 0) '隔离初始配置不符'
    Assert (-not $c.reverse_tunnel.host -and -not $c.adb_reverse_tunnel.host -and -not $c.serial_ssh_tunnel.host) '隔离网关意外启用生产隧道'
    $initialHash = (Get-FileHash -LiteralPath $configPath -Algorithm SHA256).Hash
    $body = @{ports=@(@{device=$device;baudrate=9600})} | ConvertTo-Json -Depth 5
    $r = Invoke-RestMethod ($base+'/api/reload') -Method POST -Body $body -ContentType application/json -TimeoutSec 5
    Assert ($r.state -eq 'accepted' -and $r.ports_added -contains $device) 'JSON 新串口未生效'
    ReadBanner $serialPort
    $r = Invoke-RestMethod ($base+'/api/reload') -Method POST -Body $body -ContentType application/json -TimeoutSec 5
    Assert (@($r.ports_added).Count -eq 0) '重复请求并非幂等'
    Assert ((Get-FileHash -LiteralPath $configPath -Algorithm SHA256).Hash -eq $initialHash) 'JSON 请求意外改写 YAML'
    $bad = @{ports=@(@{device=$device;baudrate=19200})} | ConvertTo-Json -Depth 5
    $rejected = $false
    try { Invoke-RestMethod ($base+'/api/reload') -Method POST -Body $bad -ContentType application/json -TimeoutSec 5 | Out-Null }
    catch { if ($null -ne $_.Exception.Response) { $rejected = ([int]$_.Exception.Response.StatusCode -eq 400) } }
    Assert $rejected '修改既有波特率未被拒绝'
    Assert (-not (@([IO.Ports.SerialPort]::GetPortNames()) -contains $yamlDevice)) 'YAML 测试 COM 意外成为物理串口'
    @"
gateway: {http_port: $httpPort}
ports:
  - device: $yamlDevice
    baudrate: 57600
"@ | Set-Content -LiteralPath $configPath -Encoding UTF8
    Copy-Item -LiteralPath $configPath -Destination (Join-Path $Evidence 'reloaded.yaml')
    $r = Invoke-RestMethod ($base+'/api/reload') -Method POST -TimeoutSec 5
    Assert ($r.ports_added -contains $yamlDevice) 'YAML 热加载失败'
    ReadBanner $yamlPort
    $m = (Invoke-RestMethod ($base+'/api/mappings') -TimeoutSec 5).mappings
    SaveJson $m 'mappings.json'
    Assert (@($m).Count -eq 2 -and @($m | Where-Object {$_.serial_port -eq $device -and $_.baudrate -eq 9600}).Count -eq 1) '旧映射/波特率未保留'
    Assert (@($m | Where-Object {$_.connected}).Count -eq 0) '测试意外打开物理串口'
    $gateway.Refresh(); Assert (-not $gateway.HasExited) '热加载期间测试网关退出'
    $deleteHash = (Get-FileHash -LiteralPath $configPath -Algorithm SHA256).Hash
    $r = Invoke-RestMethod ($base+'/api/mappings/'+$device) -Method DELETE -TimeoutSec 5
    Assert ($r.device -eq $device -and $r.status -eq 'removed') '删除串口响应不正确'
    $m = (Invoke-RestMethod ($base+'/api/mappings') -TimeoutSec 5).mappings
    Assert (@($m).Count -eq 1 -and $m[0].serial_port -eq $yamlDevice -and $m[0].baudrate -eq 57600) '删除影响了其他串口映射'
    ReadBanner $yamlPort
    Assert (@(Get-NetTCPConnection -State Listen -LocalPort $serialPort -ErrorAction SilentlyContinue).Count -eq 0) '删除后串口SSH端口未释放'
    $c = Invoke-RestMethod ($base+'/api/config') -TimeoutSec 5
    Assert (@($c.ports | Where-Object {$_.device -eq $device}).Count -eq 0) '删除串口仍在内存配置'
    $r = Invoke-RestMethod ($base+'/api/reload') -Method POST -Body '{}' -ContentType application/json -TimeoutSec 5
    Assert (@($r.ports_added).Count -eq 0) '空JSON复活了删除的串口'
    $missing = $false
    try { Invoke-RestMethod ($base+'/api/mappings/'+$device) -Method DELETE -TimeoutSec 5 | Out-Null }
    catch { if ($null -ne $_.Exception.Response) { $missing = ([int]$_.Exception.Response.StatusCode -eq 404) } }
    Assert $missing '重复删除串口未返回404'
    Assert ((Get-FileHash -LiteralPath $configPath -Algorithm SHA256).Hash -eq $deleteHash) '删除串口意外改写YAML'
    $r = Invoke-RestMethod ($base+'/api/reload') -Method POST -Body $body -ContentType application/json -TimeoutSec 5
    Assert ($r.ports_added -contains $device) '删除后重新加载串口失败'
    ReadBanner $serialPort
    SaveJson @{mappings=(Invoke-RestMethod ($base+'/api/mappings') -TimeoutSec 5).mappings; config=(Invoke-RestMethod ($base+'/api/config') -TimeoutSec 5)} 'after-serial-delete-readd.json'
    $gateway.Refresh(); Assert (-not $gateway.HasExited) '删除/重添期间测试网关退出'
    $smokeVerified = $true
    $results.Add('独立网关JSON/YAML新增、幂等、串口删除/端口释放/重添、保留其他映射且未打开COM')
    $exitCode = [long]0
} catch {
    $failure = $_.Exception.Message
    if ($exitCode -eq 0) { $exitCode = [long]1 }
} finally {
    foreach ($ln in $reserved) { $ln.Stop() }
    $testProcessesStopped = (-not $fixtureAttempted -or $fixtureCompleted)
    # 若 -Wait 调用抛错，fixture 是否存活未知；不按文件名盲杀，也不宣称已清理。
    foreach ($item in $owned) {
        try {
            $id = $item.identity
            $p = Get-CimInstance Win32_Process -Filter ('ProcessId = '+$id.process_id)
            if ($null -ne $p) {
                Assert ($id.creation_time -and $p.CreationDate -and $p.CreationDate.ToUniversalTime().ToString('o') -eq $id.creation_time -and $p.ExecutablePath -ieq $id.executable_path) ('清理身份不符，保留 PID '+$id.process_id)
                # 使用启动时的进程句柄，避免 Stop-Process 按已复用的 PID 误杀。
                $handle = $item.handle
                $handle.Refresh()
                if (-not $handle.HasExited) { $handle.Kill(); Assert ($handle.WaitForExit(5000)) '测试进程清理超时' }
            }
        } catch { $testProcessesStopped = $false; $failure = $_.Exception.Message; if ($exitCode -eq 0) {$exitCode=[long]1} }
    }
    try {
        $after = SnapshotOriginal
        SaveJson $after 'after.json'
        if ($null -ne $baseline) {
            $missing = @($baseline.processes | Where-Object {
                $b = $_
                @($after.processes | Where-Object {$_.ProcessId -eq $b.ProcessId -and $_.CreationDate -eq $b.CreationDate -and $_.ExecutablePath -eq $b.ExecutablePath}).Count -eq 0
            })
            $processesPreserved = ($missing.Count -eq 0)
            $beforeText = ConvertTo-Json -InputObject @($baseline.listeners) -Depth 6 -Compress
            $afterText = ConvertTo-Json -InputObject @($after.listeners) -Depth 6 -Compress
            $listenersPreserved = ($beforeText -ceq $afterText)
            Assert ($processesPreserved -and $listenersPreserved) '原进程/监听快照变化，见 before/after.json'
        }
    } catch { $failure = $_.Exception.Message; if ($exitCode -eq 0) {$exitCode=[long]1} }
    $success = ($null -eq $failure -and $exitCode -eq 0 -and $hashesVerified -and $fixtureCoverageVerified -and $smokeVerified -and $processesPreserved -and $listenersPreserved -and $testProcessesStopped)
    if (-not $success -and $exitCode -eq 0) { $exitCode = [long]1 }
    $summary = @{success=$success; failure=$failure; exit_code=[string]$exitCode; fixture_exit_code=$(if ($null -eq $fixtureExitCode) {$null} else {[string]$fixtureExitCode}); count=$Count; hashes_verified=$hashesVerified; fixture_coverage_verified=$fixtureCoverageVerified; smoke_verified=$smokeVerified; original_processes_preserved=$processesPreserved; original_listeners_preserved=$listenersPreserved; test_processes_stopped=$testProcessesStopped; fixture_completed=$fixtureCompleted; results=@($results); directory=$TestDir}
    SaveJson $summary 'summary.json'
    $summary | ConvertTo-Json -Depth 10 -Compress
}
# 显式最终 exit，防止后续 native 成功覆盖先前 fixture 失败。
exit ([int]$exitCode)
