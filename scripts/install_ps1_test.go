package scripts_test

import (
	"bytes"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/sunamity/pitlane/scripts"
)

// install.ps1 runs only on Windows, so these are static checks of the text: the rules that keep
// it working on Windows PowerShell 5.1 under `irm | iex`, and the join code off command lines.
// scripts/install.ps1's own comments list what only a real Windows PC can verify.

func ps1(t *testing.T) string {
	t.Helper()
	onDisk, err := os.ReadFile("install.ps1")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(onDisk, scripts.InstallPS1) {
		t.Fatal("scripts.InstallPS1 differs from install.ps1")
	}
	return string(scripts.InstallPS1)
}

// runnerScript is the here-string the installer writes as pitlane-wsl.ps1.
func runnerScript(t *testing.T, s string) string {
	t.Helper()
	return hereString(t, s, "$RunnerScript")
}

// ownerScript is the here-string the installer writes as bin\pitlane-owner.ps1.
func ownerScript(t *testing.T, s string) string {
	t.Helper()
	return hereString(t, s, "$OwnerScript")
}

func hereString(t *testing.T, s, name string) string {
	t.Helper()
	start := strings.Index(s, name+" = @'\n")
	if start < 0 {
		t.Fatalf("no %s = @' here-string", name)
	}
	body := s[start+len(name+" = @'\n"):]
	end := strings.Index(body, "\n'@\n")
	if end < 0 {
		t.Fatalf("the %s here-string is not closed", name)
	}
	return body[:end]
}

// lineRange is the 0-based first and last line of sub (a here-string's body) in s.
func lineRange(s, sub string) (int, int) {
	first := strings.Count(s[:strings.Index(s, sub)], "\n")
	return first, first + strings.Count(sub, "\n")
}

func TestInstallPS1ASCIIAndLF(t *testing.T) {
	s := ps1(t)
	// Saved without a BOM, Windows PowerShell 5.1 reads a file as ANSI: keep it ASCII.
	for i, line := range strings.Split(s, "\n") {
		for _, r := range line {
			if r > 0x7e || (r < 0x20 && r != '\t') {
				t.Errorf("line %d: non-ASCII or control character %q", i+1, r)
				break
			}
		}
	}
	if strings.HasPrefix(s, "\ufeff") {
		t.Error("install.ps1 starts with a BOM")
	}
}

func TestInstallPS1NoPowerShell7Syntax(t *testing.T) {
	s := ps1(t)
	// ?? and ??= (null coalescing), ?. and ?[ (null conditional), && and || (pipeline chains),
	// and the ternary operator are PowerShell 7 only. Shell and C# text inside the script avoid
	// them too, so the check needs no exceptions.
	bad := regexp.MustCompile(`\?\?|\?\.|\?\[|&&|\|\||\s\?\s+\S.*\s:\s`)
	for i, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		if m := bad.FindString(line); m != "" {
			t.Errorf("line %d: PowerShell 7 only syntax %q: %s", i+1, m, strings.TrimSpace(line))
		}
	}
	for _, forbidden := range []string{"ForEach-Object -Parallel", "Get-Error", "$IsWindows", "-AsHashtable"} {
		if strings.Contains(s, forbidden) {
			t.Errorf("uses %s (not in Windows PowerShell 5.1)", forbidden)
		}
	}
}

