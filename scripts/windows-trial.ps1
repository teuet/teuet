# Run with Windows PowerShell or PowerShell 7 from a source checkout.
[CmdletBinding()]
param(
    [string]$Server,
    [string]$Invitation,
    [string]$Repository,
    [string]$KeyResult,
    [switch]$Local,
    [switch]$SkipGoTests,
    [switch]$Codex,
    [switch]$Keep
)

$ErrorActionPreference = 'Stop'
$PSNativeCommandUseErrorActionPreference = $false
if ([Environment]::OSVersion.Platform -ne 'Win32NT' -or
    [int](Get-CimInstance Win32_OperatingSystem -Property BuildNumber | Select-Object -First 1 -ExpandProperty BuildNumber) -lt 22000) {
    throw 'The native node trial runs on Windows 11 or newer.'
}

$source = Split-Path -Parent $PSScriptRoot
$tag = [guid]::NewGuid().ToString('N').Substring(0, 12)
$root = Join-Path ([IO.Path]::GetTempPath()) "teuet trial-$tag"
$homeDir = Join-Path $root 'home'
$repo = Join-Path $root 'repo'
$bin = Join-Path $root 'bin'
$teuet = Join-Path $bin 'teuet.exe'
$releaseRuntimes = 'claude', 'codex', 'agy', 'grok'
$lines = [Collections.Generic.List[string]]::new()
$children = [Collections.Generic.List[Diagnostics.Process]]::new()
$failed = $false
$sequence = 0

function Find-Application([string]$Name) {
    Get-Command $Name -CommandType Application -All -ErrorAction SilentlyContinue |
        Select-Object -First 1 -ExpandProperty Source
}

function Quote-Argument([string]$Value) {
    # Windows CRT argv removes one level of quoting and doubles slashes before a quote.
    '"' + (($Value -replace '(\\*)"', '$1$1\"') -replace '(\\+)$', '$1$1') + '"'
}

function Invoke-Native([string]$File, [string[]]$Arguments, [int]$Timeout = 120, [string]$Directory = $source, [switch]$Quiet) {
    $info = [Diagnostics.ProcessStartInfo]::new()
    $info.FileName = $File
    $info.Arguments = ($Arguments | ForEach-Object { Quote-Argument $_ }) -join ' '
    $info.WorkingDirectory = $Directory
    $info.UseShellExecute = $false
    $info.RedirectStandardOutput = $true
    $info.RedirectStandardError = $true
    $info.StandardOutputEncoding = [Text.Encoding]::UTF8
    $info.StandardErrorEncoding = [Text.Encoding]::UTF8
    $info.CreateNoWindow = $true
    $process = [Diagnostics.Process]::Start($info)
    try {
        $out = $process.StandardOutput.ReadToEndAsync()
        $err = $process.StandardError.ReadToEndAsync()
        if (!$process.WaitForExit($Timeout * 1000)) {
            $ErrorActionPreference = 'Continue'
            & taskkill.exe /PID $process.Id /T /F 2>$null | Out-Null
            throw "$(Split-Path -Leaf $File) timed out after ${Timeout}s"
        }
        if (!$Quiet) {
            if ($err.Result) { Add-Content -LiteralPath $script:log -Value $err.Result -Encoding UTF8 }
            if ($out.Result) { Add-Content -LiteralPath $script:log -Value $out.Result -Encoding UTF8 }
        }
        if ($process.ExitCode -ne 0) {
            $reason = if (!$Quiet) { ($err.Result.Trim() -split '\r?\n')[-1] }
            throw "$(Split-Path -Leaf $File) exited with code $($process.ExitCode) $reason"
        }
        if (!$Quiet) { $out.Result }
    } finally {
        $process.Dispose()
    }
}

function Invoke-Teuet([string[]]$Arguments) {
    Invoke-Native $teuet (@('--home', $homeDir) + $Arguments) -Directory $repo
}

