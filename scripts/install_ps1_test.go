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
	start := strings.Index(s, "$RunnerScript = @'\n")
	if start < 0 {
		t.Fatal("no $RunnerScript = @' here-string")
	}
	body := s[start+len("$RunnerScript = @'\n"):]
	end := strings.Index(body, "\n'@\n")
	if end < 0 {
		t.Fatal("the $RunnerScript here-string is not closed")
	}
	return body[:end]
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
	// The runner (its own process) may exit; the installer only at its very end, as a file.
	r := runnerScript(t, s)
	runnerFirst := strings.Count(s[:strings.Index(s, r)], "\n") // 0-based line index
	runnerLast := runnerFirst + strings.Count(r, "\n")
	exit := regexp.MustCompile(`(^|[;{}\s])exit(\s|$)`)
	for i, line := range strings.Split(s, "\n") {
		if i >= runnerFirst && i <= runnerLast {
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
	// The account must never get Modify (which includes DELETE) on the root or on state\ itself:
	// only inherit-only Modify, on what is inside state\.
	rule := regexp.MustCompile(`FileSystemAccessRule\(([^,]+), '([^']+)'(.*)`)
	modify := 0
	for i, line := range strings.Split(s, "\n") {
		m := rule.FindStringSubmatch(line)
		if m == nil || strings.Contains(m[1], "Get-Sid") {
			continue
		}
		if strings.Contains(m[2], "Modify") || strings.Contains(m[2], "FullControl") || strings.Contains(m[2], "Delete") {
			modify++
			if !strings.Contains(m[3], "PropagationFlags]::InheritOnly") {
				t.Errorf("line %d gives the account %s beyond inherit-only: %s", i+1, m[2], strings.TrimSpace(line))
			}
		}
	}
	if modify != 1 {
		t.Errorf("want exactly one (inherit-only) Modify rule for the account, found %d", modify)
	}
	for _, want := range []string{
		// A pre-made root is refused unless it is a real folder owned by SYSTEM/Administrators.
		"[IO.FileAttributes]::ReparsePoint",
		".GetOwner([Security.Principal.SecurityIdentifier])",
		"Assert-TrustedDir $PitlaneRoot",
		"Assert-TrustedDir $PitlaneState",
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
	// The runner writes only in state\.
	r := runnerScript(t, s)
	for i, line := range strings.Split(r, "\n") {
		if strings.Contains(line, "Join-Path $Root ") && !strings.Contains(line, "Join-Path $Root 'state'") {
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
	if !strings.Contains(r, "'[automount]',\n        'enabled=false',") {
		t.Error("the runner's wsl.conf does not turn automount off")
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
