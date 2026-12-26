package cli

import (
	"bytes"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"testing"
)

func runTrialPowerShell(t *testing.T, script string) {
	t.Helper()
	shell, err := exec.LookPath("pwsh")
	if err != nil {
		shell, err = exec.LookPath("powershell")
		if err != nil {
			t.Skip("PowerShell is required to exercise the trial helpers")
		}
	}
	cmd := exec.Command(shell, "-NoProfile", "-NonInteractive", "-Command", `
		$ErrorActionPreference = 'Stop'
		$parseErrors = $null
		$trial = [Management.Automation.Language.Parser]::ParseFile(
			(Join-Path (Get-Location) '../../scripts/windows-trial.ps1'), [ref]$null, [ref]$parseErrors)
		if ($parseErrors) { throw ($parseErrors -join [Environment]::NewLine) }
		$helpers = $trial.FindAll({
			param($ast)
			$ast -is [Management.Automation.Language.FunctionDefinitionAst]
		}, $false)
		foreach ($helper in $helpers) { . ([scriptblock]::Create($helper.Extent.Text)) }
	`+script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Windows trial: %v\n%s", err, out)
	}
}

func TestWindowsTrialRuntimeReadiness(t *testing.T) {
	runTrialPowerShell(t, `
		$bin = (Get-Location).Path
		$nodeId = 'trial-node'
		$declarations = $trial.FindAll({
			param($ast)
			$ast -is [Management.Automation.Language.CommandAst] -and $ast.GetCommandName() -eq 'New-TrialRuntime'
		}, $true) | ForEach-Object { & ([scriptblock]::Create($_.Extent.Text)) }
		foreach ($name in 'fake', 'codex') {
			$runtime = $declarations | Where-Object { $_.name -eq $name }
			if ($runtime.command -ne (Join-Path $bin "teuet-runtime-$name.exe") -or
				$runtime.pool_id -ne "trial-node-$name" -or !$runtime.models[0]) {
				throw "Incomplete runtime for $name"
			}
		}

		$script:log = (New-TemporaryFile).FullName
		try {
			function Invoke-Teuet($Arguments) {
				if (($Arguments -join ' ') -ne 'node doctor --text') { throw 'Expected plain-text node doctor' }
				if ($missingModel) {
					Set-Content -LiteralPath $log 'runtime fake fail - it gets no work yet; set "models"'
					throw 'node doctor exited with code 1'
				}
			}
			$missingModel = $false
			Assert-TrialDoctor
			$missingModel = $true
			$reason = try { Assert-TrialDoctor } catch { $_.Exception.Message }
			if ($reason -notmatch 'runtime fake fail.*gets no work yet.*models') {
				throw "Expected the doctor hint, got: $reason"
			}
		} finally { Remove-Item -LiteralPath $log }
	`)
}

func TestWindowsTrialSkipsDependentSteps(t *testing.T) {
	runTrialPowerShell(t, `
		$markers = @('the worker lease', 'the trial file in the worker worktree',
			'a passing required check', 'a recorded delivery', 'the committed merge receipt')
		$names = @('take item', 'write', 'check', 'deliver', 'merge')
		$root = Join-Path ([IO.Path]::GetTempPath()) ([guid]::NewGuid().ToString())
		$null = New-Item -ItemType Directory -Path $root
		$lines = [Collections.Generic.List[string]]::new()
		$calls = [Collections.Generic.List[string]]::new()
		function New-TrialItem { 'trial-item' }
		function Wait-For($What, $Condition) {
			$calls.Add($What)
			if ($What -eq $markers[$failure]) { throw 'Injected prerequisite failure' }
		}
		try {
			for ($failure = 0; $failure -lt $markers.Count - 1; $failure++) {
				$lines.Clear()
				$calls.Clear()
				$script:stepFailure = ''
				Run-Round 'fake' 'trial.txt' $null
				if (($calls -join ',') -ne ($markers[0..$failure] -join ',')) {
					throw "Unexpected waits after failure: $calls"
				}
				$reason = "fake $($names[$failure]) failed"
				for ($i = $failure + 1; $i -lt $names.Count; $i++) {
					$expected = "SKIPPED fake $($names[$i]) (0s) - $reason"
					if ($lines[$i] -ne $expected) { throw "Expected '$expected', got '$($lines[$i])'" }
				}
			}
		} finally { Remove-Item -LiteralPath $root -Recurse }
	`)
}

func TestWindowsTrialFindsOnlyItsSleep(t *testing.T) {
	runTrialPowerShell(t, `
		function Get-CimInstance($ClassName, $Filter) {
			if ($ClassName -ne 'Win32_Process' -or $Filter -ne "Name = 'sleep.exe'") { throw 'Expected sleep process query' }
			[pscustomobject]@{CommandLine = 'sleep.exe 600.0001'; ProcessId = $PID}
			[pscustomobject]@{CommandLine = '"C:\Program Files\Git\usr\bin\sleep.exe" "600.0002"'; ProcessId = $PID}
		}
		if (Find-TrialSleep '600.000') { throw 'Matched a different trial duration' }
		$process = Find-TrialSleep '600.0002'
		try {
			if ($process.Id -ne $PID) { throw 'Missed the matching command line' }
		} finally { if ($process) { $process.Dispose() } }
	`)
}

// A Windows node works only on items that require every capability it registers for Windows.
func TestWindowsTrialItemsReachItsNode(t *testing.T) {
	script, err := os.ReadFile("../../scripts/windows-trial.ps1")
	if err != nil {
		t.Fatal(err)
	}
	call := regexp.MustCompile(`Invoke-Teuet @\('--json', 'do', ([^)]*)\)`).FindSubmatch(script)
	if call == nil {
		t.Fatal("the trial creates no item with teuet do")
	}
	var args []string
	for _, arg := range regexp.MustCompile(`'([^']*)'|\$\w+`).FindAllSubmatch(call[1], -1) {
		switch string(arg[0]) {
		case "$target":
			args = append(args, `{"repo_id":"repo-1","branch":"refs/heads/main"}`)
		case "$Check":
			args = append(args, `{"id":"trial-file","kind":"probe","required":true,"spec":"true"}`)
		default:
			args = append(args, string(arg[0]))
			if arg[1] != nil {
				args[len(args)-1] = string(arg[1])
			}
		}
	}
	p := newOperatorOptions("do")
	draft := dossierFlags(p)
	p.Bool("detach", false, "")
	p.String("runtime", "", "")
	if err := p.parse(args); err != nil {
		t.Fatal(err)
	}
	for _, capability := range registrationCapabilities(nil, "windows") {
		if !slices.Contains(*draft.capabilities, capability) {
			t.Errorf("trial items require %v, but the node takes only items with %q", *draft.capabilities, capability)
		}
	}
}

// The trial reads the state of the service from the text that node service status prints.
func TestWindowsTrialKnowsServiceStates(t *testing.T) {
	script, err := os.ReadFile("../../scripts/windows-trial.ps1")
	if err != nil {
		t.Fatal(err)
	}
	service, err := os.ReadFile("node_service_windows.go")
	if err != nil {
		t.Fatal(err)
	}
	states := regexp.MustCompile(`\$status -(?:not)?match ('[^']*')`).FindAllSubmatch(script, -1)
	if len(states) == 0 {
		t.Fatal("the trial checks no service state")
	}
	for _, state := range states {
		if !bytes.Contains(service, state[1]) {
			t.Errorf("the trial expects the service state %s, which node service status never prints", state[1])
		}
	}
}
