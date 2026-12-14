# Runs on Windows in CI (Windows PowerShell 5.1): install.ps1 parses, and the owner's command and
# tray icon behave: schedule, timed pause, availability.yaml, the hours grid. It loads the two
# here-strings from install.ps1 as files in a temporary bin\, the way the installer writes them;
# it installs nothing and shows no window. The rest of install.ps1 is checked by
# install_ps1_test.go (text) only.

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 2

$failures = New-Object System.Collections.Generic.List[string]
function Check([bool]$Ok, [string]$What) {
    if ($Ok) { Write-Host ('ok    ' + $What) } else { Write-Host ('FAIL  ' + $What); $failures.Add($What) }
}
# Throws: the block throws, with a message matching Pattern (so a typo's CommandNotFound does
# not pass).
function Throws([scriptblock]$Block, [string]$Pattern, [string]$What) {
    $msg = $null
    try { & $Block } catch { $msg = $_.Exception.Message }
    Check ($null -ne $msg -and $msg -match $Pattern) ($What + ' (' + $msg + ')')
}

$installer = Join-Path (Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)) 'install.ps1'
$tokens = $null
$errors = $null
$ast = [Management.Automation.Language.Parser]::ParseFile($installer, [ref]$tokens, [ref]$errors)
Check ($errors.Count -eq 0) ('install.ps1 parses' + (($errors | ForEach-Object { "`n  " + $_.Extent.StartLineNumber + ': ' + $_.Message }) -join ''))

function Get-HereString([string]$Name) {
    $a = $ast.Find({
            param($n)
            $n -is [Management.Automation.Language.AssignmentStatementAst] -and
            $n.Left -is [Management.Automation.Language.VariableExpressionAst] -and
            $n.Left.VariablePath.UserPath -eq $Name
        }, $true)
    if (-not $a) { throw ('no $' + $Name + ' in install.ps1') }
    return $a.Right.Expression.Value
}

$root = Join-Path ([IO.Path]::GetTempPath()) ('pitlane-ps1-test-' + [Guid]::NewGuid().ToString('N'))
$bin = Join-Path $root 'bin'
$null = New-Item -ItemType Directory -Path $bin, (Join-Path $root 'control')
foreach ($p in @(@('OwnerScript', 'pitlane-owner.ps1'), @('TrayScript', 'pitlane-tray.ps1'))) {
    $text = Get-HereString $p[0]
    [IO.File]::WriteAllText((Join-Path $bin $p[1]), $text, (New-Object Text.UTF8Encoding $false))
    $null = [Management.Automation.Language.Parser]::ParseInput($text, [ref]$tokens, [ref]$errors)
    Check ($errors.Count -eq 0) ($p[1] + ' parses' + (($errors | ForEach-Object { "`n  " + $_.Extent.StartLineNumber + ': ' + $_.Message }) -join ''))
}

# Dot-sourced: the functions, without running the command or the icon.
. (Join-Path $bin 'pitlane-tray.ps1')
Check ($AvailFile -eq (Join-Path $root 'control\availability.yaml')) 'availability.yaml is in control\ next to bin\'

# --- schedule ---
$w = ConvertFrom-Schedule 'Sun-Fri 18:00-08:00, Sat-Sun'
$mon = [datetime]'2026-12-14' # a Monday
Check (Test-InSchedule $w $mon.AddHours(7)) 'nights and weekends: Monday 07:00 is in'
Check (-not (Test-InSchedule $w $mon.AddHours(12))) 'nights and weekends: Monday 12:00 is out'
Check ((Get-NextChange $w $mon.AddHours(12)) -eq $mon.AddHours(18)) 'nights and weekends: from Monday 12:00 the next change is 18:00'
Throws { ConvertFrom-Schedule 'Funday' } 'schedule days' 'a bad schedule throws'

