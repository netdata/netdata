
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

Function NetdataDownloadNetdataConfig {
    param ($path)

    Write-Host "Creating netdata.conf if it does not exist!"

    $netdataConfPATH = "$path\netdata.conf"
    $netdataConfURL = "http://localhost:19999/netdata.conf"
    if (Test-Path -LiteralPath $netdataConfPATH) {
        exit 0
    }

    try {
        Invoke-WebRequest $netdataConfURL -OutFile $netdataConfPATH
    }
    catch {
        New-Item -Path "$netdataConfPATH" -ItemType File
    }
}

# The MSI installs this script in <INSTALLFOLDER>\usr\libexec\netdata, and INSTALLFOLDER can be changed
$installPath = (Resolve-Path -LiteralPath "$PSScriptRoot\..\..\.." -ErrorAction Stop).ProviderPath
$confPath = "$installPath\etc\netdata";
$stockStreamPath = "$installPath\usr\lib\netdata\conf.d";

NetdataCopyConfig $confPath $stockStreamPath "stream.conf"

NetdataDownloadNetdataConfig $confPath

exit 0;
