param([Parameter(Mandatory=$true)][string]$TestDir)
$ErrorActionPreference = 'Stop'
function Assert($Condition, [string]$Message) { if (-not $Condition) { throw $Message } }
function ReservePort {
    $ln = New-Object Net.Sockets.TcpListener([Net.IPAddress]::Loopback, 0)
    $ln.Start()
    return $ln
}
function SnapshotOriginal {
    $proc = @(Get-CimInstance Win32_Process | Where-Object { $_.Name -match '^serial-gateway(?:\.exe)?$|^frpc(?:\.exe)?$|^adb(?:\.exe)?$|^ssh\.exe$|^tssh\.exe$' } | Select-Object ProcessId,Name,CreationDate,ExecutablePath)
    $ids = @($proc | ForEach-Object { [int]$_.ProcessId })
    $listen = @(Get-NetTCPConnection -State Listen -ErrorAction SilentlyContinue | Where-Object { $ids -contains $_.OwningProcess } | Select-Object LocalAddress,LocalPort,OwningProcess | Sort-Object OwningProcess,LocalPort,LocalAddress)
    $mapping = $null
    try { $mapping = (Invoke-RestMethod http://127.0.0.1:18080/api/mappings -TimeoutSec 5).mappings } catch {}
    return @{ processes=$proc; listeners=$listen; mappings=$mapping }
}
$TestDir = [IO.Path]::GetFullPath($TestDir)
Assert (Test-Path (Join-Path $TestDir 'serial-gateway-hotload-test.exe')) '测试网关不存在'
Assert (Test-Path (Join-Path $TestDir 'serialgateway-hotload-http.test.exe')) '测试程序不存在'
$baseline = SnapshotOriginal
$baseline | ConvertTo-Json -Depth 8 | Set-Content (Join-Path $TestDir 'before.json') -Encoding UTF8
$allOriginalIds = @(Get-CimInstance Win32_Process | Select-Object -ExpandProperty ProcessId)
$owned = New-Object 'System.Collections.Generic.List[int]'
$reserved = @()
$results = New-Object 'System.Collections.Generic.List[string]'
$failure = $null
try {
    # 仅运行热加载测试；fixture 自建本地 SSH relay，完全不打开真实 COM。
    $unit = Start-Process -FilePath (Join-Path $TestDir 'serialgateway-hotload-http.test.exe') -WorkingDirectory $TestDir -ArgumentList @('-test.run','TestReload|TestPutConfig','-test.v','-test.count=3','-test.timeout=60s') -PassThru -Wait -WindowStyle Hidden -RedirectStandardOutput (Join-Path $TestDir 'tests.stdout.log') -RedirectStandardError (Join-Path $TestDir 'tests.stderr.log')
    $unitExitCode = $unit.ExitCode
    Assert ($null -ne $unitExitCode -and $unitExitCode -eq 0) ('Windows 热加载测试失败，exit='+$unitExitCode)
    $results.Add('Windows 热加载及三个 SSH 转发 E2E 测试重复 3 次通过')

    $httpReserve = ReservePort
    $serialReserve = ReservePort
    $yamlReserve = ReservePort
    $reserved = @($httpReserve,$serialReserve,$yamlReserve)
    $httpPort = $httpReserve.LocalEndpoint.Port
    $serialPort = $serialReserve.LocalEndpoint.Port
    $yamlPort = $yamlReserve.LocalEndpoint.Port
    $device = 'COM' + ($serialPort - 2200)
    $yamlDevice = 'COM' + ($yamlPort - 2200)
    $physical = @([IO.Ports.SerialPort]::GetPortNames())
    Assert (-not ($physical -contains $device)) '测试串口意外对应真实设备'
    Assert (-not ($physical -contains $yamlDevice)) 'YAML 测试串口意外对应真实设备'
    $configPath = Join-Path $TestDir 'isolated.yaml'
    @"
gateway: {http_port: $httpPort}
ssh:
  base_port: 2200
  auth: {type: password, password: isolated-hotload-test}
reverse_tunnel: {host: ""}
adb_reverse_tunnel: {host: ""}
serial_ssh_tunnel: {host: ""}
reverse_tunnels: []
ports: []
file_recording: {output_dir: ./serial_logs}
logging: {output: file, file_path: ./isolated-gateway.log}
"@ | Set-Content $configPath -Encoding UTF8
    foreach ($ln in $reserved) { $ln.Stop() }
    $reserved = @()
    $gateway = Start-Process -FilePath (Join-Path $TestDir 'serial-gateway-hotload-test.exe') -WorkingDirectory $TestDir -ArgumentList @('--config','isolated.yaml') -PassThru -WindowStyle Hidden -RedirectStandardOutput (Join-Path $TestDir 'gateway.stdout.log') -RedirectStandardError (Join-Path $TestDir 'gateway.stderr.log')
    Assert (-not ($allOriginalIds -contains $gateway.Id)) '测试 PID 与原进程异常重叠'
    $owned.Add($gateway.Id)
    $base = 'http://127.0.0.1:'+$httpPort
    $ready = $false
    for ($i=0; $i -lt 100; $i++) {
        $gateway.Refresh()
        Assert (-not $gateway.HasExited) '测试网关启动即退出'
        try { $c=Invoke-RestMethod ($base+'/api/config') -TimeoutSec 2; $ready=$true; break } catch { Start-Sleep -Milliseconds 100 }
    }
    Assert $ready '测试网关 HTTP 未就绪'
    $initialFileHash = (Get-FileHash $configPath -Algorithm SHA256).Hash
    $body = @{ ports=@(@{device=$device; baudrate=9600}) } | ConvertTo-Json -Depth 5
    $r = Invoke-RestMethod ($base+'/api/reload') -Method POST -Body $body -ContentType application/json -TimeoutSec 5
    Assert ($r.state -eq 'accepted' -and $r.ports_added -contains $device) 'JSON 新串口未生效'
    $tcp = New-Object Net.Sockets.TcpClient
    try {
        $tcp.Connect('127.0.0.1',$serialPort)
        $stream=$tcp.GetStream(); $stream.ReadTimeout=3000
        $buffer=New-Object byte[] 256; $n=$stream.Read($buffer,0,$buffer.Length)
        Assert ([Text.Encoding]::ASCII.GetString($buffer,0,$n).StartsWith('SSH-2.0-')) '新串口 SSH 未监听'
    } finally { $tcp.Close() }
    $r=Invoke-RestMethod ($base+'/api/reload') -Method POST -Body $body -ContentType application/json -TimeoutSec 5
    Assert (@($r.ports_added).Count -eq 0) '重复请求并非幂等'
    Assert ((Get-FileHash $configPath -Algorithm SHA256).Hash -eq $initialFileHash) 'JSON 请求意外改写 YAML'
    $results.Add('独立网关 JSON 新串口/SSH banner/幂等/不写 YAML 通过')
    $bad = @{ports=@(@{device=$device;baudrate=19200})} | ConvertTo-Json -Depth 5
    $rejected=$false
    try { Invoke-RestMethod ($base+'/api/reload') -Method POST -Body $bad -ContentType application/json -TimeoutSec 5 | Out-Null } catch { $rejected = ([int]$_.Exception.Response.StatusCode -eq 400) }
    Assert $rejected '修改既有波特率未被拒绝'
    # 替换本次测试文件以新增资源；生产配置不读写。
    @"
gateway: {http_port: $httpPort}
ports:
  - device: $yamlDevice
    baudrate: 57600
"@ | Set-Content $configPath -Encoding UTF8
    $r=Invoke-RestMethod ($base+'/api/reload') -Method POST -TimeoutSec 5
    Assert ($r.ports_added -contains $yamlDevice) 'YAML 热加载失败'
    $m=(Invoke-RestMethod ($base+'/api/mappings') -TimeoutSec 5).mappings
    Assert (@($m).Count -eq 2) 'YAML 遗漏的旧映射被删除'
    Assert (@($m | Where-Object {$_.connected}).Count -eq 0) '测试意外打开物理串口'
    $gateway.Refresh()
    Assert (-not $gateway.HasExited) '热加载过程测试网关退出'
    $results.Add('YAML 新增、旧波特率拒绝、已有资源保留、真实串口未打开通过')
    @{ test_pid=$gateway.Id; http_port=$httpPort; serial_device=$device; serial_ssh_port=$serialPort; yaml_device=$yamlDevice; yaml_ssh_port=$yamlPort } | ConvertTo-Json | Set-Content (Join-Path $TestDir 'test-instance.json') -Encoding UTF8
} catch {
    $failure=$_.Exception.Message
} finally {
    foreach ($ln in $reserved) { $ln.Stop() }
    foreach ($processId in $owned) {
        $p=Get-Process -Id $processId -ErrorAction SilentlyContinue
        if ($null -ne $p) {
            $path=$null; try {$path=$p.Path} catch {}
            if ($path -and ([IO.Path]::GetDirectoryName($path) -eq $TestDir) -and (-not ($allOriginalIds -contains $processId))) {
                Stop-Process -Id $processId
                $p.WaitForExit(5000) | Out-Null
            } else { $failure='清理时进程归属校验失败，未停止 PID '+$processId }
        }
    }
    $after=SnapshotOriginal
    $after | ConvertTo-Json -Depth 8 | Set-Content (Join-Path $TestDir 'after.json') -Encoding UTF8
    $originalMissing=@($baseline.processes | Where-Object { $b=$_; -not @($after.processes | Where-Object { $_.ProcessId -eq $b.ProcessId -and $_.CreationDate -eq $b.CreationDate }).Count })
    $listenerChanges=@(Compare-Object -ReferenceObject @($baseline.listeners | ConvertTo-Json -Depth 6 -Compress) -DifferenceObject @($after.listeners | ConvertTo-Json -Depth 6 -Compress))
    if ($originalMissing.Count -gt 0 -or $listenerChanges.Count -gt 0) { $failure='原进程或监听快照发生变化，见 before/after.json' }
    $summary=@{ success=($null -eq $failure); failure=$failure; results=@($results); original_processes_preserved=($originalMissing.Count -eq 0); original_listeners_preserved=($listenerChanges.Count -eq 0); test_processes_stopped=$true; directory=$TestDir }
    $summary | ConvertTo-Json -Depth 7 | Set-Content (Join-Path $TestDir 'summary.json') -Encoding UTF8
    $summary | ConvertTo-Json -Depth 7 -Compress
}
if ($failure) { exit 1 }