func TestInstallPS1JoinCodeNeverOnACommandLineOrScreen(t *testing.T) {
	s := ps1(t)
	// References to the join code's value (not its name).
	value := regexp.MustCompile(`\$env:PITLANE_JOIN_CODE\b|\.JoinCode\b|\['PITLANE_JOIN_CODE'\]`)
	// Anything that starts a program or prints.
	sink := regexp.MustCompile(`(?i)wsl|schtasks|Invoke-Native|Invoke-Logged|Invoke-InDistro|Start-Process|-Argument|Write-(Host|Say|Step|Warn|Output)|Add-LogLine|cmd(\.exe)?\b|powershell(\.exe)?\b`)
	refs := 0
	for i, line := range strings.Split(s, "\n") {
		if !value.MatchString(line) {
			continue
		}
		refs++
		if sink.MatchString(line) {
			t.Errorf("line %d passes or prints the join code: %s", i+1, strings.TrimSpace(line))
		}
	}
	if refs == 0 {
		t.Fatal("found no use of the join code at all; the check is looking for the wrong names")
	}
	// The runner hands it to the distro by environment: WSLENV with /u.
	if !strings.Contains(runnerScript(t, s), "$_ + '/u'") || !strings.Contains(s, "@('PITLANE_SERVER', 'PITLANE_JOIN_URL', 'PITLANE_JOIN_CODE')") {
		t.Error("the runner no longer passes PITLANE_JOIN_CODE through WSLENV (/u)")
	}
	// The scheduled task gets the password from Register-ScheduledTask, never schtasks /RP.
	if strings.Contains(strings.ToLower(s), "schtasks") {
		t.Error("uses schtasks; register tasks with Register-ScheduledTask -User -Password")
	}
}

func TestInstallPS1TaskAndDistro(t *testing.T) {
	s := ps1(t)
	for _, want := range []string{
		// The default limit is 72 hours: the runner must run for ever.
		"-ExecutionTimeLimit ([TimeSpan]::Zero)",
		"-RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1)",
		"-MultipleInstances IgnoreNew",
		"-StartWhenAvailable -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -DontStopOnIdleEnd",
		"New-ScheduledTaskTrigger -AtStartup",
		// LogonType Password: runs whether anyone is logged on or not; not elevated.
		"-Password $Password -RunLevel Limited",
		"$PitlaneDistro = 'pitlane'",
		"$PitlaneAccount = 'pitlane'",
		"'SeBatchLogonRight'",
		`Winlogon\SpecialAccounts\UserList`,
		"'--install', '--no-distribution'",
		"'--update'",
		// The batch wrapper passes the runner's exit code on to Task Scheduler.
		"'exit /b %ERRORLEVEL%'",
		"-NoProfile -NonInteractive -ExecutionPolicy Bypass -File",
		"PITLANE_ACTION",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("install.ps1 lacks %q", want)
		}
	}
	// New-LocalUser refuses a description longer than 48 characters.
	if m := regexp.MustCompile(`-FullName 'Pitlane' -Description '([^']*)'`).FindStringSubmatch(s); m == nil {
		t.Error("no New-LocalUser -Description found")
	} else if len(m[1]) > 48 {
		t.Errorf("New-LocalUser -Description is %d characters; the limit is 48", len(m[1]))
	}
	r := runnerScript(t, s)
	for _, want := range []string{
		"$Distro = 'pitlane'",
		"'--import', $Distro, $DistroDir, $image, '--version', '2'",
		"vmIdleTimeout=-1",
		"'systemd=true'",
		"'default=root'",
		"Add-LogLine 'PITLANE-JOINED'",
		"'PITLANE-FAILED: '",
		"join.env.failed",
		"'/bin/sleep', 'infinity'",
		"Get-FileHash -Algorithm SHA256",
		"/join/install.sh",
		"--yes",
	} {
		if !strings.Contains(r, want) {
			t.Errorf("the runner (pitlane-wsl.ps1) lacks %q", want)
		}
	}
	// The installer follows the log for the runner's markers.
	for _, want := range []string{"'PITLANE-JOINED'", "'PITLANE-FAILED: (.*)$'"} {
		if !strings.Contains(s, want) {
			t.Errorf("install.ps1 does not watch for %s", want)
		}
	}
}

