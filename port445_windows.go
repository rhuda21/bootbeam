//go:build windows

package main

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"time"
)

// The SMB server stack is a dependency chain:
//
//	srvnet <- srv2 <- LanmanServer
//	                  <- srv        (only when SMB1 is installed)
//
// Browser can also block on the server stack. To release TCP 445 the services
// have to be stopped in dependent-first order, and each one must reach Stopped
// before the next stop is requested. sc.exe only sends the stop request and
// returns immediately; asking it to stop the next service while a dependent is
// still STOP_PENDING fails with error 1051 (ERROR_DEPENDENT_SERVICES_RUNNING).
// Repeating that while restarting the services is what used to leave the
// drivers wedged in STOP_PENDING.
//
// Browser is a dependent of the Server service, so it must be stopped first.
// On some Windows 11 builds the Computer Browser service stays STOP_PENDING.
// Bootbeam never ends its service host process and never touches the bowser
// driver: if Browser does not stop, the script reports that Windows needs a
// restart instead of forcing anything.
//
// Only sc.exe with exact service names is used, and service state is read
// through CIM (Win32_Service / Win32_SystemDriver). "net stop Browser /yes"
// must never be used here: net.exe also matches display names, and the bowser
// file-system driver (the SMB client browser driver) is displayed as "Browser".
// Stopping it tears down an in-use driver and bugchecks Windows with 0xD4
// (bowser.sys), taking LanmanWorkstation and RDP with it. PowerShell's
// Get-Service -Name Browser has the same display-name ambiguity; it reports
// the bowser driver as "Running" while the real Browser service is stopping.
const smbStopPendingMarker = "BOOTBEAM_STILL_STOPPING"

const smbStopScript = `
$ErrorActionPreference = 'Stop'
function Get-SvcState([string]$name) {
  $q = "Name='" + $name + "'"
  $s = Get-CimInstance -ClassName Win32_Service -Filter $q -ErrorAction Stop
  if ($null -eq $s) {
    $s = Get-CimInstance -ClassName Win32_SystemDriver -Filter $q -ErrorAction Stop
  }
  if ($null -eq $s) { return 'Missing' }
  return (([string]$s.State) -replace ' ', '')
}
function Wait-SvcState([string]$name, [string]$want, [int]$seconds) {
  $end = (Get-Date).AddSeconds($seconds)
  while ($true) {
    if ((Get-SvcState $name) -eq $want) { return $true }
    if ((Get-Date) -ge $end) { return $false }
    Start-Sleep -Milliseconds 400
  }
}
function Invoke-ScStop([string]$name) {
  $ErrorActionPreference = 'Continue'
  try {
    $null = & sc.exe stop $name 2>&1
    $code = $LASTEXITCODE
  } finally {
    $ErrorActionPreference = 'Stop'
  }
  if ($code -ne 0 -and $code -ne 1061 -and $code -ne 1062) { throw "could not stop $name (sc.exe exit code $code)" }
}
function Stop-BrowserService {
  $st = Get-SvcState 'Browser'
  if ($st -eq 'Stopped' -or $st -eq 'Missing') { return }
  if ($st -eq 'StopPending') {
    if (Wait-SvcState 'Browser' 'Stopped' 15) { return }
    throw "the Computer Browser service is still stopping; restart Windows to free port 445"
  }
  Invoke-ScStop 'Browser'
  if (Wait-SvcState 'Browser' 'Stopped' 50) { return }
  throw "the Computer Browser service did not stop; restart Windows to free port 445"
}
function Stop-SmbService([string]$name, [int]$seconds) {
  $st = Get-SvcState $name
  if ($st -eq 'Stopped' -or $st -eq 'Missing') { return }
  if ($st -eq 'StopPending') {
    if (-not (Wait-SvcState $name 'Stopped' $seconds)) { throw "$name is still stopping" }
    return
  }
  Invoke-ScStop $name
  if (-not (Wait-SvcState $name 'Stopped' $seconds)) { throw "$name did not stop in time" }
}
function Start-SmbService([string]$name, [int]$seconds) {
  if ((Get-SvcState $name) -ne 'Stopped') { return $null }
  $ErrorActionPreference = 'Continue'
  try {
    $null = & sc.exe start $name 2>&1
    $code = $LASTEXITCODE
  } finally {
    $ErrorActionPreference = 'Stop'
  }
  if ($code -ne 0 -and $code -ne 1056) { return "${name}: sc.exe start exit code $code" }
  if (-not (Wait-SvcState $name 'Running' $seconds)) { return "$name did not reach Running" }
  return $null
}

$names = @('Browser','LanmanServer','srv','srv2','srvnet')
$wasRunning = @{}
foreach ($n in $names) {
  $st = Get-SvcState $n
  $wasRunning[$n] = ($st -eq 'Running' -or $st -eq 'StopPending')
}
try {
  Stop-BrowserService
  Stop-SmbService 'LanmanServer' 60
  Stop-SmbService 'srv' 60
  Stop-SmbService 'srv2' 45
  Stop-SmbService 'srvnet' 45
} catch {
  $err = $_.Exception.Message
  $pending = @()
  foreach ($n in $names) {
    if ((Get-SvcState $n) -eq 'StopPending') { $pending += $n }
  }
  if ($pending.Count -gt 0) {
    Write-Output "BOOTBEAM_STILL_STOPPING could not stop Windows file sharing: $err. Still stopping: $($pending -join ', '); wait a minute and try again, or restart Windows if the services stay stuck."
    exit 1
  }
  $fail = @()
  foreach ($n in @('srvnet','srv2','srv','LanmanServer')) {
    if ($wasRunning[$n]) {
      $r = Start-SmbService $n 30
      if ($r) { $fail += $r }
    }
  }
  if ($wasRunning['Browser']) { $null = Start-SmbService 'Browser' 15 }
  if ($fail.Count -gt 0) {
    Write-Output "could not stop Windows file sharing: $err; restoring it failed: $($fail -join '; '). Restart Windows to restore file sharing."
    exit 1
  }
  Write-Output "could not stop Windows file sharing: $err (previous state restored)"
  exit 1
}
'ok'
`

