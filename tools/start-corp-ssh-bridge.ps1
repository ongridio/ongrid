# Start Windows corp Git SSH relay + WSL Podman bridge for code.cestc.cn.
# Requires: Clash/奇安信 path so Windows can reach 10.32.43.2:22
$ErrorActionPreference = "Stop"
$env:CONTAINERS_MACHINE_PROVIDER = "wsl"
$Root = Split-Path -Parent $PSScriptRoot
if (-not $Root) { $Root = "D:\ongrid" }
$Relay = Join-Path $Root "tools\win-corp-ssh-relay.py"
$Bridge = Join-Path $Root "tools\wsl-corp-ssh-bridge.sh"

Get-CimInstance Win32_Process |
  Where-Object { $_.CommandLine -match "win-corp-ssh-relay\.py" } |
  ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }

$py = (Get-Command python.exe).Source
Start-Process -FilePath $py -ArgumentList $Relay -WindowStyle Hidden
Start-Sleep -Seconds 1

$probe = New-Object Net.Sockets.TcpClient
try {
  $probe.Connect("127.0.0.1", 2222)
  Write-Host "windows_relay=OK"
} catch {
  throw "Windows SSH relay failed to listen on 127.0.0.1:2222: $_"
} finally {
  $probe.Close()
}

wsl -d podman-machine-default -u root -- bash "/mnt/d/ongrid/tools/wsl-corp-ssh-bridge.sh"
Write-Host "corp_ssh_bridge=ready (code.cestc.cn -> 10.89.0.1:22 via Windows)"
