#Requires -Version 5.1
param(
    [Parameter(Mandatory = $true, Position = 0)][string]$InputPath,
    [Parameter(Mandatory = $true, Position = 1)][string]$OutputPath
)

$ErrorActionPreference = 'Stop'
$source = [IO.File]::OpenRead($InputPath)
$temporaryPath = "$OutputPath.$PID.tmp"
$destination = $null
$gzip = $null
$completed = $false
try {
    $destination = [IO.File]::Create($temporaryPath)
    $gzip = New-Object IO.Compression.GZipStream($destination, [IO.Compression.CompressionMode]::Compress)
    $source.CopyTo($gzip)
    $completed = $true
} finally {
    if ($gzip) { $gzip.Dispose() }
    if ($destination) { $destination.Dispose() }
    $source.Dispose()
    if (-not $completed -and (Test-Path -LiteralPath $temporaryPath)) {
        Remove-Item -LiteralPath $temporaryPath -Force -ErrorAction SilentlyContinue
    }
}
Move-Item -LiteralPath $temporaryPath -Destination $OutputPath -Force
