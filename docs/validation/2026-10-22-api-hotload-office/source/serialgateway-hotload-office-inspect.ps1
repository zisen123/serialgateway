$ErrorActionPreference = 'Stop'
$processes = @(Get-CimInstance Win32_Process | Where-Object { $_.Name -match 'serial.*gateway|frpc|ssh|adb|opencli' } | Select-Object ProcessId, Name, ExecutablePath, CreationDate)
$listeners = @(Get-NetTCPConnection -State Listen -ErrorAction SilentlyContinue | Sort-Object LocalPort,LocalAddress | Select-Object LocalAddress, LocalPort, OwningProcess)
$ports = @([System.IO.Ports.SerialPort]::GetPortNames())
$gateway = $null
try {
    $c = Invoke-RestMethod http://127.0.0.1:18080/api/config -TimeoutSec 5
    $m = Invoke-RestMethod http://127.0.0.1:18080/api/mappings -TimeoutSec 5
    $gateway = @{ http_port=$c.gateway.http_port; ssh_base_port=$c.ssh.base_port; mappings=$m.mappings; ports=$c.ports }
} catch { $gateway = @{ unavailable=$_.Exception.Message } }
@{ computer=$env:COMPUTERNAME; user=$env:USERNAME; temp=$env:TEMP; processes=$processes; listeners=$listeners; serial_ports=$ports; gateway=$gateway } | ConvertTo-Json -Depth 8 -Compress