// errSMBStopPending reports that Windows is still finishing a stop request.
// Restarting the stack while the SCM is still stopping it would only make
// things worse, so the caller must not touch shares or services until it
// settles.
var errSMBStopPending = errors.New("Windows is still stopping its file-sharing services")

const smbStartScript = `
$ErrorActionPreference = 'Stop'
function Get-SvcState([string]$name) {
  $q = "Name='" + $name + "'"
  $s = Get-CimInstance -ClassName Win32_Service -Filter $q -ErrorAction Stop
  if ($null -eq $s) {
    $s = Get-CimInstance -ClassName Win32_SystemDriver -Filter $q -ErrorAction Stop
  }
  if ($null -eq $s) { return 'Missing' }
  return (([string]$s.State) -replace ' ', '')
}
function Wait-SvcState([string]$name, [string]$want, [int]$seconds) {
  $end = (Get-Date).AddSeconds($seconds)
  while ($true) {
    if ((Get-SvcState $name) -eq $want) { return $true }
    if ((Get-Date) -ge $end) { return $false }
    Start-Sleep -Milliseconds 400
  }
}
function Start-SmbService([string]$name, [int]$seconds) {
  $ErrorActionPreference = 'Continue'
  try {
    $null = & sc.exe start $name 2>&1
    $code = $LASTEXITCODE
  } finally {
    $ErrorActionPreference = 'Stop'
  }
  if ($code -ne 0 -and $code -ne 1056) { throw "could not start ${name} (sc.exe exit code $code)" }
  if (-not (Wait-SvcState $name 'Running' $seconds)) { throw "$name did not start" }
}
try {
  $deadline = (Get-Date).AddSeconds(90)
  while ($true) {
    $pending = @()
    foreach ($n in @('Browser','LanmanServer','srv','srv2','srvnet')) {
      if ((Get-SvcState $n) -eq 'StopPending') { $pending += $n }
    }
    if ($pending.Count -eq 0) { break }
    if ((Get-Date) -ge $deadline) {
      throw "Windows file sharing is still stopping ($($pending -join ', ')). Wait a minute and try again, or restart Windows if the services stay stuck."
    }
    Start-Sleep -Milliseconds 400
  }
  foreach ($n in @('srvnet','srv2')) {
    $st = Get-SvcState $n
    if ($st -eq 'Missing' -or $st -eq 'Running') { continue }
    if ($st -eq 'Stopped') { Start-SmbService $n 30 }
    elseif (-not (Wait-SvcState $n 'Running' 30)) { throw "$n did not reach Running" }
  }
  # srv is only present when SMB1 is installed. File sharing works without it,
  # so a failure to start it should not block the Server service.
  if ((Get-SvcState 'srv') -eq 'Stopped') {
    try { Start-SmbService 'srv' 20 } catch { }
  }
  $st = Get-SvcState 'LanmanServer'
  if ($st -ne 'Running') {
    if ($st -eq 'Stopped') {
      Start-SmbService 'LanmanServer' 30
    } elseif (-not (Wait-SvcState 'LanmanServer' 'Running' 30)) {
      throw "the Server service did not start"
    }
  }
} catch {
  Write-Output $_.Exception.Message
  exit 1
}
'ok'
`