# --- RFC 3339 and the timed pause ---
$t = ConvertFrom-Rfc3339 '2026-12-15T07:00:00Z'
Check ($t -eq ([datetime]::SpecifyKind([datetime]'2026-12-15T07:00:00', 'Utc')).ToLocalTime()) 'RFC 3339 with Z'
$t2 = ConvertFrom-Rfc3339 '2026-12-15T08:00:00+01:00'
Check ($t2 -eq $t) 'RFC 3339 with an offset'
Check ((ConvertFrom-Rfc3339 (ConvertTo-Rfc3339 $t)) -eq $t) 'RFC 3339 round trip'
Throws { ConvertFrom-Rfc3339 'tomorrow' } 'want a time like' 'a bad time throws'
Throws { ConvertFrom-Rfc3339 '2026-12-15T07:00:00z' } 'want a time like' 'a lowercase z is refused, as Go does'
Check ((ConvertFrom-PauseLength '1h30m').TotalMinutes -eq 90) '--for 1h30m'
Check ((ConvertFrom-PauseLength '45m').TotalMinutes -eq 45) '--for 45m'
Throws { ConvertFrom-PauseLength '0m' } 'more than zero' '--for 0m throws'
Throws { ConvertFrom-PauseLength '2 hours' } 'want hours and minutes' '--for "2 hours" throws'

$now = Get-Date
$f = New-AvailabilitySetting
$f.paused = 'now'
$f.paused_until = ConvertTo-Rfc3339 $now.AddHours(1)
$st = Get-AvailabilityState $f $now
Check ((-not $st.available) -and $st.reason -eq 'paused' -and $st.requeue -and $null -ne $st.until) 'a timed pause is paused until its end'
$st = Get-AvailabilityState $f $now.AddHours(2)
Check ($st.available) 'a timed pause ends by itself'
$f.schedule = 'Mon 00:00-00:01'
$f.paused_until = ConvertTo-Rfc3339 $mon.AddHours(11)
$st = Get-AvailabilityState $f $mon.AddHours(12)
Check ((-not $st.available) -and $st.reason -eq 'off_schedule') 'after a timed pause the schedule decides'

