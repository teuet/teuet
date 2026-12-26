# Invoked by TestWindowsInstallScript in the Windows node CI job.
$ErrorActionPreference = 'Stop'
$Processor = Get-CimInstance -ClassName Win32_Processor -Property Architecture | Select-Object -First 1
$Arch = @{ 9 = 'amd64'; 12 = 'arm64' }[[int]$Processor.Architecture]
$Version = 'v0.0.0-test'
$Asset = "teuet-$Version-windows-$Arch.zip"
$Run = 'teuet-test-' + [guid]::NewGuid()
$Root = New-Item -ItemType Directory -Path (Join-Path ([IO.Path]::GetTempPath()) $Run)
$Registry = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey("Software\$Run")
$Registry.CreateSubKey('Environment').Close()
$Registry.Close()

try {
    # Exercise registry PATH updates in a disposable key.
    Remove-PSDrive -Name HKCU
    New-PSDrive -Name HKCU -PSProvider Registry -Root "HKEY_CURRENT_USER\Software\$Run" | Out-Null
    New-ItemProperty -Path 'HKCU:\Environment' -Name Path -PropertyType ExpandString -Value '%LOCALAPPDATA%\bin' | Out-Null
    $Stage = New-Item -ItemType Directory -Path (Join-Path $Root.FullName 'source')
    $Names = @('teuet.exe', 'teuet-runtime-claude.exe', 'teuet-runtime-codex.exe', 'teuet-runtime-agy.exe', 'teuet-runtime-grok.exe')
    foreach ($Name in $Names) {
        Set-Content -LiteralPath (Join-Path $Stage.FullName $Name) -Value $Name
    }

    $env:TEUET_INSTALL_SOURCE_DIR = $Root.FullName
    $Archive = Join-Path $Root.FullName $Asset
    $Sums = Join-Path $Root.FullName 'SHA256SUMS'
    $Prefix = Join-Path $Root.FullName 'install path'
    Compress-Archive -Path (Join-Path $Stage.FullName '*.exe') -DestinationPath $Archive
    $Hash = (Get-FileHash -LiteralPath $Archive).Hash
    Set-Content -LiteralPath $Sums -Value "$Hash  $Asset" -Encoding ASCII
    & "$PSScriptRoot/install.ps1" -Version $Version -Prefix $Prefix

    $UserPath = '%LOCALAPPDATA%\bin;' + $Prefix
    $Key = Get-Item -LiteralPath 'HKCU:\Environment'
    if ($Key.GetValueKind('Path') -ne 'ExpandString' -or
        $Key.GetValue('Path', '', 'DoNotExpandEnvironmentNames') -ne $UserPath) {
        throw 'Installation did not preserve and extend the user PATH.'
    }
    if (($env:Path -split ';') -notcontains $Prefix) {
        throw 'Installation did not extend the current process PATH.'
    }
    foreach ($Name in $Names) {
        $File = Get-Item -LiteralPath (Join-Path $Prefix $Name)
        if ((Get-Content -LiteralPath $File.FullName) -ne $Name) {
            throw "Wrong content installed for $Name."
        }
        $File.LastWriteTimeUtc = [datetime]'2001-01-01T00:00:00Z'
    }

    & "$PSScriptRoot/install.ps1" -Version $Version -Prefix $Prefix
    foreach ($Name in $Names) {
        if ((Get-Item -LiteralPath (Join-Path $Prefix $Name)).LastWriteTimeUtc.Year -ne 2001) {
            throw "Repeated installation rewrote $Name."
        }
    }
    if ($Key.GetValue('Path', '', 'DoNotExpandEnvironmentNames') -ne $UserPath -or
        @(($env:Path -split ';') | Where-Object { $_ -eq $Prefix }).Count -ne 1) {
        throw 'Repeated installation duplicated the PATH entry.'
    }

    $BadPrefix = Join-Path $Root.FullName 'failed install'
    Set-Content -LiteralPath $Sums -Value "$('0' * 64)  $Asset" -Encoding ASCII
    try {
        & "$PSScriptRoot/install.ps1" -Version $Version -Prefix $BadPrefix
        throw 'Installation accepted a bad checksum.'
    } catch {
        if ($_.Exception.Message -notlike 'Checksum mismatch*') { throw }
    }
    if (Test-Path -LiteralPath $BadPrefix) {
        throw 'Installation wrote files despite a bad checksum.'
    }
} finally {
    [Microsoft.Win32.Registry]::CurrentUser.DeleteSubKeyTree("Software\$Run", $false)
    Remove-Item -LiteralPath $Root.FullName -Recurse -Force
}