func TestInstallPS1NoExitUnderIex(t *testing.T) {
	s := ps1(t)
	// Under `irm | iex` the script runs in the user's session: `exit` would close the window.
	// The runner, the owner's command and the tray icon (their own processes) may exit; the installer only at
	// its very end, as a file.
	runnerFirst, runnerLast := lineRange(s, runnerScript(t, s))
	ownerFirst, ownerLast := lineRange(s, ownerScript(t, s))
	trayFirst, trayLast := lineRange(s, hereString(t, s, "$TrayScript"))
	exit := regexp.MustCompile(`(^|[;{}\s])exit(\s|$)`)
	for i, line := range strings.Split(s, "\n") {
		if (i >= runnerFirst && i <= runnerLast) || (i >= ownerFirst && i <= ownerLast) || (i >= trayFirst && i <= trayLast) {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "'") || strings.HasPrefix(trimmed, "rem ") {
			continue
		}
		if exit.MatchString(line) && trimmed != "if ($PitlaneSelf) { exit $PitlaneResult }" {
			t.Errorf("line %d: exit outside the runner: %s", i+1, trimmed)
		}
	}
	if !strings.HasSuffix(s, "if ($PitlaneSelf) { exit $PitlaneResult }\n") {
		t.Error("install.ps1 must end with the guarded exit")
	}
}

func TestInstallPS1FolderOwnership(t *testing.T) {
	s := ps1(t)
	// Neither the account nor the owner may ever get Modify (which includes DELETE) on a folder
	// itself: only inherit-only Modify, on what is inside state\ (the account) and control\ (the
	// owner).
	rule := regexp.MustCompile(`FileSystemAccessRule\(([^,]+), '([^']+)'(.*)`)
	modify := map[string]int{}
	for i, line := range strings.Split(s, "\n") {
		m := rule.FindStringSubmatch(line)
		if m == nil || strings.Contains(m[1], "Get-Sid") {
			continue
		}
		if strings.Contains(m[2], "Modify") || strings.Contains(m[2], "FullControl") || strings.Contains(m[2], "Delete") {
			modify[m[1]]++
			if !strings.Contains(m[3], "PropagationFlags]::InheritOnly") {
				t.Errorf("line %d gives %s %s beyond inherit-only: %s", i+1, m[1], m[2], strings.TrimSpace(line))
			}
		}
	}
	if modify["$account"] != 1 || modify["$owner"] != 1 || len(modify) != 2 {
		t.Errorf("want one inherit-only Modify rule for $account (state\\) and one for $owner (control\\), found %v", modify)
	}
	// control\ is the owner's: the account pitlane (whose distro runs untrusted jobs) and Users
	// only read it, and bin\ (the owner's command) is the administrators'.
	ctl := s[strings.Index(s, "} elseif ($Control) {"):]
	ctl = ctl[:strings.Index(ctl, "} elseif (-not $State) {")]
	bin := s[strings.Index(s, "if ($Bin) {"):strings.Index(s, "} elseif ($Control) {")]
	for name, block := range map[string]string{"control": ctl, "bin": bin} {
		for _, line := range strings.Split(block, "\n") {
			m := rule.FindStringSubmatch(line)
			if m == nil || m[1] == "$owner" {
				continue
			}
			if m[2] != "ReadAndExecute" {
				t.Errorf("%s\\ gives %s %s; only the owner may write there: %s", name, m[1], m[2], strings.TrimSpace(line))
			}
		}
	}
	if strings.Count(ctl, "FileSystemAccessRule($account, ") != 1 || strings.Contains(bin, "$owner") {
		t.Error("control\\ must give the account exactly one (read) rule; bin\\ nothing to the owner")
	}
	for _, want := range []string{
		// A pre-made root is refused unless it is a real folder owned by SYSTEM/Administrators.
		"[IO.FileAttributes]::ReparsePoint",
		".GetOwner([Security.Principal.SecurityIdentifier])",
		"Assert-TrustedDir $PitlaneRoot",
		"Assert-TrustedDir $PitlaneState",
		"Initialize-SubDir $PitlaneControl (Get-DirSecurity -Control)",
		"Initialize-SubDir $PitlaneBin (Get-DirSecurity -Bin)",
		"$PitlaneControl = Join-Path $PitlaneRoot 'control'",
		"$PitlaneBin = Join-Path $PitlaneRoot 'bin'",
		// Created with its ACL in one step, owned by Administrators.
		"[IO.Directory]::CreateDirectory($PitlaneRoot, (Get-DirSecurity))",
		"$acl.SetOwner((Get-Sid $SidAdministrators))",
		"$PitlaneState = Join-Path $PitlaneRoot 'state'",
		"$PitlaneLog = Join-Path $PitlaneState 'install.log'",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("install.ps1 lacks %q", want)
		}
	}
	// Windows PowerShell 5.1's Remove-Item -Recurse follows junctions.
	for _, line := range strings.Split(s[strings.Index(s, "\n'@\n"):], "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") && regexp.MustCompile(`(?i)Remove-Item.*-Recurse`).MatchString(line) {
			t.Errorf("the installer uses Remove-Item -Recurse; use Remove-Tree (does not follow links): %s", strings.TrimSpace(line))
		}
	}
	if strings.Contains(s, "New-Item -ItemType Directory -Force -Path $PitlaneRoot") {
		t.Error("the root must not be created with New-Item -Force (accepts someone else's folder)")
	}
	// The runner writes only in state\ (control\ it only names, in /etc/fstab).
	r := runnerScript(t, s)
	for i, line := range strings.Split(r, "\n") {
		if strings.Contains(line, "Join-Path $Root ") && !strings.Contains(line, "Join-Path $Root 'state'") && !strings.Contains(line, "$ControlDir = Join-Path $Root 'control'") {
			t.Errorf("runner line %d uses a path in the root, not in state\\: %s", i+1, strings.TrimSpace(line))
		}
	}
	for _, want := range []string{"$Log = Join-Path $State 'install.log'", "$JoinEnv = Join-Path $State 'join.env'", "$DistroDir = Join-Path $State 'distro'", "Join-Path $State 'download'"} {
		if !strings.Contains(r, want) {
			t.Errorf("the runner lacks %q", want)
		}
	}
	// join.env.failed keeps no join code.
	if !strings.Contains(r, "'PITLANE_JOIN_CODE=(removed)'") {
		t.Error("the runner does not scrub the join code from join.env.failed")
	}
}

