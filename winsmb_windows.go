//go:build windows

package main

import (
	"errors"
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// windowsShareSetup is a variable so tests can replace the real mount/share
// step without touching this computer's file sharing.
var windowsShareSetup = func(a *App, im *Image, host string) (string, error) {
	return a.windowsShare(im, host)
}

// windowsShare mounts the image's ISO and makes sure its read-only Windows
// share exists. The result is cached: mounting takes a moment and Setup asks
// for install.bat several times.
func (a *App) windowsShare(im *Image, host string) (string, error) {
	a.mu.Lock()
	enabled := a.st.Config.WinSMB
	user, pass := a.st.Config.WinSMBUser, a.st.Config.WinSMBPass
	a.mu.Unlock()
	if !enabled {
		return "", errors.New("Windows sharing mode is off")
	}
	a.winMu.Lock()
	defer a.winMu.Unlock()
	if a.winShares == nil {
		a.winShares = map[string]*winShareState{}
	}
	if st := a.winShares[im.ID]; st != nil {
		if st.err != "" {
			if time.Since(st.at) < 30*time.Second {
				return "", errors.New(st.err)
			}
		} else if st.host == host && time.Since(st.at) < 10*time.Minute {
			return st.share, nil
		}
	}

	fail := func(stage string, err error) (string, error) {
		msg := stage + ": " + err.Error()
		failed := &winShareState{host: host, err: msg, at: time.Now()}
		// Keep what an earlier success created, so cleanup can still remove it.
		if prev := a.winShares[im.ID]; prev != nil {
			failed.share, failed.iso, failed.drive, failed.mounted = prev.share, prev.iso, prev.drive, prev.mounted
		}
		a.winShares[im.ID] = failed
		log.Printf("Windows share for %s: %s", im.ID, msg)
		return "", errors.New(msg)
	}
	if _, err := ensureWindowsSMB(user, pass); err != nil {
		return fail("Windows file sharing is not ready", err)
	}
	isoPath, err := filepath.Abs(im.Path)
	if err != nil {
		return fail("could not find the ISO", err)
	}
	drive, mounted := isoPath, false // a folder is shared as it is
	if !im.Folder {
		var err error
		drive, mounted, err = mountISOImage(isoPath)
		if err != nil {
			return fail("could not mount the ISO", err)
		}
	}
	name := winSMBShareName(im.ID)
	if err := createReadShare(name, drive, user); err != nil {
		return fail("could not create share "+name, err)
	}
	share := `\\` + host + `\` + name
	// Remember that Bootbeam mounted the ISO even when a later request comes
	// from a different address and finds it already mounted.
	if prev := a.winShares[im.ID]; prev != nil && prev.mounted {
		mounted = true
	}
	a.winShares[im.ID] = &winShareState{
		share: share, host: host, iso: isoPath, drive: drive, mounted: mounted, at: time.Now(),
	}
	log.Printf("Windows share for %s: %s -> %s", im.ID, share, drive)
	return share, nil
}

// windowsSMBForget removes what was created for one image (used when the image
// is deleted).
func (a *App) windowsSMBForget(id string) {
	a.winMu.Lock()
	defer a.winMu.Unlock()
	if st := a.winShares[id]; st != nil {
		if st.share != "" {
			removeWindowsShare(winSMBShareName(id))
		}
		if st.mounted && st.iso != "" {
			dismountISOImage(st.iso)
		}
		delete(a.winShares, id)
	}
}

// windowsSMBInvalidate marks the cached shares as needing a fresh setup
// without touching the shares or the mounted ISOs. It is used when a partial
// stop may have taken some shares down: the next boot re-creates the share and
// still remembers whether Bootbeam mounted the ISO for cleanup.
func (a *App) windowsSMBInvalidate() {
	a.winMu.Lock()
	defer a.winMu.Unlock()
	for _, st := range a.winShares {
		if st != nil {
			st.at = time.Time{}
		}
	}
}

// windowsSMBUnshare removes the shares Bootbeam made while Windows file sharing
// is still running. The SmbShare commands cannot change shares once the Server
// service is stopped, so this runs before the stop; the mounted ISOs and the
// cache stay in place so a failed switch can put the shares straight back.
func (a *App) windowsSMBUnshare() {
	// The share names all start with Bootbeam-, including shares left behind by
	// an earlier run.
	removeAllWindowsShares()
}

// windowsSMBRestoreShares puts the cached Bootbeam shares back after a stop
// attempt failed and Windows file sharing was started again. Shares whose ISO
// is no longer mounted fail here; those entries are marked stale so the next
// boot sets them up again.
func (a *App) windowsSMBRestoreShares() {
	a.mu.Lock()
	user := a.st.Config.WinSMBUser
	a.mu.Unlock()
	a.winMu.Lock()
	defer a.winMu.Unlock()
	for id, st := range a.winShares {
		if st == nil || st.share == "" || st.drive == "" {
			continue
		}
		if err := createReadShare(winSMBShareName(id), st.drive, user); err != nil {
			log.Printf("could not restore Windows share for %s: %v", id, err)
			st.at = time.Time{}
		}
	}
}

// windowsSMBReleaseMounts dismounts the ISOs Bootbeam mounted and forgets them.
func (a *App) windowsSMBReleaseMounts() {
	a.winMu.Lock()
	defer a.winMu.Unlock()
	for id, st := range a.winShares {
		if st != nil && st.mounted && st.iso != "" {
			dismountISOImage(st.iso)
		}
		delete(a.winShares, id)
	}
}

// windowsSMBStop removes every share Bootbeam made and dismounts the ISOs it
// mounted. It is used when Windows-sharing mode is turned off without stopping
// the Windows server service (or when its shares were already removed).
func (a *App) windowsSMBStop() {
	a.windowsSMBUnshare()
	a.windowsSMBReleaseMounts()
}

// windowsSMBReset removes Bootbeam's shares and mounted ISOs before the data
// folder is erased. It also makes sure Windows' own file sharing is running
// again if Bootbeam had stopped it to free port 445 or had started it for
// Windows-sharing mode, so a reset never leaves Windows sharing half-stopped.
func (a *App) windowsSMBReset(winSMB, serverStopped, startedService bool) error {
	a.winMu.Lock()
	hasShares := len(a.winShares) > 0
	a.winMu.Unlock()
	if winSMB || hasShares {
		a.windowsSMBUnshare()
		a.windowsSMBReleaseMounts()
	}
	if serverStopped || startedService {
		if !portListening("445") {
			if err := startServerService(); err != nil {
				return fmt.Errorf("could not start Windows file sharing again: %w", err)
			}
		}
	}
	a.mu.Lock()
	a.st.Config.ServerStopped = false
	a.winSMBStartedService = false
	a.mu.Unlock()
	return nil
}

// ensureWindowsSMB starts the Windows file-sharing service when needed and
// makes sure the local account WinPE logs in with exists. It reports whether it
// started the service (so the caller can stop it again if the switch is undone).
func ensureWindowsSMB(user, pass string) (started bool, err error) {
	if strings.TrimSpace(user) == "" {
		return false, errors.New("no Windows sharing account is configured")
	}
	if !portListening("445") {
		if err := startServerService(); err != nil {
			return false, fmt.Errorf("Windows file sharing did not start: %w", err)
		}
		started = true
	}
	openSMBFirewall()
	if err := ensureShareAccount(user, pass); err != nil {
		return started, err
	}
	return started, nil
}

// openSMBFirewall enables Windows' own "File and Printer Sharing (SMB-In)"
// rules. Without them WinPE cannot reach the share on a network profile where
// file sharing is blocked.
func openSMBFirewall() {
	const script = `$ErrorActionPreference = 'SilentlyContinue'
Get-NetFirewallRule -Name 'FPS-SMB-In-TCP*' | Enable-NetFirewallRule`
	_, _ = runPowerShell(script)
}

// runNet runs net.exe with no console attached. It is only a fallback: net.exe
// asks "The password entered is longer than 14 characters ... continue?" on the
// console, and that question cannot be answered through a redirected stdin, so
// this only succeeds for passwords of at most 14 characters.
func runNet(args ...string) ([]byte, error) {
	return exec.Command("net.exe", args...).CombinedOutput()
}

// ensureShareAccount creates the local account, or resets its password when it
// already exists, so the generated password in state.json always works.
func ensureShareAccount(user, pass string) error {
	psErr := adsiShareAccount(user, pass)
	if psErr == nil {
		return nil
	}
	if len(pass) > 14 {
		return fmt.Errorf("%v (skipped net.exe fallback because it cannot set passwords longer than 14 characters)", psErr)
	}
	// Keep the real reason: the net.exe fallback below may fail for a much
	// less interesting reason (the long-password question it cannot ask).
	out, netErr := runNet("user", user, pass, "/add",
		"/expires:never", "/passwordchg:no",
		"/comment:Bootbeam read-only install share")
	if netErr == nil {
		return nil
	}
	if _, err := runNet("user", user, pass); err == nil {
		return nil
	}
	return fmt.Errorf("%v (net.exe: %s)", psErr, strings.TrimSpace(string(out)))
}

// adsiShareAccount creates or updates the sharing account through the WinNT ADSI
// provider. Unlike "net user ... /add" it never asks an interactive question,
// so the generated password can be longer than 14 characters. The provider
// exists on every Windows version Bootbeam supports (8 / Server 2012 or newer).
func adsiShareAccount(user, pass string) error {
	const script = `$ErrorActionPreference = 'Stop'
$name = __USER__
$pass = __PASS__
$pc = [ADSI]("WinNT://" + $env:COMPUTERNAME + ",computer")
$u = $null
try { $u = $pc.Children.Find($name, 'user') } catch { }
if ($u -eq $null) {
  $u = $pc.Create('user', $name)
  $u.SetPassword($pass)
  $u.SetInfo()
  $u.InvokeSet('Description', 'Bootbeam read-only install share')
} else {
  $u.SetPassword($pass)
}
# DONT_EXPIRE_PASSWD (0x10000) and PASSWD_CANT_CHANGE (0x40): the equivalent of
# "net user ... /expires:never /passwordchg:no". InvokeGet/InvokeSet are used
# because a DirectoryEntry property read returns a collection, not a number.
$flags = [int]$u.InvokeGet('UserFlags')
$u.InvokeSet('UserFlags', $flags -bor 0x10040)
$u.InvokeSet('PasswordExpired', 0)
$u.SetInfo()
if ([bool]$u.InvokeGet('AccountDisabled')) {
  $u.InvokeSet('AccountDisabled', $false)
  $u.SetInfo()
}
'ok'`
	s := strings.Replace(script, "__USER__", psQuote(user), 1)
	s = strings.Replace(s, "__PASS__", psQuote(pass), 1)
	_, err := runPowerShell(s)
	return err
}

// mountISOImage returns the drive letter of the mounted ISO and whether this
// run mounted it (only then may it be dismounted later).
func mountISOImage(path string) (string, bool, error) {
	const script = `$ErrorActionPreference = 'Stop'
$p = __PATH__
$v = $null
$new = $false
$d = Get-DiskImage -ImagePath $p -ErrorAction SilentlyContinue
if ($d) { $v = $d | Get-Volume -ErrorAction SilentlyContinue }
if (-not $v -or -not $v.DriveLetter) {
  $m = Mount-DiskImage -ImagePath $p -PassThru -ErrorAction Stop
  Start-Sleep -Milliseconds 800
  $v = $m | Get-Volume -ErrorAction Stop
  $new = $true
}
if (-not $v -or -not $v.DriveLetter) { throw 'the ISO did not get a drive letter' }
$state = 'existing'
if ($new) { $state = 'new' }
Write-Output ("{0}: {1}" -f $v.DriveLetter, $state)`
	out, err := runPowerShell(strings.Replace(script, "__PATH__", psQuote(path), 1))
	if err != nil {
		return "", false, err
	}
	return parseMountOutput(out)
}

func createReadShare(name, drive, user string) error {
	const script = `$ErrorActionPreference = 'Stop'
Import-Module SmbShare -ErrorAction Stop
$n = __NAME__
$p = __PATH__
$u = __USER__
if (Get-SmbShare -Name $n -ErrorAction SilentlyContinue) { Remove-SmbShare -Name $n -Force }
New-SmbShare -Name $n -Path $p -ReadAccess $u | Out-Null`
	_, err := runPowerShell(strings.NewReplacer(
		"__NAME__", psQuote(name),
		"__PATH__", psQuote(strings.TrimRight(drive, `\`)+`\`),
		"__USER__", psQuote(user),
	).Replace(script))
	return err
}

func removeWindowsShare(name string) {
	const script = `$ErrorActionPreference = 'SilentlyContinue'
Import-Module SmbShare -ErrorAction SilentlyContinue
$n = __NAME__
if (Get-SmbShare -Name $n -ErrorAction SilentlyContinue) { Remove-SmbShare -Name $n -Force }`
	_, _ = runPowerShell(strings.Replace(script, "__NAME__", psQuote(name), 1))
}

// removeAllWindowsShares drops every share Bootbeam created, including ones left
// behind by a previous run.
func removeAllWindowsShares() {
	const script = `$ErrorActionPreference = 'SilentlyContinue'
Import-Module SmbShare -ErrorAction SilentlyContinue
Get-SmbShare -Name 'Bootbeam-*' | Remove-SmbShare -Force`
	_, _ = runPowerShell(script)
}

func dismountISOImage(path string) {
	const script = `$ErrorActionPreference = 'SilentlyContinue'
Dismount-DiskImage -ImagePath __PATH__ | Out-Null`
	_, _ = runPowerShell(strings.Replace(script, "__PATH__", psQuote(path), 1))
}

func runPowerShell(script string) (string, error) {
	if !isElevated() {
		return runElevatedPowerShell(script)
	}
	return runPowerShellDirect(script)
}

func runPowerShellDirect(script string) (string, error) {
	out, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
	if err != nil {
		return "", toolError("PowerShell", out, err)
	}
	return string(out), nil
}

// toolError turns a command's (possibly localized) output into an error.
func toolError(what string, out []byte, err error) error {
	msg := strings.TrimSpace(string(out))
	if msg == "" {
		msg = err.Error()
	}
	// PowerShell puts its own noisy banner/newlines in front of the message.
	msg = strings.Join(strings.Fields(msg), " ")
	return errors.New(what + ": " + msg)
}
