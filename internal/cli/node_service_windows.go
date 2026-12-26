package cli

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const taskSchedulerScript = `
$ErrorActionPreference = 'Stop'
$scheduler = New-Object -ComObject Schedule.Service
$scheduler.Connect()
$folder = $scheduler.GetFolder('\')
$name = $env:TEUET_TASK_NAME
$task = $null
try { $task = $folder.GetTask($name) }
catch {
    $fault = $_.Exception
    while ($null -ne $fault.InnerException) { $fault = $fault.InnerException }
    if ($fault.HResult -ne -2147024894) { throw }
}
switch ($env:TEUET_TASK_ACTION) {
    'status' {
        if ($null -eq $task) { 'not installed' }
        else { @('unknown', 'disabled', 'queued', 'ready', 'running')[[int]$task.State] }
    }
    'drain' {
        if ($null -eq $task) { return }
        $task.Enabled = $false
        $deadline = [DateTime]::UtcNow.AddMinutes(80)
        while ($task.GetInstances(0).Count -gt 0) {
            if ([DateTime]::UtcNow -ge $deadline) { throw 'timed out waiting for the node to drain' }
            Start-Sleep -Milliseconds 250
        }
        $folder.DeleteTask($name, 0)
    }
    'install' {
        $xml = [IO.File]::ReadAllText($env:TEUET_TASK_XML)
        $task = $folder.RegisterTask($name, $xml, 6, $env:TEUET_TASK_USER, $null, 3, $null)
        $null = $task.Run($null)
    }
}
`

const taskWorkerScript = `
$ErrorActionPreference = 'Stop'
$env:PATH = @PATH@
$env:TEUET_SERVICE_STOP = @STOP@
$psi = New-Object Diagnostics.ProcessStartInfo
$psi.FileName = @EXECUTABLE@
$psi.Arguments = @ARGUMENTS@
$psi.CreateNoWindow = $true
$psi.UseShellExecute = $false
$p = [Diagnostics.Process]::Start($psi)
$p.WaitForExit()
$code = $p.ExitCode
if ($code -eq 0) {
    # Auto-upgrade starts its successor before the first worker exits. Keep
    # this task alive for that successor and any subsequent replacements.
    $handover = $false
    while ($true) {
        try {
            $file = [IO.File]::Open($env:TEUET_SERVICE_STOP + '.running', 'OpenOrCreate', 'ReadWrite', 'None')
            $file.Dispose()
            break
        } catch [IO.IOException] {
            if (($_.Exception.HResult -band 0xffff) -ne 32) { throw }
            $handover = $true
            Start-Sleep -Milliseconds 250
        }
    }
    if ($handover -and -not [IO.File]::Exists($env:TEUET_SERVICE_STOP)) { $code = 1 }
}
exit $code
`

func encodePowerShell(s string) string {
	return base64.StdEncoding.EncodeToString(utf16Bytes(s))
}

func utf16Bytes(s string) []byte {
	words := syscall.StringToUTF16(s)
	raw := make([]byte, 2*(len(words)-1))
	for i, word := range words[:len(words)-1] {
		binary.LittleEndian.PutUint16(raw[2*i:], word)
	}
	return raw
}

func quotePowerShell(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }

func renderTaskWorker(spec serviceSpec, powershell string) []byte {
	worker := strings.NewReplacer(
		"@PATH@", quotePowerShell(spec.Path),
		"@STOP@", quotePowerShell(spec.LogPath+".stop"),
		"@EXECUTABLE@", quotePowerShell(spec.Args[0]),
		"@ARGUMENTS@", quotePowerShell(windows.ComposeCommandLine(spec.Args[1:])),
	).Replace(taskWorkerScript)
	cmd := windows.ComposeCommandLine([]string{powershell, "-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", encodePowerShell(worker)})
	vbs := "On Error Resume Next\r\n" +
		"code = CreateObject(\"WScript.Shell\").Run(\"" + strings.ReplaceAll(cmd, `"`, `""`) + "\", 0, True)\r\n" +
		"If Err.Number <> 0 Then WScript.Quit 1\r\nWScript.Quit code\r\n"
	return append([]byte{0xff, 0xfe}, utf16Bytes(vbs)...)
}

func renderWindowsTask(spec serviceSpec, sid, script, wscript string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>%s</Description></RegistrationInfo>
  <Triggers><LogonTrigger><Enabled>true</Enabled><UserId>%s</UserId></LogonTrigger></Triggers>
  <Principals><Principal id="Owner"><UserId>%s</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>false</AllowHardTerminate>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Hidden>true</Hidden>
    <RestartOnFailure><Interval>PT1M</Interval><Count>255</Count></RestartOnFailure>
  </Settings>
  <Actions Context="Owner"><Exec><Command>%s</Command><Arguments>%s</Arguments></Exec></Actions>
</Task>
`, xmlEscape(spec.Description), sid, sid, xmlEscape(wscript), xmlEscape(windows.ComposeCommandLine([]string{"//B", "//NoLogo", script})))
}

func runPlatformService(cfg nodeServiceConfig, spec serviceSpec, stdout io.Writer) error {
	if err := nodeOptionsSupported(cfg.HostL3, false); err != nil {
		return err
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	powershell := filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe")
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	dir := filepath.Dir(spec.LogPath)
	xml := filepath.Join(dir, spec.Name+".xml")
	script := filepath.Join(dir, spec.Name+".vbs")
	stop := spec.LogPath + ".stop"
	sid := user.User.Sid.String()
	taskCommand := func(action string) (string, error) {
		timeout := 30 * time.Second
		if action == "drain" {
			timeout = serviceStopTimeout + time.Minute
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, powershell, "-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", encodePowerShell(taskSchedulerScript))
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
		cmd.Env = append(os.Environ(), "TEUET_TASK_NAME="+spec.Name, "TEUET_TASK_ACTION="+action, "TEUET_TASK_USER="+sid, "TEUET_TASK_XML="+xml)
		out, err := cmd.CombinedOutput()
		if ctx.Err() != nil {
			return "", fmt.Errorf("Task Scheduler %s: %w", action, ctx.Err())
		}
		if err != nil {
			return "", fmt.Errorf("Task Scheduler %s: %w: %s", action, err, strings.TrimSpace(string(out)))
		}
		return strings.TrimSpace(string(out)), nil
	}
	state, err := taskCommand("status")
	if err != nil {
		if cfg.Action == "status" {
			fmt.Fprintf(stdout, "%s: unknown\n", spec.Name)
		}
		return err
	}
	switch cfg.Action {
	case "status":
		fmt.Fprintf(stdout, "%s: %s\nlog: %s\n", spec.Name, state, spec.LogPath)
		return nil
	case "ensure":
		if state == "running" || state == "queued" {
			return nil
		}
	}
	if err := ensurePrivateDir(dir); err != nil {
		return err
	}
	lock, err := acquireWriter(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		return err
	}
	if _, err := taskCommand("drain"); err != nil {
		return err
	}
	if cfg.Action == "uninstall" {
		fmt.Fprintf(stdout, "uninstalled %s\n", spec.Name)
		return nil
	}
	if err := writeAtomicFile(script, renderTaskWorker(spec, powershell), false); err != nil {
		return err
	}
	if err := writeAtomicFile(xml, []byte(renderWindowsTask(spec, sid, script, filepath.Join(system, "wscript.exe"))), false); err != nil {
		return err
	}
	if err := os.Remove(stop); err != nil {
		return err
	}
	if _, err := taskCommand("install"); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "installed and started %s\n", spec.Name)
	return nil
}