func TestInstallPS1DistroDoesNotMountWindows(t *testing.T) {
	r := runnerScript(t, ps1(t))
	if !strings.Contains(r, "'[automount]',\n        'enabled=false',\n        'mountFsTab=true',") {
		t.Error("the runner's wsl.conf does not turn automount off (with /etc/fstab read)")
	}
	// /etc/fstab mounts only control\, read-only, nothing executable, and a failed mount does not
	// stop the distro.
	for _, want := range []string{
		"$ControlDir = Join-Path $Root 'control'",
		"$OwnerMount = '/etc/pitlane-owner'",
		"' ' + $OwnerMount + ' drvfs ro,noexec,nosuid,nodev,nofail 0 0'",
		"$null = $sb.Append('\\134')",
		"$null = $sb.Append('\\040')",
		// The agent's availability.yaml is the owner's file.
		"'  ln -s $m/availability.yaml $l'",
		"'l=/root/.config/pitlane/availability.yaml'",
		"'[time]',\n        'useWindowsTimezone=true'",
		"Set-OwnerLink\n",
	} {
		if !strings.Contains(r, want) {
			t.Errorf("the runner lacks %q", want)
		}
	}
	if n := strings.Count(r, "drvfs"); n != 1 {
		t.Errorf("the runner mentions drvfs %d times; want only the control\\ line", n)
	}
	// Without /mnt/c the Windows working directory cannot be translated: start in /.
	if strings.Count(r, "'-u', 'root', '--cd', '/', '--exec'") != 2 {
		t.Error("both wsl.exe calls into the distro must pass --cd /")
	}
}

