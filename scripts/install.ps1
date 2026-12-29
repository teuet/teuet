# Install teuet and its adapters for the current Windows 11 user.
# Usage: .\install.ps1 [-Version vX.Y.Z] [-Repo owner/name] [-Prefix DIR] [-Join LINK]
[CmdletBinding()]
param(
    [string]$Version,
    [string]$Repo = 'teuet/teuet',
    [string]$Prefix = (Join-Path $env:LOCALAPPDATA 'Programs\teuet'),
    [ValidateNotNullOrEmpty()][string]$Join
)

$ErrorActionPreference = 'Stop'

if ($env:OS -ne 'Windows_NT' -or [Environment]::OSVersion.Version.Build -lt 22000) {
    throw 'This installer requires Windows 11.'
}
# Query the processor so an emulated PowerShell can also select the native ZIP.
$Processor = Get-CimInstance -ClassName Win32_Processor -Property Architecture | Select-Object -First 1
$Arch = switch ($Processor.Architecture) {
    9 { 'amd64' }
    12 { 'arm64' }
    default { throw "Unsupported Windows architecture: $_" }
}
$Prefix = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Prefix)
if ($Prefix.Contains(';')) {
    throw 'The install directory cannot contain a semicolon because it is added to PATH.'
}

function Test-PathEntry([string]$PathList, [string]$Directory) {
    foreach ($Entry in ($PathList -split ';')) {
        $Expanded = [Environment]::ExpandEnvironmentVariables($Entry.Trim().Trim('"'))
        if ($Expanded.TrimEnd([char[]]'\/') -eq $Directory.TrimEnd([char[]]'\/')) {
            return $true
        }
    }
    return $false
}

function Add-InstallPath([string]$Directory) {
    $Key = Get-Item -LiteralPath 'HKCU:\Environment'
    $UserPath = $Key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
    if (-not (Test-PathEntry $UserPath $Directory)) {
        if (-not ('TeuetInstaller.EnvironmentChange' -as [type])) {
            Add-Type -Namespace TeuetInstaller -Name EnvironmentChange -MemberDefinition @'
[DllImport("user32.dll", CharSet = CharSet.Unicode)]
public static extern IntPtr SendMessageTimeout(
    IntPtr window, uint message, IntPtr wParam, string lParam,
    uint flags, uint timeout, out UIntPtr result);
'@
        }
        $NewPath = (@($UserPath.TrimEnd(';'), $Directory) | Where-Object { $_ }) -join ';'
        $Kind = 'ExpandString'
        if ($Key.GetValueNames() -contains 'Path') {
            $Kind = $Key.GetValueKind('Path')
        }
        New-ItemProperty -LiteralPath 'HKCU:\Environment' -Name Path -Value $NewPath -PropertyType $Kind -Force | Out-Null
        # Tell Explorer and other applications to refresh the environment for new processes.
        $Result = [UIntPtr]::Zero
        [TeuetInstaller.EnvironmentChange]::SendMessageTimeout(
            [IntPtr]0xffff, 0x001a, [IntPtr]::Zero, 'Environment', 2, 1000, [ref]$Result
        ) | Out-Null
    }
    if (-not (Test-PathEntry $env:Path $Directory)) {
        $env:Path = "$env:Path;$Directory"
    }
}

$PathWasMissing = -not (Test-PathEntry $env:Path $Prefix)
$Source = $env:TEUET_INSTALL_SOURCE_DIR
$Temp = New-Item -ItemType Directory -Path (Join-Path ([IO.Path]::GetTempPath()) ('teuet-install-' + [guid]::NewGuid()))
$SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol
try {
    if (-not $Source -and $PSVersionTable.PSEdition -eq 'Desktop') {
        [Net.ServicePointManager]::SecurityProtocol = $SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    }
    if (-not $Version) {
        if ($Source) {
            throw '-Version is required with TEUET_INSTALL_SOURCE_DIR.'
        }
        $Version = (Invoke-RestMethod -UseBasicParsing -Uri "https://api.github.com/repos/$Repo/releases/latest").tag_name
    }
    if ($Version -notmatch '^v[0-9][0-9A-Za-z.+-]*$') {
        throw "Invalid release version: $Version"
    }

    $Asset = "teuet-$Version-windows-$Arch.zip"
    $Archive = Join-Path $Temp.FullName $Asset
    $Sums = Join-Path $Temp.FullName 'SHA256SUMS'
    if ($Source) {
        Copy-Item -LiteralPath (Join-Path $Source $Asset) -Destination $Archive
        Copy-Item -LiteralPath (Join-Path $Source 'SHA256SUMS') -Destination $Sums
    } else {
        $Base = "https://github.com/$Repo/releases/download/$Version"
        Write-Host "Downloading $Base/$Asset"
        Invoke-WebRequest -UseBasicParsing -Uri "$Base/$Asset" -OutFile $Archive
        Invoke-WebRequest -UseBasicParsing -Uri "$Base/SHA256SUMS" -OutFile $Sums
    }

    $Pattern = '^([a-fA-F0-9]{64}) [ *]' + [regex]::Escape($Asset) + '$'
    $Entry = @(Select-String -LiteralPath $Sums -Pattern $Pattern)
    if ($Entry.Count -ne 1) {
        throw "Expected one checksum entry for $Asset in SHA256SUMS."
    }
    if ((Get-FileHash -LiteralPath $Archive).Hash -ne $Entry[0].Matches[0].Groups[1].Value) {
        throw "Checksum mismatch for $Asset."
    }

    $Stage = Join-Path $Temp.FullName 'extracted'
    Expand-Archive -LiteralPath $Archive -DestinationPath $Stage
    $Binary = Get-Item -LiteralPath (Join-Path $Stage 'teuet.exe')
    $Adapters = @(Get-ChildItem -LiteralPath $Stage -Filter 'teuet-runtime-*.exe' -File)
    [IO.Directory]::CreateDirectory($Prefix) | Out-Null
    foreach ($File in (@($Binary) + $Adapters)) {
        $Target = Join-Path $Prefix $File.Name
        if ((Test-Path -LiteralPath $Target -PathType Leaf) -and
            (Get-FileHash -LiteralPath $Target).Hash -eq (Get-FileHash -LiteralPath $File.FullName).Hash) {
            continue
        }
        Copy-Item -LiteralPath $File.FullName -Destination $Target -Force
    }
    Add-InstallPath $Prefix
} finally {
    [Net.ServicePointManager]::SecurityProtocol = $SecurityProtocol
    Remove-Item -LiteralPath $Temp.FullName -Recurse -Force
}

Write-Host "teuet and its runtime adapters are installed in $Prefix."
if ($Join) {
    if ($PathWasMissing) {
        Write-Host "Added $Prefix to your user PATH. Open a new PowerShell window to use teuet by name."
    }
    & (Join-Path $Prefix 'teuet.exe') join $Join
    exit $LASTEXITCODE
}
Write-Host 'Next: open PowerShell in your checkout, run teuet join, and paste your team invitation.'