function New-TrialRuntime([string]$Name, [string]$Model) {
    @{
        name = $Name
        command = Join-Path $bin "teuet-runtime-$Name.exe"
        pool_id = "$nodeId-$Name"
        models = @($Model)
    }
}

function Assert-TrialDoctor {
    try {
        $null = Invoke-Teuet @('node', 'doctor', '--text')
    } catch {
        $hint = Select-String -LiteralPath $script:log -SimpleMatch 'gets no work yet' -ErrorAction SilentlyContinue |
            Select-Object -First 1 -ExpandProperty Line
        if ($hint) { throw $hint }
        throw
    }
}

function Start-Child([string]$File, [string[]]$Arguments, [string]$Name) {
    $out = Join-Path $root "$Name.out.log"
    $err = Join-Path $root "$Name.err.log"
    $quoted = ($Arguments | ForEach-Object { Quote-Argument $_ }) -join ' '
    $process = Start-Process -FilePath $File -ArgumentList $quoted -WorkingDirectory $repo -NoNewWindow -PassThru `
        -RedirectStandardOutput $out -RedirectStandardError $err
    $children.Add($process)
    $process
}

function Stop-Child($Process) {
    if ($Process -and !$Process.HasExited) {
        try { $Process.Kill() } catch { if (!$Process.HasExited) { throw } }
        if (!$Process.WaitForExit(10000)) { throw "Process $($Process.Id) did not exit" }
    }
}

function New-PrivateDirectory([string]$Path) {
    $null = New-Item -ItemType Directory -Path $Path
    $sid = [Security.Principal.WindowsIdentity]::GetCurrent().User
    $acl = [Security.AccessControl.DirectorySecurity]::new()
    $acl.SetAccessRuleProtection($true, $false)
    $acl.SetAccessRule([Security.AccessControl.FileSystemAccessRule]::new($sid, 'FullControl', 'ContainerInherit,ObjectInherit', 'None', 'Allow'))
    Set-Acl -LiteralPath $Path -AclObject $acl
}

function Step([string]$Name, [scriptblock]$Body, [string]$Skip = '') {
    $script:sequence++
    $namePart = $Name -replace '[^a-zA-Z0-9]+', '-'
    $script:log = Join-Path $root "$script:sequence-$namePart.log"
    $watch = [Diagnostics.Stopwatch]::StartNew()
    $script:stepFailure = $Skip
    if ($Skip) {
        $line = "SKIPPED $Name (0s) - $Skip"
    } else {
        try {
            & $Body
            $line = 'PASSED {0} ({1:N1}s)' -f $Name, $watch.Elapsed.TotalSeconds
        } catch {
            $script:failed = $true
            $script:stepFailure = "$Name failed"
            $line = 'FAILED {0} ({1:N1}s) - {2} [log {3}]' -f $Name, $watch.Elapsed.TotalSeconds, $_.Exception.Message, $script:log
            Add-Content -LiteralPath $script:log -Value $_.Exception.Message -Encoding UTF8 -ErrorAction SilentlyContinue
            foreach ($path in @($script:log) + @(Get-ChildItem -LiteralPath $root -Filter '*.err.log' -ErrorAction SilentlyContinue | ForEach-Object FullName)) {
                if (Test-Path -LiteralPath $path) {
                    Write-Host "--- $path"
                    Get-Content -LiteralPath $path -Tail 20 -Encoding UTF8 | ForEach-Object { Write-Host $_ }
                }
            }
        }
    }
    $lines.Add($line)
    Write-Host $line
}

function Wait-For([string]$What, [scriptblock]$Condition, [int]$Seconds = 120) {
    $watch = [Diagnostics.Stopwatch]::StartNew()
    do {
        $value = & $Condition
        if ($value) { return $value }
        Start-Sleep -Milliseconds 400
    } while ($watch.Elapsed.TotalSeconds -lt $Seconds)
    throw "Timed out waiting for $What"
}

function Find-TrialSleep([string]$Duration) {
    $pattern = '\s"?' + [regex]::Escape($Duration) + '"?$'
    foreach ($row in (Get-CimInstance Win32_Process -Filter "Name = 'sleep.exe'")) {
        if ($row.CommandLine -notmatch $pattern) { continue }
        try {
            $process = [Diagnostics.Process]::GetProcessById($row.ProcessId)
            $null = $process.Handle # Keep a handle to this process even if its PID is reused.
            return $process
        } catch { if ($process) { $process.Dispose() } }
    }
}

function New-TrialItem([string]$Goal, [string]$Check, [string]$Runtime) {
    $target = @{repo_id = $Repository; branch = 'refs/heads/main'} | ConvertTo-Json -Compress
    $events = Invoke-Teuet @('--json', 'do', '--detach', '--kr', $KeyResult, '--goal', $Goal, '--repo-target', $target, '--runtime', $Runtime, '--capability', 'windows', '--check', $Check)
    foreach ($line in ($events -split '\r?\n')) {
        if (!$line) { continue }
        $event = ConvertFrom-Json $line
        if ($event.event -eq 'created') { return $event.data.id }
    }
    throw 'The server did not return a created item.'
}

function Get-TrialItem([string]$Id) {
    Invoke-Teuet @('--json', 'dossier', 'show', $Id) | ConvertFrom-Json
}

function Run-Round([string]$Runtime, [string]$File, $Node) {
    $check = @{id = 'trial-file'; kind = 'probe'; required = $true; spec = "tr -d '\r' < $File | grep -Fx 'Windows trial'"} | ConvertTo-Json -Compress
    Step "$Runtime take item" {
        $script:item = New-TrialItem "Write one line containing Windows trial in $File and commit only that file as Trial Worker with email trial@example.invalid." $check $Runtime
        $null = Wait-For 'the worker lease' {
            if ($Node.HasExited) { throw "Node exited with code $($Node.ExitCode)" }
            (Get-TrialItem $script:item).runs | Where-Object {
                $_.role -eq 'worker' -and $_.node_id -eq $script:nodeId -and $_.runtime -eq $Runtime -and $_.leased_at
            } | Select-Object -First 1
        }
    } $script:stepFailure
    Step "$Runtime write" {
        $null = Wait-For 'the trial file in the worker worktree' {
            if ($Node.HasExited) { throw "Node exited with code $($Node.ExitCode)" }
            $worker = (Get-TrialItem $script:item).runs | Where-Object { $_.role -eq 'worker' -and $_.node_id -eq $script:nodeId } | Select-Object -Last 1
            if ($worker.error_message) { throw $worker.error_message }
            if ($worker.worktree_path) {
                $path = Join-Path $worker.worktree_path $File
                if (Test-Path -LiteralPath $path) { (Get-Content -LiteralPath $path -Raw).Trim() -eq 'Windows trial' }
            }
        }
    } $script:stepFailure
    Step "$Runtime check" {
        $null = Wait-For 'a passing required check' {
            (Get-TrialItem $script:item).probe_results | Where-Object { $_.check_id -eq 'trial-file' -and $_.result -eq 'pass' } | Select-Object -First 1
        }
    } $script:stepFailure
    Step "$Runtime deliver" {
        $null = Wait-For 'a recorded delivery' { (Get-TrialItem $script:item).deliveries -gt 0 }
    } $script:stepFailure
    Step "$Runtime merge" {
        $null = Wait-For 'the committed merge receipt' {
            (Get-TrialItem $script:item).side_effects | Where-Object { $_.action -eq 'merge' -and $_.state -eq 'committed' } | Select-Object -First 1
        }
        $text = Invoke-Native $script:git @('-C', $repo, 'show', "main:$File")
        if ($text.Trim() -ne 'Windows trial') { throw "Merged $File has unexpected content" }
    } $script:stepFailure
}

function Start-Node([string]$Name) {
    Start-Child $teuet @('--home', $homeDir, 'node', 'run', '--heartbeat-interval', '500ms', '--poll-interval', '200ms') $Name
}

$settings = @{}
foreach ($key in @('PATH', 'GIT_CONFIG_GLOBAL', 'GIT_CONFIG_NOSYSTEM', 'GIT_AUTHOR_DATE', 'GIT_COMMITTER_DATE', 'CGO_ENABLED',
        'TEMP', 'TMP', 'GOCACHE', 'GOMODCACHE', 'TEUET_FAKE_SCRIPT', 'TEUET_TRIAL_SLEEP', 'CODEX_HOME', 'TEUET_CODEX_BIN')) {
    $settings[$key] = [Environment]::GetEnvironmentVariable($key, 'Process')
}

Push-Location $source
try {
    $ready = $false
    Step 'create private trial directory' {
        New-PrivateDirectory $root
        $null = New-Item -ItemType Directory -Path $homeDir, $repo, $bin
        $env:TEMP = $env:TMP = $root
        $script:ready = $true
    }
    $env:GIT_CONFIG_GLOBAL = Join-Path $root 'gitconfig'
    $env:GIT_CONFIG_NOSYSTEM = '1'
    $env:CGO_ENABLED = '0'
    if (!$Local) {
        $env:GOCACHE = Join-Path $root 'go-cache'
        $env:GOMODCACHE = Join-Path $root 'go-modules'
    }
    $built = $false
    Step 'build node and runtime adapters' {
        $script:git = Find-Application git.exe
        if (!$script:git) { throw 'Git for Windows is required on PATH.' }
        $gitRoot = Split-Path -Parent $script:git
        $gitBin = $null
        for ($i = 0; $i -lt 3 -and $gitRoot; $i++) {
            $candidate = Join-Path $gitRoot 'bin'
            if (Test-Path -LiteralPath (Join-Path $candidate 'sh.exe') -PathType Leaf) {
                $gitBin = $candidate
                break
            }
            $gitRoot = Split-Path -Parent $gitRoot
        }
        if (!$gitBin) { throw 'Git for Windows with its bin/sh.exe is required.' }
        $env:PATH = "$bin;$gitBin;$env:PATH"
        $script:go = Find-Application go.exe
        if (!$script:go) {
            $goVersion = Select-String -LiteralPath go.mod -Pattern '^go (\S+)$' | Select-Object -First 1
            if (!$goVersion) { throw 'The checkout does not declare a Go version in go.mod.' }
            $version = 'go' + $goVersion.Matches[0].Groups[1].Value
            $arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
            $zip = "$version.windows-$arch.zip"
            $catalog = Invoke-RestMethod 'https://go.dev/dl/?mode=json&include=all'
            $release = $catalog |
                Where-Object version -EQ $version | ForEach-Object files |
                Where-Object filename -EQ $zip | Select-Object -First 1
            if (!$release) { throw "The Go download catalog has no $zip" }
            $download = Join-Path $root $zip
            Invoke-WebRequest -UseBasicParsing -Uri "https://go.dev/dl/$zip" -OutFile $download
            if ((Get-FileHash -LiteralPath $download -Algorithm SHA256).Hash -ne $release.sha256) { throw 'Go download checksum mismatch.' }
            Expand-Archive -LiteralPath $download -DestinationPath $root
            $script:go = Join-Path $root 'go/bin/go.exe'
        }
        $env:PATH = "$(Split-Path -Parent $script:go);$env:PATH"
        $null = Invoke-Native $script:go @('build', '-o', $teuet, './cmd/teuet') 600
        foreach ($runtime in (@('fake') + $releaseRuntimes)) {
            $null = Invoke-Native $script:go @('build', '-o', (Join-Path $bin "teuet-runtime-$runtime.exe"), "./plugins/runtime/$runtime") 300
        }
        $script:built = $true
    } $(if (!$script:ready) { 'private directory setup failed' })
    $repoReady = $false
    Step 'create isolated repository' {
        $null = Invoke-Native $script:git @('init', '-q', '--object-format=sha1', '-b', 'main', $repo)
        $null = Invoke-Native $script:git @('-C', $repo, 'config', 'user.name', 'Trial Worker')
        $null = Invoke-Native $script:git @('-C', $repo, 'config', 'user.email', 'trial@example.invalid')
        $null = Invoke-Native $script:git @('-C', $repo, 'config', 'core.longpaths', 'true')
        $env:GIT_AUTHOR_DATE = $env:GIT_COMMITTER_DATE = '2000-01-01T00:00:00Z'
        try { $null = Invoke-Native $script:git @('-C', $repo, 'commit', '-q', '--allow-empty', '-m', 'Trial base') }
        finally {
            [Environment]::SetEnvironmentVariable('GIT_AUTHOR_DATE', $settings.GIT_AUTHOR_DATE, 'Process')
            [Environment]::SetEnvironmentVariable('GIT_COMMITTER_DATE', $settings.GIT_COMMITTER_DATE, 'Process')
        }
        if (!$Local -and $Server) {
            $null = Invoke-Native $script:git @('-C', $repo, 'remote', 'add', 'origin', "https://example.invalid/windows-trial/$(([uri]$Server).Port)")
        }
        $script:repoReady = $true
    } $(if (!$script:git) { 'Git unavailable' })

    $serviceInstalled = $false
    if ($Local) {
        Step 'local shell check, fake runtime and process cleanup' {
            $null = Invoke-Native $script:go @('test', './internal/plugin', './plugins/runtime/fake', '-run',
                '^(TestWindowsJobTree|TestCommandVerifier|TestFakeAdapterBinaryEndToEnd)$', '-count=1') 300
        } $(if ($SkipGoTests) { 'Go tests run in the Windows gate' } elseif (!$script:built) { 'build failed' })
        Step 'local worktree, protected merge, rollback and node doctor' {
            $null = Invoke-Native $script:go @('test', './internal/nodeagent', './internal/cli', './internal/cas', './internal/merge', '-run',
                '^(TestWindowsWorktreePreservesLFModeAndLongPaths|TestUpgradeKeepsRollbackWhenTargetInstalled|TestWindowsUpgradeRunningImages|TestNodeDoctorWindowsGitShell|TestWindowsLocalArtifactACLAndLongPath|TestUpdateProtectedRefWithCheckedOutBranch)$', '-count=1') 300
        } $(if ($SkipGoTests) { 'Go tests run in the Windows gate' } elseif (!$script:built) { 'build failed' })
        Step 'query isolated node service' {
            $status = Invoke-Teuet @('node', 'service', 'status')
            if ($status -notmatch 'not installed') { throw 'The isolated service name is already registered.' }
        } $(if (!$script:built -or !$script:repoReady) { 'node or repository setup failed' })
        Step 'local scheduled task and release ZIP installer' {
            $null = Invoke-Native $script:go @('test', './internal/cli', '-run',
                '^(TestWindowsScheduledTaskLifecycle|TestWindowsInstallScript)$', '-count=1') 300
        } $(if ($SkipGoTests) { 'Go tests run in the Windows gate' } elseif (!$script:built) { 'build failed' } elseif ($env:TEUET_CI_WINDOWS_TASK -ne '1') { 'scheduled task and installer tests run only in Windows CI' })
        foreach ($name in 'join and connected doctor', 'take, write, check, deliver and merge an item on the server',
            'start and remove the joined node service', 'interrupt a leased run and attach',
            'download and verify an upgrade against the joined home', 'optional real Codex round') {
            Step $name {} '-Local has no server or invitation'
        }
    } else {
        $doctorPassed = $false
        $nodeId = "windows-trial-$tag"
        $invitePath = Join-Path $root 'invite'
        $env:TEUET_FAKE_SCRIPT = Join-Path $root 'agent.sh'
        # Put the trial tag in sleep.exe's argv as a fractional part of 600 seconds.
        $env:TEUET_TRIAL_SLEEP = '600.' + [Convert]::ToInt64($tag, 16).ToString('D15')
        Step 'join' {
            if (!$Server -or !$Invitation -or !$Repository -or !$KeyResult) { throw 'Pass the options printed by scripts/windows-trial-server.sh.' }
            [IO.File]::WriteAllText($invitePath, $Invitation)
            $agent = [IO.File]::ReadAllText((Join-Path $PSScriptRoot 'windows-trial-agent.sh'))
            [IO.File]::WriteAllText($env:TEUET_FAKE_SCRIPT, $agent.Replace("`r`n", "`n"))
            $runtime = New-TrialRuntime 'fake' 'fake-model' | ConvertTo-Json -Compress
            $null = Invoke-Teuet @('join', $Server, '--no-service', '--member', 'trial', '--node', $nodeId,
                '--token-file', $invitePath, '--install-hooks', '--repo', "$Repository=$repo", '--runtime', $runtime)
            Remove-Item -LiteralPath $invitePath
        } $(if (!$script:built -or !$script:repoReady) { 'node or repository setup failed' })
        $node = $null
        Step 'doctor' {
            Assert-TrialDoctor
            $script:doctorPassed = $true
        } $script:stepFailure
        Step 'install and start isolated node service' {
            $script:serviceInstalled = $true
            $null = Invoke-Teuet @('node', 'service', 'install')
            $status = Invoke-Teuet @('node', 'service', 'status')
            if ($status -match 'not installed') { throw 'The isolated scheduled task was not registered.' }
            $null = Wait-For 'the scheduled node process' {
                Get-CimInstance Win32_Process -Filter "Name = 'teuet.exe'" |
                    Where-Object { $_.CommandLine -like "*$tag*" } | Select-Object -First 1
            } 20
        } $script:stepFailure
        Step 'remove isolated node service' {
            $null = Invoke-Teuet @('node', 'service', 'uninstall')
            $status = Invoke-Teuet @('node', 'service', 'status')
            if ($status -notmatch 'not installed') { throw 'The isolated scheduled task is still registered.' }
            $script:serviceInstalled = $false
        } $(if (!$script:serviceInstalled) { 'service installation was not attempted' })
        Step 'start fake node' { $script:node = Start-Node 'fake-node' } $(if (!$script:doctorPassed) { 'doctor did not pass' } elseif ($script:serviceInstalled) { 'service removal failed' })
        Run-Round 'fake' 'trial.txt' $script:node

        $interrupt = $null
        $sleeper = $null
        Step 'start a leased run with a live sleep process' {
            $check = '{"id":"interrupt","kind":"probe","required":true,"spec":"false"}'
            $script:interrupt = New-TrialItem 'WINDOWS_TRIAL_INTERRUPT: wait for cancellation.' $check 'fake'
            $script:interruptRun = Wait-For 'the running trial sleep process' {
                if ($script:node.HasExited) { throw "Node exited with code $($script:node.ExitCode)" }
                $worker = (Get-TrialItem $script:interrupt).runs | Where-Object {
                    $_.role -eq 'worker' -and $_.node_id -eq $nodeId -and $_.leased_at -and !$_.ended_at
                } | Select-Object -First 1
                if (!$worker) { return }
                $script:sleeper = Find-TrialSleep $env:TEUET_TRIAL_SLEEP
                if ($script:sleeper) { return $worker }
            }
        } $(if (!$script:node) { $script:stepFailure })
        Step 'attach to the active run' {
            $attach = Start-Child $teuet @('--home', $homeDir, 'node', 'attach', $script:interruptRun.id) 'attach'
            try {
                $null = Wait-For 'a line from node attach' {
                    if ($attach.HasExited) { throw "Attach exited with code $($attach.ExitCode)" }
                    Select-String -LiteralPath (Join-Path $root 'attach.out.log') -SimpleMatch 'Trial worker waiting for cancellation'
                } 15
            } finally { Stop-Child $attach }
        } $script:stepFailure
        Step 'kill node and verify the run left no process' {
            Stop-Child $script:node
            if (!$script:sleeper.WaitForExit(10000)) { throw "Trial sleep process ($($script:sleeper.Id)) survived" }
        } $(if (!$script:sleeper) { $script:stepFailure })
        $interruptCancelled = !$script:interrupt
        Step 'cancel the interrupted item' {
            $null = Invoke-Teuet @('steer', $script:interrupt, '--scope', 'cancel')
            $script:interruptCancelled = $true
        } $(if (!$script:interrupt) { 'no interrupt item was created' })

        $upgraded = $false
        Step 'download, check and install upgrade' {
            Stop-Child $script:node
            $script:previousHash = (Get-FileHash -LiteralPath $teuet).Hash
            $version = 'v0.0.1'
            $releaseRoot = Join-Path $root 'release'
            $releaseDir = Join-Path $releaseRoot $version
            $stage = Join-Path $root 'stage'
            $null = New-Item -ItemType Directory -Path $releaseDir, $stage
            $null = Invoke-Native $script:go @('build', '-ldflags', "-X github.com/teuet/teuet/internal/cli.Version=$version",
                '-o', (Join-Path $stage 'teuet.exe'), './cmd/teuet') 600
            $arch = (Invoke-Native $script:go @('env', 'GOARCH')).Trim()
            $asset = "teuet-$version-windows-$arch.tar.gz"
            $archive = Join-Path $releaseDir $asset
            $tar = Find-Application tar.exe
            if (!$tar) { throw 'The Windows tar.exe is required to pack the upgrade.' }
            $adapters = foreach ($runtime in $releaseRuntimes) {
                $name = "teuet-runtime-$runtime.exe"
                Copy-Item -LiteralPath (Join-Path $bin $name) -Destination $stage
                $name
            }
            $null = Invoke-Native $tar (@('-czf', $archive, '-C', $stage, 'teuet.exe') + $adapters)
            $hash = (Get-FileHash -LiteralPath $archive).Hash.ToLowerInvariant()
            [IO.File]::WriteAllText((Join-Path $releaseDir 'SHA256SUMS'), "$hash  $asset`n")
            $releaseServer = Join-Path $bin 'release-server.exe'
            $address = Join-Path $root 'release-address'
            $null = Invoke-Native $script:go @('build', '-o', $releaseServer, './scripts/windows-trial-release') 300
            $release = Start-Child $releaseServer @($releaseRoot, $address) 'release'
            $url = Wait-For 'the temporary release server' {
                if ($release.HasExited) { throw "Release server exited with code $($release.ExitCode)" }
                if (Test-Path -LiteralPath $address) { Get-Content -LiteralPath $address -Raw }
            } 10
            $null = Invoke-Teuet @('node', 'upgrade', '--to', $version, '--release-url', $url)
            $script:upgraded = $true
            $text = Invoke-Teuet @('version')
            if ($text -notmatch '\bv0\.0\.1\b') { throw 'The installed binary did not report the candidate version.' }
        } $(if (!$script:doctorPassed) { 'doctor did not pass' } elseif ($script:serviceInstalled) { 'service removal failed' })
        Step 'roll back and verify original binary' {
            $null = Invoke-Teuet @('node', 'upgrade', '--rollback')
            if ((Get-FileHash -LiteralPath $teuet).Hash -ne $script:previousHash) { throw 'The executable hash differs after rollback.' }
        } $(if (!$script:upgraded) { $script:stepFailure })

        if ($Codex) {
            Step 'start Codex 0.180.0 round' {
                $cli = Find-Application codex.exe
                if (!$cli) {
                    # The npm shim installs the native CLI under its package directory.
                    $shim = Find-Application codex.cmd
                    if ($shim) {
                        $packages = Join-Path (Split-Path -Parent $shim) 'node_modules/@openai'
                        $arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'x64' }
                        $cli = @('codex', "codex-win32-$arch") | ForEach-Object {
                            Get-ChildItem -LiteralPath (Join-Path $packages $_) -Filter codex.exe -Recurse -File -ErrorAction SilentlyContinue
                        } |
                            Select-Object -First 1 -ExpandProperty FullName
                    }
                }
                if (!$cli) { throw 'Install the Codex CLI 0.180.0 and put it on PATH.' }
                $old = $settings.CODEX_HOME
                if (!$old) { $old = Join-Path $env:USERPROFILE '.codex' }
                $script:codexHome = Join-Path ([Environment]::GetFolderPath('LocalApplicationData')) "teuet-trial-codex-$tag"
                New-PrivateDirectory $script:codexHome
                $env:CODEX_HOME = $script:codexHome
                $ver = Invoke-Native $cli @('--version')
                if ($ver -notmatch '\b0\.180\.0\s*$') { throw "Expected Codex CLI 0.180.0, found $ver" }
                $auth = Join-Path $old 'auth.json'
                if (Test-Path -LiteralPath $auth) { Copy-Item -LiteralPath $auth -Destination $env:CODEX_HOME }
                [IO.File]::WriteAllText((Join-Path $env:CODEX_HOME 'config.toml'), 'cli_auth_credentials_store = "file"')
                $env:TEUET_CODEX_BIN = $cli
                Invoke-Native $cli @('login', 'status') -Quiet
                $configPath = Join-Path $homeDir 'node.json'
                $config = Get-Content -LiteralPath $configPath -Raw | ConvertFrom-Json
                $config.runtimes = @(New-TrialRuntime 'codex' 'gpt-6.2-sol')
                [IO.File]::WriteAllText($configPath, ($config | ConvertTo-Json -Depth 32))
                Assert-TrialDoctor
                $script:codexNode = Start-Node 'codex-node'
            } $(if (!$script:interruptCancelled) { 'interrupt item cancellation failed' } else { $script:stepFailure })
            Run-Round 'codex' 'codex-trial.txt' $script:codexNode
        } else {
            Step 'optional real Codex round' {} '-Codex was omitted'
        }
    }
} finally {
    Step 'cleanup' {
        $cleanupErrors = @()
        foreach ($process in $children) {
            try { Stop-Child $process } catch { $cleanupErrors += $_.Exception.Message } finally { $process.Dispose() }
        }
        if ($script:serviceInstalled) {
            try { $null = Invoke-Teuet @('node', 'service', 'uninstall') } catch { $cleanupErrors += $_.Exception.Message }
        }
        try {
            if ($script:interrupt -and !$script:sleeper) { $script:sleeper = Find-TrialSleep $env:TEUET_TRIAL_SLEEP }
            Stop-Child $script:sleeper
        } catch { $cleanupErrors += $_.Exception.Message } finally {
            if ($script:sleeper) { $script:sleeper.Dispose() }
        }
        foreach ($path in @((Join-Path $root 'invite'), $script:codexHome)) {
            try {
                if ($path -and (Test-Path -LiteralPath $path)) { Remove-Item -LiteralPath $path -Recurse -Force }
            } catch { $cleanupErrors += $_.Exception.Message }
        }
        if (!$Keep) {
            try {
                if (Test-Path -LiteralPath $root) { Remove-Item -LiteralPath $root -Recurse -Force }
            } catch { $cleanupErrors += $_.Exception.Message }
        }
        if ($cleanupErrors) { throw ($cleanupErrors -join ', ') }
    }
    foreach ($key in $settings.Keys) { [Environment]::SetEnvironmentVariable($key, $settings[$key], 'Process') }
    Pop-Location
}
$footer = if ($Keep) { "Files kept at $root" } else { 'Step logs were printed on failure.' }
$summary = (@("Windows node trial $tag") + $lines.ToArray() + @($footer)) -join [Environment]::NewLine
Write-Host "`n$summary"
if ($env:GITHUB_STEP_SUMMARY) { Add-Content -LiteralPath $env:GITHUB_STEP_SUMMARY -Value "````text`n$summary`n````" -Encoding UTF8 }
if ($failed) { exit 1 }
exit 0
