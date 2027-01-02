#Requires -Version 4.0

# Installs the MSI again over the same installed version, as the documented daily update task does on every day without
# a new release, and checks that the running Agent is left alone.

param(
    [Parameter(Mandatory = $true)]
    [string]$Msi
)

$ErrorActionPreference = "Stop"

function Get-AgentProcess {
    Get-Process -Name netdata -ErrorAction SilentlyContinue | Select-Object -First 1
}

$deadline = (Get-Date).AddSeconds(120)
while (-not ($before = Get-AgentProcess)) {
    if ((Get-Date) -gt $deadline) {
        Write-Output "The Agent is not running before the second installation"
        exit 1
    }
    Start-Sleep -Seconds 1
}

$log = "$PWD\msi-reinstall.log"
$proc = Start-Process "msiexec" "/qn /norestart /i `"$Msi`" /l* `"$log`"" -Wait -NoNewWindow -PassThru
Write-Output "Exit Code: $($proc.ExitCode)"

$after = Get-AgentProcess
if ($proc.ExitCode -notin @(0, 3010) -or -not $after -or $after.Id -ne $before.Id) {
    Get-Content $log
    Write-Output "Agent PID before: $($before.Id), after: $($after.Id)"
    exit 1
}

Write-Output "The Agent kept running (PID $($after.Id))"
