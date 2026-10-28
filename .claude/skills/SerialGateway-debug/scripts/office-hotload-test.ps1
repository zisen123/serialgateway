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
# 端口游标：非临时端口段 30000..39999（映射到 COM27800..37799，仍满足 base_port 2200 的 >2200 前提）。
# 不用 bind(0)：Windows 动态端口范围可能很低，随机端口既不保证 >2200，也可能与 COM 派生端口混淆；
# 跳过任何状态（含 TIME_WAIT）的现有连接；只在回环上占位，不碰生产端口，也不杀占用者。
$script:portCursor = 30000 + (Get-Random -Minimum 0 -Maximum 10000)
function ReservePort {
    $busy = @{}
    foreach ($c in @(Get-NetTCPConnection -ErrorAction SilentlyContinue)) { $busy[[int]$c.LocalPort] = $true }
    for ($i = 0; $i -lt 10000; $i++) {
        $port = 30000 + (($script:portCursor - 30000 + $i) % 10000)
        if ($busy.ContainsKey($port)) { continue }
        $ln = New-Object Net.Sockets.TcpListener([Net.IPAddress]::Loopback, $port)
        $ln.ExclusiveAddressUse = $true
        try { $ln.Start() } catch { $ln.Stop(); continue }
        Assert ($ln.LocalEndpoint.Port -eq $port -and $port -gt 2200 -and $port -ge 30000 -and $port -le 39999) '保留端口不在预期的非临时窗口'
        $script:portCursor = 30000 + (($port - 30000 + 1) % 10000)
        return $ln
    }
    throw '有界 10000 次尝试仍未在 30000..39999 找到空闲端口'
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
function NonNull($Value) { return @($Value | Where-Object { $null -ne $_ }) }
function ListTestNames([string]$Exe, [string]$Regex, [string]$Label) {
    # -test.list 只列出顶层测试名，不执行；用于 expected 列表门禁。
    $out = Join-Path $Evidence ($Label+'.list.stdout.log')
    $p = Start-Process -FilePath $Exe -WorkingDirectory $TestDir -ArgumentList @('-test.list',$Regex) -Wait -PassThru -WindowStyle Hidden -RedirectStandardOutput $out -RedirectStandardError (Join-Path $Evidence ($Label+'.list.stderr.log'))
    $rc = $p.ExitCode
    Assert ($null -ne $rc -and [long]$rc -eq 0) ('列出测试失败: '+$Label+' exit='+$rc)
    return @([IO.File]::ReadAllLines($out) | ForEach-Object { $_.Trim() } | Where-Object { $_ -match '^Test[A-Za-z0-9_]*$' } | Sort-Object -Unique)
}
function AssertPassCounts([string]$LogPath, $Names, [int]$Expected, [string]$Label) {
    $log = [IO.File]::ReadAllText($LogPath)
    foreach ($name in $Names) {
        $pattern = '(?m)^--- PASS: '+[regex]::Escape($name)+' \('
        Assert ([regex]::Matches($log,$pattern).Count -eq $Expected) ($Label+' 未实际完成指定次数: '+$name)
    }
    Assert ([regex]::Matches($log,'(?m)^--- (FAIL|SKIP): ').Count -eq 0) ($Label+' 含 FAIL/SKIP 顶层测试')
}
function RunSuite($Suite, [int]$Repeat) {
    $label = [string]$Suite.name
    $exe = Join-Path $TestDir ([string]$Suite.exe)
    $listed = ListTestNames $exe ([string]$Suite.run) $label
    Assert ($listed.Count -gt 0) ($label+' expected 列表为空，正则未匹配任何测试')
    # expected 来自同一提交的 Go 源码静态列表；Windows 测试程序 -test.list 必须与其完全一致。
    $want = @(@($Suite.expected) | Sort-Object -Unique)
    Assert ($want.Count -gt 0) ($label+' scenario 缺少 expected 测试列表')
    # 集合比较，避免 PowerShell 区域排序与源码排序不同造成误判。
    Assert ($listed.Count -eq $want.Count -and @(Compare-Object -ReferenceObject $listed -DifferenceObject $want -CaseSensitive).Count -eq 0) ($label+' 测试列表与 expected 不完全一致: 实际 ['+($listed -join ',')+'] 期望 ['+($want -join ',')+']')
    $stdout = Join-Path $Evidence ($label+'.stdout.log')
    $p = Start-Process -FilePath $exe -WorkingDirectory $TestDir -ArgumentList @('-test.run',[string]$Suite.run,'-test.v',('-test.count='+$Repeat),'-test.timeout=240s') -Wait -PassThru -WindowStyle Hidden -RedirectStandardOutput $stdout -RedirectStandardError (Join-Path $Evidence ($label+'.stderr.log'))
    $rc = $p.ExitCode
    if ($null -ne $rc) { $rc = [long]$rc }
    SaveJson @{exit_code=$(if ($null -eq $rc) {$null} else {[string]$rc}); tests=@($listed)} ($label+'-result.json')
    Assert ($null -ne $rc -and $rc -eq 0) ($label+' 套件未成功，完整 exit='+$rc)
    AssertPassCounts $stdout $listed $Repeat $label
    return @($listed)
}
function HttpGet([string]$Url) { return Invoke-RestMethod $Url -TimeoutSec 5 }
function MappingList([string]$Base) { return @(NonNull (HttpGet ($Base+'/api/mappings')).mappings | Sort-Object serial_port) }
function ComNumber([string]$Device) { return [int]$Device.Substring(3) }
function ListenerOwners([int]$Port) {
    return @(Get-NetTCPConnection -State Listen -LocalPort $Port -ErrorAction SilentlyContinue | ForEach-Object { [int]$_.OwningProcess } | Sort-Object -Unique)
}
function AssertOwnedListener([int]$Port, [int]$OwnerPid, [string]$Message) {
    $owners = @(ListenerOwners $Port)
    Assert ($owners.Count -eq 1 -and $owners[0] -eq $OwnerPid) $Message
}
function AssertNoListener([int]$Port, [string]$Message) { Assert (@(ListenerOwners $Port).Count -eq 0) $Message }
function WaitMappingSet([string]$Base, $Expected, [int]$TimeoutMs) {
    $want = (@($Expected | Sort-Object) -join ',')
    $deadline = [DateTime]::UtcNow.AddMilliseconds($TimeoutMs)
    do {
        $have = (@(MappingList $Base | ForEach-Object { $_.serial_port } | Sort-Object) -join ',')
        if ($have -ceq $want) { return }
        Start-Sleep -Milliseconds 250
    } while ([DateTime]::UtcNow -lt $deadline)
    throw ('发现映射集合未收敛: 期望 ['+$want+'] 实际 ['+$have+']')
}
function MappingSignature($Mappings, [string]$Skip) {
    return (@($Mappings | Where-Object { $_.serial_port -ne $Skip } | Sort-Object serial_port | ForEach-Object { $_.serial_port+':'+$_.ssh_port+':'+$_.baudrate }) -join ',')
}
function AssertMappingState($Mappings, $Devices, [string]$Skip, [string]$Signature, [string]$Label) {
    # 设备集合必须精确相等、全部未连接，且除 Skip 外的映射端口/波特率签名不变。
    $have = (@($Mappings | ForEach-Object { $_.serial_port } | Sort-Object) -join ',')
    $want = (@($Devices | Sort-Object) -join ',')
    Assert ($have -ceq $want) ($Label+': 映射集合不符，期望 ['+$want+'] 实际 ['+$have+']')
    Assert (@($Mappings | Where-Object { $_.connected }).Count -eq 0) ($Label+': 出现 connected 映射')
    Assert ((MappingSignature $Mappings $Skip) -ceq $Signature) ($Label+': 其他映射签名变化')
}
function RunDiscoverySmoke($Scenario) {
    # 真实 CLI：启用 serial_discovery 扫描真实 COM，但只验证 SSH 映射/banner；
    # 绝不 SSH 认证、不开 session、不调用串口读写类 HTTP 接口，也不真实拔插设备。
    $dir = Join-Path $TestDir 'discovery'
    New-Item -ItemType Directory -Path $dir -ErrorAction Stop | Out-Null
    $intervalMs = [int]$Scenario.discovery_interval_ms
    $cycles = [int]$Scenario.suppression_cycles
    $phys = @(@([IO.Ports.SerialPort]::GetPortNames() | Where-Object { $_ -match '^COM[1-9][0-9]*$' }) | Sort-Object -Unique | Sort-Object { ComNumber $_ })
    Assert ($phys.Count -ge 2) '真实 COM 少于 2 个，无法同时验证自动发现与排除'
    Assert ((ComNumber $phys[$phys.Count-1]) -le 512) '真实 COM 编号超过隔离端口窗口'
    $excluded = $phys[0]
    $listening = @{}
    foreach ($c in @(Get-NetTCPConnection -State Listen -ErrorAction SilentlyContinue)) { $listening[[int]$c.LocalPort] = $true }
    $base = $null
    foreach ($cand in @($Scenario.base_port_candidates)) {
        $busy = $false
        for ($q=[int]$cand+1; $q -le [int]$cand+512; $q++) { if ($listening.ContainsKey($q)) { $busy = $true; break } }
        if (-not $busy) { $base = [int]$cand; break }
    }
    Assert ($null -ne $base) '没有可用的独立 SSH base_port 窗口'
    $reserve = ReservePort
    $httpPort = $reserve.LocalEndpoint.Port
    Assert ($httpPort -lt ($base+1) -or $httpPort -gt ($base+512)) 'HTTP 随机端口落入发现 SSH 端口窗口'
    $bytes = New-Object byte[] 24
    $rng = New-Object Security.Cryptography.RNGCryptoServiceProvider
    $rng.GetBytes($bytes); $rng.Dispose()
    $password = ([BitConverter]::ToString($bytes)).Replace('-','').ToLowerInvariant()
    $script:discoveryPassword = $password
    $template = [IO.File]::ReadAllText((Join-Path $TestDir 'isolated.discovery.template.yaml'))
    $text = $template.Replace('__HTTP_PORT__',[string]$httpPort).Replace('__BASE_PORT__',[string]$base).Replace('__PASSWORD__',$password).Replace('__INTERVAL__',([string]$Scenario.discovery_interval)).Replace('__EXCLUDE__',$excluded.ToLowerInvariant())
    Assert (-not $text.Contains('__')) '发现配置占位符未替换完'
    Assert ($text.Contains('ports: []')) '发现配置必须保持空 ports'
    $script:discoveryConfigPath = Join-Path $dir 'discovery.yaml'
    $text | Set-Content -LiteralPath $script:discoveryConfigPath -Encoding UTF8
    ($text.Replace($password,'REDACTED')) | Set-Content -LiteralPath (Join-Path $Evidence 'discovery-config.redacted.yaml') -Encoding UTF8
    $initialHash = (Get-FileHash -LiteralPath $script:discoveryConfigPath -Algorithm SHA256).Hash
    $reserve.Stop()
    $gw = Start-Process -FilePath $gatewayPath -WorkingDirectory $dir -ArgumentList @('--config','discovery.yaml') -PassThru -WindowStyle Hidden -RedirectStandardOutput (Join-Path $Evidence 'discovery-gateway.stdout.log') -RedirectStandardError (Join-Path $Evidence 'discovery-gateway.stderr.log')
    $identity = @{process_id=$gw.Id; creation_time=$null; executable_path=$gatewayPath}
    $owned.Add(@{identity=$identity; handle=$gw})
    $script:testProcessesStopped = $false
    $p = Get-CimInstance Win32_Process -Filter ('ProcessId = '+$gw.Id)
    Assert ($null -ne $p -and $null -ne $p.CreationDate -and $p.ExecutablePath -ieq $gatewayPath) '发现网关进程身份无法确认'
    $identity.creation_time = $p.CreationDate.ToUniversalTime().ToString('o')
    Assert (-not ($originalIds -contains $gw.Id)) '发现网关 PID 与原进程重叠'
    $api = 'http://127.0.0.1:'+$httpPort
    $script:discoveryInfo = @{process=$identity; http_port=$httpPort; base_port=$base; excluded=$excluded; interval=[string]$Scenario.discovery_interval}
    SaveJson $script:discoveryInfo 'discovery-instance.json'
    # 就绪等待用真实 elapsed 总上限 30s；单次 GET 2s 超时。循环次数不等于时间。
    # 首次失败/超时立即留 phase 证据（监听归属、进程存活、异常），以区分「未监听」与「已监听但 HTTP 无响应」。
    $ready = $false
    $readyClock = [Diagnostics.Stopwatch]::StartNew()
    $phaseSaved = $false
    $lastError = $null
    while ($readyClock.ElapsedMilliseconds -lt 30000) {
        $gw.Refresh(); Assert (-not $gw.HasExited) '发现网关启动即退出'
        try {
            AssertOwnedListener $httpPort $gw.Id '发现网关 HTTP 端口不归本次测试进程'
            $goPorts = Invoke-RestMethod ($api+'/api/ports') -TimeoutSec 2; $ready = $true; break
        } catch {
            $lastError = $_.Exception.Message
            if (-not $phaseSaved) {
                $phaseSaved = $true
                $owners = @(ListenerOwners $httpPort)
                SaveJson @{phase='http-ready-first-failure'; elapsed_ms=[long]$readyClock.ElapsedMilliseconds; process_alive=(-not $gw.HasExited); listener_owners=@($owners); expected_owner=$gw.Id; error=$lastError} 'discovery-ready-phase.json'
            }
            Start-Sleep -Milliseconds 100
        }
    }
    $readyClock.Stop()
    Assert $ready ('发现网关 HTTP 30s 内未就绪，elapsed_ms='+$readyClock.ElapsedMilliseconds+' 最后错误: '+$lastError)
    $cfg = HttpGet ($api+'/api/config')
    Assert ($cfg.serial_discovery.enabled -eq $true) '发现未启用'
    Assert (-not $cfg.reverse_tunnel.host -and -not $cfg.adb_reverse_tunnel.host -and -not $cfg.serial_ssh_tunnel.host -and @(NonNull $cfg.reverse_tunnels).Count -eq 0) '发现网关意外启用隧道'
    $defaultBaud = [int]$cfg.serial_defaults.baudrate
    # Go 枚举（/api/ports 只读，不 Open）是期望集合；PS 枚举仅作辅助比较。
    $goDevices = @(@(NonNull $goPorts.ports | ForEach-Object { [string]$_.device } | Where-Object { $_ -match '^COM[1-9][0-9]*$' }) | Sort-Object -Unique | Sort-Object { ComNumber $_ })
    SaveJson @{go=@($goDevices); powershell=@($phys); excluded=$excluded} 'discovery-enumeration.json'
    Assert ($goDevices -contains $excluded) '排除项不在 Go 枚举中，无法证明排除生效'
    $expected = @($goDevices | Where-Object { $_ -ne $excluded })
    Assert ($expected.Count -ge 1) '排除后没有可发现 COM'
    WaitMappingSet $api $expected 15000
    $mappings = MappingList $api
    SaveJson $mappings 'discovery-mappings.json'
    foreach ($m in $mappings) {
        $port = $base + (ComNumber $m.serial_port)
        Assert ([int]$m.ssh_port -eq $port) ('发现映射端口不符: '+$m.serial_port)
        Assert ([int]$m.baudrate -eq $defaultBaud) ('发现映射未使用默认波特率: '+$m.serial_port)
        Assert ($m.connected -eq $false) ('发现映射意外打开 COM: '+$m.serial_port)
        AssertOwnedListener $port $gw.Id ('发现 SSH 监听不归测试网关: '+$m.serial_port)
    }
    $excludedPort = $base + (ComNumber $excluded)
    Assert (@($mappings | Where-Object { $_.serial_port -eq $excluded }).Count -eq 0) '排除项仍被发现映射'
    AssertNoListener $excludedPort '排除项 SSH 端口意外监听'
    Assert ((Get-FileHash -LiteralPath $script:discoveryConfigPath -Algorithm SHA256).Hash -eq $initialHash) '发现意外改写 YAML'
    foreach ($m in $mappings) { ReadBanner ([int]$m.ssh_port) }
    Assert (@(MappingList $api | Where-Object { $_.connected }).Count -eq 0) 'banner 检查后出现 connected 映射'
    $script:discoveryCliVerified = $true

    # 手动 DELETE：设备仍物理存在，跨过多个扫描周期也不能被复活。
    $victim = $mappings[0].serial_port
    $victimPort = $base + (ComNumber $victim)
    $beforeSig = MappingSignature $mappings $victim
    $r = Invoke-RestMethod ($api+'/api/mappings/'+$victim) -Method DELETE -TimeoutSec 5
    Assert ($r.device -eq $victim -and $r.status -eq 'removed') '发现映射 DELETE 响应不正确'
    AssertNoListener $victimPort 'DELETE 后发现端口未释放'
    $windowMs = (($cycles+1) * $intervalMs) + 1000
    # 用真实 elapsed 判窗口；每轮采样含多次 HTTP/Get-NetTCPConnection，耗时不固定，不能假设 sleep 周期。
    $clock = [Diagnostics.Stopwatch]::StartNew()
    $samples = 0
    do {
        $now = MappingList $api
        Assert (@($now | Where-Object { $_.serial_port -eq $victim -or $_.serial_port -eq $excluded }).Count -eq 0) 'DELETE/排除项在扫描周期内被重新添加'
        AssertMappingState $now @($expected | Where-Object { $_ -ne $victim }) '' $beforeSig 'DELETE 抑制采样'
        AssertNoListener $victimPort 'DELETE 后端口被扫描复活'
        AssertNoListener $excludedPort '排除端口被扫描复活'
        $samples++
        Start-Sleep -Milliseconds 250
    } while ($clock.ElapsedMilliseconds -lt $windowMs)
    $clock.Stop()
    $elapsedMs = [long]$clock.ElapsedMilliseconds
    Assert ($elapsedMs -ge ($cycles * $intervalMs)) ('DELETE 抑制观察窗口不足 '+$cycles+' 个周期，elapsed_ms='+$elapsedMs)
    Assert ($samples -ge 2) ('DELETE 抑制有效采样不足 2 次，samples='+$samples)
    Assert (@(NonNull (HttpGet ($api+'/api/ports')).ports | Where-Object { $_.device -eq $victim }).Count -eq 1) 'DELETE 抑制验证期间设备不再被 Go 枚举'
    $gw.Refresh(); Assert (-not $gw.HasExited) '发现网关在 DELETE 抑制期间退出'
    SaveJson @{victim=$victim; window_ms=$windowMs; elapsed_ms=$elapsedMs; samples=$samples; others=$beforeSig} 'discovery-suppression.json'
    $script:discoverySuppressionVerified = $true

    # 显式恢复：POST reload 解除抑制；旧映射不变；排除项仍可显式添加。
    # 恢复使用非默认 19200：证明显式配置覆盖 serial_defaults，且后续扫描周期不会改回默认。
    $overrideBaud = 19200
    Assert ($overrideBaud -ne $defaultBaud) '显式覆盖波特率不能等于默认值'
    $body = @{ports=@(@{device=$victim;baudrate=$overrideBaud})} | ConvertTo-Json -Depth 5
    $r = Invoke-RestMethod ($api+'/api/reload') -Method POST -Body $body -ContentType application/json -TimeoutSec 5
    Assert ($r.ports_added -contains $victim) '显式恢复被 DELETE 的发现映射失败'
    AssertOwnedListener $victimPort $gw.Id '显式恢复后端口不归测试网关'
    ReadBanner $victimPort
    $deadline = [DateTime]::UtcNow.AddMilliseconds(($cycles * $intervalMs) + 1000)
    do {
        $now = MappingList $api
        AssertMappingState $now $expected $victim $beforeSig '显式恢复采样'
        $row = @($now | Where-Object { $_.serial_port -eq $victim })
        Assert ($row.Count -eq 1 -and [int]$row[0].baudrate -eq $overrideBaud -and [int]$row[0].ssh_port -eq $victimPort) '恢复映射波特率/端口被扫描改回默认或变化'
        AssertNoListener $excludedPort '恢复期间排除端口被扫描添加'
        Start-Sleep -Milliseconds 250
    } while ([DateTime]::UtcNow -lt $deadline)
    $body = @{ports=@(@{device=$excluded;baudrate=$defaultBaud})} | ConvertTo-Json -Depth 5
    $r = Invoke-RestMethod ($api+'/api/reload') -Method POST -Body $body -ContentType application/json -TimeoutSec 5
    Assert ($r.ports_added -contains $excluded) '排除项显式添加失败'
    AssertOwnedListener $excludedPort $gw.Id '显式添加排除项后端口不归测试网关'
    ReadBanner $excludedPort
    $final = MappingList $api
    # GET /api/config 含随机 SSH 密码；保存前复制并抹掉，原对象不落盘。
    $finalConfig = (HttpGet ($api+'/api/config')) | ConvertTo-Json -Depth 20 | ConvertFrom-Json
    $finalConfig.ssh.auth.password = 'REDACTED'
    SaveJson @{mappings=$final; config=$finalConfig} 'discovery-final.json'
    $finalCore = @($final | Where-Object { $_.serial_port -ne $excluded })
    AssertMappingState $finalCore $expected $victim $beforeSig '最终映射'
    $exRow = @($final | Where-Object { $_.serial_port -eq $excluded })
    Assert ($final.Count -eq ($expected.Count + 1) -and $exRow.Count -eq 1 -and [int]$exRow[0].ssh_port -eq $excludedPort) '最终映射数量/排除项显式映射不精确'
    $row = @($final | Where-Object { $_.serial_port -eq $victim })
    Assert ($row.Count -eq 1 -and [int]$row[0].baudrate -eq $overrideBaud) '最终恢复映射波特率不是显式覆盖值'
    Assert (@($final | Where-Object { $_.connected }).Count -eq 0) '发现测试意外打开真实 COM'
    Assert ((Get-FileHash -LiteralPath $script:discoveryConfigPath -Algorithm SHA256).Hash -eq $initialHash) '显式恢复意外改写 YAML'
    $hostKey = Join-Path $dir 'host_key'
    Assert (Test-Path -LiteralPath $hostKey -PathType Leaf) '发现网关未生成独立 host_key'
    $script:discoveryInfo['host_key_sha256'] = (Get-FileHash -LiteralPath $hostKey -Algorithm SHA256).Hash
    $script:discoveryInfo['mapped'] = @($expected)
    SaveJson $script:discoveryInfo 'discovery-instance.json'
    $gw.Refresh(); Assert (-not $gw.HasExited) '发现网关在显式恢复期间退出'
    $script:discoveryRestoreVerified = $true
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
$Discovery = $false
$discoveryFixtureVerified = $false
$discoveryCliVerified = $false
$discoverySuppressionVerified = $false
$discoveryRestoreVerified = $false
$discoveryInfo = @{}
$discoveryConfigPath = $null
$discoveryPassword = $null
try {
    $manifestPath = Join-Path $TestDir 'SHA256SUMS'
    Assert ((Get-FileHash -LiteralPath $manifestPath -Algorithm SHA256).Hash -ieq $ManifestHash) '上传 manifest hash 不一致'
    $baseNames = @('office-hotload-test.ps1','isolated.template.yaml','serial-gateway-hotload-test.exe','serialgateway-hotload-http.test.exe')
    # --discovery 才会在 manifest 增加这些文件；默认流程仍是原来的 4 项。
    $discoveryNames = @('scenario.json','isolated.discovery.template.yaml','serialgateway-hotload-core.test.exe','serialgateway-hotload-config.test.exe','serialgateway-hotload-log.test.exe','serialgateway-hotload-app.test.exe')
    $lines = @(Get-Content -LiteralPath $manifestPath)
    $Discovery = (@($lines | Where-Object { $_ -match '  scenario\.json$' }).Count -gt 0)
    $names = @($baseNames)
    if ($Discovery) { $names += $discoveryNames }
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
    $Scenario = $null
    if ($Discovery) {
        # scenario.json 在 manifest 内，哈希已核验；这里只解析声明的套件和发现参数。
        $Scenario = [IO.File]::ReadAllText((Join-Path $TestDir 'scenario.json')) | ConvertFrom-Json
        Assert ($Scenario.discovery_interval_ms -ge 250 -and $Scenario.suppression_cycles -ge 2) 'scenario 发现周期参数不足'
    }
    # 原 HTTP 20 项始终是门禁；两项发现 HTTP 测试若已在列表中则同样要求 COUNT 次 PASS，--discovery 时必须存在。
    $legacyHttp = @(
        'TestReloadE2EReverseTCPPreservesExistingConnection','TestReloadE2ELocalForwardPreservesExistingConnection',
        'TestReloadE2ESerialSSHAddsPortWithoutOpeningCOM','TestReloadAddsPortWithBaudrateAndIsIdempotent',
        'TestReloadRejectsInvalidBatchBeforeStartingPorts','TestReloadRollsBackPortsOnListenFailure',
        'TestReloadFileAndNoPersistence','TestReloadInputValidationAndMethods',
        'TestPutConfigAppliesAdditionsAndRejectsGlobalChanges','TestReloadYAMLDefaultsUseLiveHTTPPort',
        'TestDeleteTunnelReverseE2EReleasesOnlyTargetAndCanReAdd','TestDeleteTunnelLocalForwardE2EReleasesPort',
        'TestDeleteTunnelSerialE2EStopsAllDeltaChildrenButKeepsMappings','TestDeleteTunnelYAMLIsUnchangedAndReloadRestoresLegacySlots',
        'TestDeleteTunnelEscapedNameCanBeAddressed','TestDeleteTunnelRequestValidation',
        'TestDeleteSerialSharedForwardKeepsOtherConnections','TestDeleteSerialAcrossAllTunnelsAndEmptyLogical',
        'TestDeleteSerialYAMLRestoreAndRecorderCleanup','TestDeleteSerialTemporaryMappingAndStatus'
    )
    $discoveryHttp = @('TestPutConfigRejectsDiscoveryChanges','TestReloadYAMLIgnoresDiscoverySettings')
    $httpRegex = '^(TestReload|TestPutConfig|TestDeleteTunnel|TestDeleteSerial)'
    $httpListed = @(ListTestNames $fixturePath $httpRegex 'http')
    foreach ($name in $legacyHttp) { Assert ($httpListed -contains $name) ('HTTP 测试列表缺少原有测试: '+$name) }
    if ($Discovery) { foreach ($name in $discoveryHttp) { Assert ($httpListed -contains $name) ('HTTP 测试列表缺少发现测试: '+$name) } }

    # 本地 SSH relay/echo fixture；不连接办公机外部 relay，不打开真实 COM。
    # PS5 必须 -Wait -PassThru 并立即保存 ExitCode；PASS 文本不是单独成功判据。
    $fixtureAttempted = $true
    $unit = Start-Process -FilePath $fixturePath -WorkingDirectory $TestDir -ArgumentList @(
        '-test.run',$httpRegex,'-test.v',('-test.count='+$Count),'-test.timeout=60s'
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
    $expectedTests = @($legacyHttp) + @($discoveryHttp | Where-Object { $httpListed -contains $_ })
    foreach ($name in $expectedTests) {
        $pattern = '(?m)^--- PASS: '+[regex]::Escape($name)+' \('
        Assert ([regex]::Matches($testLog,$pattern).Count -eq $Count) ('fixture 未实际完成指定次数: '+$name)
    }
    $fixtureCoverageVerified = $true
    $results.Add('Windows hotload/PUT/隧道删除/串口删除 + 本地 SSH 转发 E2E，次数='+$Count)
    if ($Discovery) {
        foreach ($suite in @($Scenario.suites)) {
            $tests = @(RunSuite $suite $Count)
            $results.Add('Windows '+$suite.name+' 套件 '+$tests.Count+' 项，次数='+$Count)
        }
        $discoveryFixtureVerified = $true
    }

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
    $readyClock = [Diagnostics.Stopwatch]::StartNew()
    $lastError = $null
    while ($readyClock.ElapsedMilliseconds -lt 30000) {
        $gateway.Refresh(); Assert (-not $gateway.HasExited) '测试网关启动即退出'
        try {
            $listener = @(Get-NetTCPConnection -State Listen -LocalPort $httpPort -ErrorAction Stop)
            Assert ($listener.Count -gt 0 -and @($listener | Where-Object {$_.OwningProcess -ne $gateway.Id}).Count -eq 0) 'HTTP 端口不是本次测试网关所有'
            $c = Invoke-RestMethod ($base+'/api/config') -TimeoutSec 2
            $ready = $true; break
        } catch { $lastError = $_.Exception.Message; Start-Sleep -Milliseconds 100 }
    }
    $readyClock.Stop()
    Assert $ready ('测试网关 HTTP 30s 内未就绪，elapsed_ms='+$readyClock.ElapsedMilliseconds+' 最后错误: '+$lastError)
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
    if ($Discovery) {
        # 旧 smoke 网关仍在运行，发现实例与其并行；两者目录、配置、端口、host_key 均独立，端口窗口已避让所有现有监听。
        RunDiscoverySmoke $Scenario
        $results.Add('真实CLI serial_discovery：真实COM仅SSH映射/banner、排除、DELETE跨周期抑制、显式恢复，未打开COM')
    }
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
    if ($null -ne $discoveryConfigPath -and (Test-Path -LiteralPath $discoveryConfigPath)) {
        # 随机 SSH 密码只服务于本次进程；证据保留前抹掉磁盘上的明文。
        # 抹除失败会让验收失败，不允许静默保留明文。
        try {
            Assert ($discoveryPassword) '缺少随机密码，无法确认配置已抹除'
            $t = [IO.File]::ReadAllText($discoveryConfigPath)
            [IO.File]::WriteAllText($discoveryConfigPath, $t.Replace($discoveryPassword,'REDACTED'))
            Assert (-not ([IO.File]::ReadAllText($discoveryConfigPath)).Contains($discoveryPassword)) '发现配置抹除后仍含密码'
        } catch { $failure = '发现配置密码抹除失败: '+$_.Exception.Message; $testProcessesStopped = $false; if ($exitCode -eq 0) {$exitCode=[long]1} }
    }
    if ($discoveryPassword) {
        # 证据目录（会被下载）及保留的发现目录不得含随机密码明文。
        try {
            foreach ($file in @(Get-ChildItem -LiteralPath $TestDir -Recurse -File -ErrorAction Stop | Where-Object { $_.Length -lt 20MB -and $_.Extension -notin '.exe' })) {
                Assert (-not ([IO.File]::ReadAllText($file.FullName)).Contains($discoveryPassword)) ('随机密码泄漏到文件: '+$file.FullName)
            }
        } catch { $failure = '密码泄漏扫描失败: '+$_.Exception.Message; if ($exitCode -eq 0) {$exitCode=[long]1} }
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
    $success = ($null -eq $failure -and $exitCode -eq 0 -and $hashesVerified -and $fixtureCoverageVerified -and $smokeVerified -and $processesPreserved -and $listenersPreserved -and $testProcessesStopped -and (-not $Discovery -or ($discoveryFixtureVerified -and $discoveryCliVerified -and $discoverySuppressionVerified -and $discoveryRestoreVerified)))
    if (-not $success -and $exitCode -eq 0) { $exitCode = [long]1 }
    $summary = @{success=$success; failure=$failure; exit_code=[string]$exitCode; fixture_exit_code=$(if ($null -eq $fixtureExitCode) {$null} else {[string]$fixtureExitCode}); count=$Count; hashes_verified=$hashesVerified; fixture_coverage_verified=$fixtureCoverageVerified; smoke_verified=$smokeVerified; original_processes_preserved=$processesPreserved; original_listeners_preserved=$listenersPreserved; test_processes_stopped=$testProcessesStopped; fixture_completed=$fixtureCompleted; discovery=$Discovery; discovery_fixture_verified=$discoveryFixtureVerified; discovery_cli_verified=$discoveryCliVerified; discovery_suppression_verified=$discoverySuppressionVerified; discovery_restore_verified=$discoveryRestoreVerified; discovery_info=$discoveryInfo; results=@($results); directory=$TestDir}
    SaveJson $summary 'summary.json'
    $summary | ConvertTo-Json -Depth 10 -Compress
}
# 显式最终 exit，防止后续 native 成功覆盖先前 fixture 失败。
exit ([int]$exitCode)
