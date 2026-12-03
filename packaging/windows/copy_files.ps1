
Function NetdataCopyConfig {
    param ($dst, $src, $file)

    Write-Host "Creating $file if it does not exist!"

    $testDST = "$dst\$file"
    $testSRC = "$src\$file"
    if (-Not (Test-Path -LiteralPath $testDST)) {
        if (Test-Path -LiteralPath $testSRC) {
            robocopy /xc /xn /xo $src $dst $file
        }
    }
}

Function NetdataCreateNetdataConfig {
    param ($dst, $src)

    Write-Host "Creating netdata.conf if it does not exist!"

    $netdataConfPATH = "$dst\netdata.conf"
    $netdataConfSTUB = "$src\netdata.conf"
    if (Test-Path -LiteralPath $netdataConfPATH) {
        # Measure the content a copy would replace: Get-Item reports 0 for a symbolic link,
        # and without -Force it does not see a Hidden file
        try {
            $netdataConfStream = [System.IO.File]::OpenRead($netdataConfPATH)
            try {
                $netdataConfLength = $netdataConfStream.Length
            }
            finally {
                $netdataConfStream.Dispose()
            }
        }
        catch {
            Write-Host "Cannot inspect ${netdataConfPATH}, leaving it unchanged: $_"
            return
        }
        if ($netdataConfLength -gt 0) {
            return
        }
    }

    try {
        Copy-Item -LiteralPath $netdataConfSTUB -Destination $netdataConfPATH -Force -ErrorAction Stop
    }
    catch {
        Write-Host "Cannot create $netdataConfPATH from ${netdataConfSTUB}: $_"
        # leave an empty file, as the Linux installers do; Netdata then uses its defaults
        if (-Not (Test-Path -LiteralPath $netdataConfPATH)) {
            New-Item -Path $netdataConfPATH -ItemType File | Out-Null
        }
    }
}

# The MSI installs this script in <INSTALLFOLDER>\usr\libexec\netdata, and INSTALLFOLDER can be changed
$installPath = (Resolve-Path -LiteralPath "$PSScriptRoot\..\..\..").Path
$confPath = "$installPath\etc\netdata";
$stockConfPath = "$installPath\usr\lib\netdata\conf.d";

NetdataCopyConfig $confPath $stockConfPath "stream.conf"

NetdataCreateNetdataConfig $confPath $stockConfPath

exit 0;
