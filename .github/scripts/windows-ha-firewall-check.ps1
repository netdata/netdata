#Requires -Version 4.0

# Checks the inbound firewall rule the MSI installs for ha.plugin.exe: one rule for the installed program, allowing
# any protocol and port from any address in every profile. With -Absent, checks that no rule for it is left.

param(
    [switch]$Absent
)

$ErrorActionPreference = "Stop"

$plugin = "C:\Program Files\Netdata\usr\libexec\netdata\plugins.d\ha.plugin.exe"

$rules = @(Get-NetFirewallApplicationFilter |
    Where-Object { $_.Program -ieq $plugin } |
    Get-NetFirewallRule)

if ($Absent) {
    if ($rules.Count -ne 0) {
        Write-Output "Found $($rules.Count) firewall rule(s) for $plugin after uninstall"
        $rules | Format-List DisplayName, Name, Direction, Action, Enabled, Profile
        exit 1
    }
    Write-Output "No firewall rule for $plugin"
    exit 0
}

if (-not (Test-Path -Path $plugin)) {
    Write-Output "$plugin does not exist"
    exit 1
}

if ($rules.Count -ne 1) {
    Write-Output "Expected one firewall rule for $plugin, found $($rules.Count)"
    exit 1
}

$rule = $rules[0]
$rule | Format-List DisplayName, Name, Direction, Action, Enabled, Profile
$ports = $rule | Get-NetFirewallPortFilter
$addresses = $rule | Get-NetFirewallAddressFilter
$ports | Format-List Protocol, LocalPort, RemotePort
$addresses | Format-List RemoteAddress

$problems = @()
if ("$($rule.Direction)" -ne "Inbound") { $problems += "direction $($rule.Direction)" }
if ("$($rule.Action)" -ne "Allow") { $problems += "action $($rule.Action)" }
if ("$($rule.Enabled)" -ne "True") { $problems += "enabled $($rule.Enabled)" }
if ("$($rule.Profile)" -ne "Any") { $problems += "profile $($rule.Profile)" }
if ("$($ports.Protocol)" -ne "Any") { $problems += "protocol $($ports.Protocol)" }
if ("$($addresses.RemoteAddress)" -ne "Any") { $problems += "remote address $($addresses.RemoteAddress)" }

if ($problems.Count -ne 0) {
    Write-Output "Unexpected firewall rule for ${plugin}: $($problems -join ', ')"
    exit 1
}

Write-Output "Firewall rule for $plugin OK"