// These are variables so tests can replace the PowerShell runner and port
// probes without touching this computer's file sharing.
var (
	smbServicePowerShell = runPowerShell
	smbPortBusyProbe     = portBusy
	smbPortListenProbe   = portListening
)

// isElevated reports whether this process may stop and start services.
func isElevated() bool {
	proc := syscall.NewLazyDLL("shell32.dll").NewProc("IsUserAnAdmin")
	r, _, _ := proc.Call()
	return r != 0
}

// portBusy reports whether this TCP port can be bound here (that is, whether
// some other socket already owns it).
func portBusy(port string) bool {
	ln, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return true
	}
	ln.Close()
	return false
}

// portListening dials the port on loopback. Unlike portBusy it does not try to
// bind, so it cannot get in the way of the service that is starting up.
func portListening(port string) bool {
	for _, host := range []string{"127.0.0.1", "[::1]"} {
		c, err := net.DialTimeout("tcp", host+":"+port, 300*time.Millisecond)
		if err == nil {
			c.Close()
			return true
		}
	}
	return false
}

func stopServerService() error { return stopServerStack() }
func startServerService() error {
	return startServerStack()
}

// stopServerStack stops Windows file sharing so Bootbeam can own port 445.
// Every service is waited for in dependent-first order; if the stack cannot
// be stopped it is put back together (unless a service is still stopping, in
// which case restarting it would only make things worse).
func stopServerStack() error {
	if !smbPortBusyProbe("445") {
		return nil
	}
	if _, err := smbServicePowerShell(smbStopScript); err != nil {
		msg := err.Error()
		if strings.Contains(msg, smbStopPendingMarker) {
			msg = strings.TrimSpace(strings.ReplaceAll(msg, smbStopPendingMarker, ""))
			msg = strings.Join(strings.Fields(msg), " ")
			return fmt.Errorf("%w: %s", errSMBStopPending, msg)
		}
		return err
	}
	// The SCM marks a service stopped just before the kernel releases the
	// listening socket, so give port 445 a moment to disappear.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !smbPortBusyProbe("445") {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errors.New("Windows file sharing stopped, but port 445 is still in use by another program")
}

// startServerStack brings the SMB drivers and the Server service back up in
// dependency order. Success means port 445 is listening again.
func startServerStack() error {
	if _, err := smbServicePowerShell(smbStartScript); err != nil {
		return err
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if smbPortListenProbe("445") {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return errors.New("Windows file sharing did not start listening on port 445")
}