func TestInstallPS1LogPrintedWithoutControlCharacters(t *testing.T) {
	s := ps1(t)
	for _, want := range []string{
		`function ConvertTo-SafeText([string]$Text) {` + "\n" + `    return ($Text -replace '(?!\t)[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]', '')`,
		`$line = ConvertTo-SafeText (`,
		`Write-Say ('    ' + (ConvertTo-SafeText $_))`,
		`(ConvertTo-SafeText $marks[$marks.Count - 1].Line)`,
		`(ConvertTo-SafeText $script:LastFailure)`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("install.ps1 lacks %q", want)
		}
	}
	// Every print of a log line goes through ConvertTo-SafeText.
	for i, line := range strings.Split(s, "\n") {
		if strings.Contains(line, "Write-Say") && (strings.Contains(line, "$_)") || strings.Contains(line, ".Line")) && !strings.Contains(line, "ConvertTo-SafeText") {
			t.Errorf("line %d prints log text unfiltered: %s", i+1, strings.TrimSpace(line))
		}
	}
}

func TestInstallPS1OwnerCommand(t *testing.T) {
	s := ps1(t)
	for _, want := range []string{
		// pitlane.cmd runs the owner's script, whatever the execution policy, with all arguments.
		`'"%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -ExecutionPolicy Bypass -File "%~dp0pitlane-owner.ps1" %*'`,
		"$cmd = Join-Path $PitlaneBin 'pitlane.cmd'",
		"$ps1 = Join-Path $PitlaneBin 'pitlane-owner.ps1'",
		"Protect-File $ps1 -UsersRead",
		"Protect-File $cmd -UsersRead",
		// On the machine PATH, kept unexpanded; and off it again on uninstall.
		"Set-MachinePathEntry $PitlaneBin $true",
		"Set-MachinePathEntry $PitlaneBin $false",
		"[Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames",
		"Install-OwnerCommand\n",
		"$script:OwnerSid = Get-OwnerSid",
		// The install summary tells the owner about it.
		"'  pitlane pause ",
		`'  pitlane schedule "Sun-Fri 18:00-08:00, Sat-Sun"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("install.ps1 lacks %q", want)
		}
	}
	if strings.Contains(s, "'pitlane.ps1'") {
		t.Error("a pitlane.ps1 on PATH would shadow pitlane.cmd in PowerShell (and be refused by the execution policy)")
	}
	o := ownerScript(t, s)
	for _, want := range []string{
		"$Control = Join-Path $Root 'control'",
		"$AvailFile = Join-Path $Control 'availability.yaml'",
		// The agent's format: these keys and values, the schedule double-quoted.
		"('paused: ' + $f.paused)",
		`('schedule: "' + $f.schedule.Replace('\', '\\').Replace('"', '\"') + '"')`,
		"('on_stop: ' + $f.on_stop)",
		"@('', 'now', 'finish') -cnotcontains $f.paused",
		"@('', 'requeue', 'finish') -cnotcontains $f.on_stop",
		// Atomic: a temporary file in control\, then one rename.
		"[IO.File]::Replace($tmp, $AvailFile, [NullString]::Value)",
		"[IO.File]::Move($tmp, $AvailFile)",
		"Join-Path $Control ('.availability-'",
		// The schedule is checked before it is written.
		"$null = ConvertFrom-Schedule $pos[1]",
		"'status' = 1; 'pause' = 1; 'resume' = 1; 'schedule' = 2",
		"$words[0] -eq 'availability'",
		"Get-ScheduledTask -TaskName $TaskName",
		"exit $code",
	} {
		if !strings.Contains(o, want) {
			t.Errorf("the owner's command (pitlane-owner.ps1) lacks %q", want)
		}
	}
	// $args, not param(): --finish and --on-stop must reach it as they are.
	if strings.Contains(o, "param(") {
		t.Error("the owner's command must take $args, not param()")
	}
}