# --- the command and availability.yaml ---
$null = Invoke-Owner @('pause', '--for', '2h')
$g = Read-Availability
Check ($g.paused -eq 'now' -and $g.paused_until -ne '') 'pitlane pause --for 2h writes paused_until'
Check ([IO.File]::ReadAllText($AvailFile).Contains('paused_until: "')) 'paused_until is written quoted'
$null = Invoke-Owner @('pause', '--finish')
$g = Read-Availability
Check ($g.paused -eq 'finish' -and $g.paused_until -eq '') 'pitlane pause --finish drops the end'
$null = Invoke-Owner @('schedule', 'Sun-Fri 18:00-08:00, Sat-Sun', '--on-stop', 'finish')
$null = Invoke-Owner @('resume')
$g = Read-Availability
Check ($g.paused -eq '' -and $g.paused_until -eq '' -and $g.schedule -eq 'Sun-Fri 18:00-08:00, Sat-Sun' -and $g.on_stop -eq 'finish') 'resume keeps the schedule'
Throws { Invoke-Owner @('resume', '--for', '1h') } 'go with pause' 'resume --for throws'
Throws { Invoke-Owner @('schedule', '--clear', '--on-stop', 'finish') } 'go with schedule|takes no --on-stop' 'schedule --clear --on-stop throws'
# The Go agent writes paused_until like this.
[IO.File]::WriteAllText($AvailFile, "paused: now`npaused_until: `"2026-12-15T08:00:00+01:00`"`nschedule: daily`n")
$g = Read-Availability
Check ($g.paused_until -eq '2026-12-15T08:00:00+01:00') 'reads a file the agent wrote'
[IO.File]::WriteAllText($AvailFile, "paused_until: `"2026-12-15T08:00:00+01:00`"`n")
Throws { Read-Availability } 'without paused' 'paused_until without paused throws'
# A broken file: status refuses, a change writes it afresh.
[IO.File]::WriteAllText($AvailFile, "paused: sometimes`n")
Throws { Invoke-Owner @('status') } 'paused "sometimes"' 'status of a broken file throws'
$null = Invoke-Owner @('pause')
Check ((Read-Availability).paused -eq 'now') 'pause over a broken file writes it afresh'

# A file that does not read is never written afresh; a broken one is.
Check (Test-ReadFailure (New-Object IO.IOException 'busy')) 'an I/O error is a read failure'
Check (Test-ReadFailure (New-Object Management.Automation.MethodInvocationException 'x', (New-Object UnauthorizedAccessException 'no'))) 'an access error inside is a read failure'
Check (-not (Test-ReadFailure (New-Object Exception 'paused "x": want now or finish'))) 'a parse error is not'

# --- the hours grid ---
$grid = ConvertTo-HourGrid 'Sun-Fri 18:00-08:00, Sat-Sun'
Check ($grid[0, 7] -and -not $grid[0, 8] -and $grid[0, 18] -and $grid[5, 12] -and $grid[6, 12]) 'grid: nights and weekends'
$text = ConvertFrom-HourGrid $grid
$back = ConvertTo-HourGrid $text
$same = $true
for ($r = 0; $r -lt 7; $r++) { for ($h = 0; $h -lt 24; $h++) { if ($grid[$r, $h] -ne $back[$r, $h]) { $same = $false } } }
Check $same ('grid round trip (' + $text + ')')
$ws = ConvertFrom-Schedule $text
$sameNow = $true
for ($m = 0; $m -lt 7 * 24 * 60; $m += 30) {
    $at = $mon.AddMinutes($m)
    if ((Test-InSchedule $w $at) -ne (Test-InSchedule $ws $at)) { $sameNow = $false }
}
Check $sameNow 'the grid''s text means the same hours as the preset'
Check ($null -eq (ConvertTo-HourGrid 'Mon 18:30-22:00')) 'minutes: no grid (shown as text, never rounded)'
Check ((ConvertFrom-HourGrid (ConvertTo-HourGrid '')) -eq '') 'all hours: no schedule'
Check ((ConvertFrom-HourGrid (ConvertTo-HourGrid 'Mon-Fri 09:00-17:00')) -eq 'Mon-Fri 09:00-17:00') 'office hours stay as written'
Check ((ConvertFrom-HourGrid (ConvertTo-HourGrid 'Mon 22:00-24:00')) -eq 'Mon 22:00-24:00') 'a run to midnight'
Throws { ConvertFrom-HourGrid (New-Object 'bool[,]' 7, 24) } 'no hours chosen' 'no hours throws'
Check ((Get-NextMorning ([datetime]'2026-12-14T07:00')) -eq [datetime]'2026-12-14T08:00') 'next 08:00, before it'
Check ((Get-NextMorning ([datetime]'2026-12-14T09:00')) -eq [datetime]'2026-12-15T08:00') 'next 08:00, after it'

# --- the tray's status (no task named Pitlane here: not visible) ---
[IO.File]::WriteAllText($AvailFile, "paused: finish`n")
$s = Get-TrayStatus
Check ($s.kind -eq 'paused' -and $s.paused -and $s.detail -ne '') 'tray: paused, running jobs finish'
[IO.File]::WriteAllText($AvailFile, "paused: sometimes`n")
Check ((Get-TrayStatus).kind -eq 'problem') 'tray: a broken file is a problem'
Remove-Item -LiteralPath $AvailFile
Check ((Get-TrayStatus).kind -eq 'working') 'tray: no file, takes jobs'
Add-Type -AssemblyName System.Drawing
$icon = New-StatusIcon ([Drawing.Color]::Green) $false
Check ($icon.Width -gt 0) 'tray: draws its icon'

# --- the launcher compiles ---
$launcher = Join-Path $bin 'pitlane-tray.exe'
Add-Type -TypeDefinition (Get-HereString 'TrayLauncherSource') -OutputAssembly $launcher -OutputType WindowsApplication
Check (Test-Path -LiteralPath $launcher) 'the tray launcher compiles'

Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
if ($failures.Count -gt 0) {
    Write-Host ('' + $failures.Count + ' failed')
    exit 1
}
Write-Host 'all passed'
