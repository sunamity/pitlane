# Pitlane machine installer for Windows: makes this PC a Pitlane machine with one line, pasted
# into PowerShell run as administrator. The server's join page prints it:
#
#   $env:PITLANE_SERVER='http://pitlane.example.ts.net:7420'; $env:PITLANE_JOIN_URL='https://pitlane.example.com'; $env:PITLANE_JOIN_CODE='plj_...'; irm https://pitlane.example.com/join/install.ps1 | iex
#
# The agent does not run on Windows itself. It runs as the normal Linux agent in a WSL2 distro
# named "pitlane", set up by the Linux installer (install.sh --yes, fetched from
# $PITLANE_JOIN_URL/join/install.sh), which installs Tailscale and Docker Engine in the distro,
# signs in to Tailscale, installs pitlane and its systemd service, and joins.
#
# So that the machine works with nobody logged in to Windows, across reboots, this script:
#   - installs WSL if needed (then asks for a reboot: paste the same line again afterwards);
#   - creates a hidden local account "pitlane" (not an administrator) with a random password that
#     is never shown or saved; only Task Scheduler keeps it. Re-running sets a new one;
#   - writes C:\ProgramData\Pitlane: the runner script and a copy of this installer, which only
#     SYSTEM and Administrators may change, and state\ (join.env, install.log, the distro's
#     disk), the only place the account pitlane may write;
#   - gives the PC's owner (the user who ran this) the command `pitlane` (bin\pitlane.cmd, on the
#     machine PATH): pitlane status | pause [--finish] | resume | schedule "Sun-Fri 18:00-08:00,
#     Sat-Sun" [--on-stop requeue|finish] | schedule --clear. It writes control\availability.yaml,
#     which only that user and administrators may change; the distro sees control\ read-only;
#   - registers the scheduled task "Pitlane" that runs pitlane-wsl.ps1 as that account at
#     startup, whether anyone is logged on or not. The runner imports Ubuntu 24.04 as the distro
#     "pitlane" (once), runs install.sh in it while join.env exists, and keeps the distro running.
#   - follows install.log until the machine has joined.
#
# Environment (the join page sets these):
#   PITLANE_SERVER        the server's URL, e.g. https://203.0.113.7 (or a tailnet URL)
#   PITLANE_SERVER_PIN    optional: the server's TLS key pin (sha256//...) for a self-signed
#                         certificate; install.sh in the distro trusts only that key
#   PITLANE_JOIN_URL      the server's public URL; serves /join/install.sh and /join/install.ps1
#   PITLANE_JOIN_CODE     the one-time join code (secret: never printed, never on a command line)
#   PITLANE_INSTALL_ARGS  optional: --name NAME, --cpus N, --memory SIZE, --label L for install.sh
#   PITLANE_ACTION        optional: install (default), status or uninstall
#
# Saved as a file it also takes switches:
#   powershell -NoProfile -ExecutionPolicy Bypass -File install.ps1 [-Status | -Uninstall]
# The installer keeps a copy as C:\ProgramData\Pitlane\install.ps1 for exactly that.
#
# Re-running it is safe. It needs Windows 10 2004 (build 19041) or later, x64 or ARM64, and
# hardware virtualization turned on. Docker Desktop and Tailscale for Windows are not needed and
# not installed. This file is ASCII only and must run on Windows PowerShell 5.1.

[Diagnostics.CodeAnalysis.SuppressMessageAttribute('PSAvoidUsingWriteHost', '', Justification = 'An interactive installer talks to the console.')]
[Diagnostics.CodeAnalysis.SuppressMessageAttribute('PSAvoidUsingConvertToSecureStringWithPlainText', '', Justification = 'The random account password exists only in memory, to hand to New-LocalUser.')]
param(
    [switch]$Uninstall,
    [switch]$Status
)

$PitlaneRoot = Join-Path $env:ProgramData 'Pitlane'
$PitlaneTask = 'Pitlane'
$PitlaneUninstallTask = 'Pitlane-Uninstall'
$PitlaneAccount = 'pitlane'
$PitlaneDistro = 'pitlane'
$PitlaneState = Join-Path $PitlaneRoot 'state'
$PitlaneLog = Join-Path $PitlaneState 'install.log'
$PitlaneControl = Join-Path $PitlaneRoot 'control'
$PitlaneBin = Join-Path $PitlaneRoot 'bin'
$PitlaneTrayTask = 'Pitlane tray'
$PitlaneWsl = Join-Path $env:SystemRoot 'System32\wsl.exe'
$SidSystem = 'S-1-5-18'
$SidAdministrators = 'S-1-5-32-544'
$SidUsers = 'S-1-5-32-545'
# Empty under `irm ... | iex`; the script's path when run as a file.
$PitlaneSelf = $PSCommandPath
# The server's TLS key pin (curl's --pinnedpubkey form): sha256// and a base64 SHA-256.
$PinPattern = '^sha256//[A-Za-z0-9+/]{43}=$'

# ---------------------------------------------------------------------------------------------
# The runner: C:\ProgramData\Pitlane\pitlane-wsl.ps1, started by the task through
# pitlane-wsl.cmd as the account pitlane, with no console and nobody watching. Everything it
# does goes to install.log. It must not contain a line starting with '@ (it ends this string).
# ---------------------------------------------------------------------------------------------
$RunnerScript = @'
# pitlane-wsl.ps1: written by the Pitlane installer (install.ps1); rewritten on every install.
# Started by the scheduled task "Pitlane" (pitlane-wsl.cmd) as the local account pitlane, at
# startup and every 5 minutes (ignored while it runs). It
#   1. writes %USERPROFILE%\.wslconfig so WSL never stops the VM for idleness;
#   2. imports Ubuntu 24.04 as the WSL distro "pitlane" unless this account has it;
#   3. keeps /etc/wsl.conf in the distro: systemd on, root the default user, Windows drives not
#      mounted (nothing here needs /mnt/c), the time zone Windows'; and one line in /etc/fstab
#      that mounts only control\ (the owner's availability.yaml) read-only at /etc/pitlane-owner,
#      linked as the agent's /root/.config/pitlane/availability.yaml;
#   4. while join.env exists: runs the Linux installer (install.sh --yes) in the distro with the
#      join values in its environment; logs PITLANE-JOINED and deletes join.env on success.
#      After 3 failures with the same join.env it renames it join.env.failed and stops trying;
#   5. keeps the distro running (sleep infinity) until that ends, then exits 1 so the task
#      starts it again.
# A failure logs "PITLANE-FAILED: reason" and exits 1. It writes only in state\ (the one folder
# this account may change; the folder above is the administrators').

$ErrorActionPreference = 'Continue'
Set-StrictMode -Version 2

$Root = Split-Path -Parent $MyInvocation.MyCommand.Path
# The server's TLS key pin (curl's --pinnedpubkey form), as join.env may carry it.
$PinPattern = '^sha256//[A-Za-z0-9+/]{43}=$'
$State = Join-Path $Root 'state'
$Log = Join-Path $State 'install.log'
$JoinEnv = Join-Path $State 'join.env'
$Attempts = Join-Path $State 'join.attempts'
$Distro = 'pitlane'
$DistroDir = Join-Path $State 'distro'
# The owner's folder: read (mounted read-only in the distro), never written, by the runner.
$ControlDir = Join-Path $Root 'control'
$OwnerMount = '/etc/pitlane-owner'
$Wsl = Join-Path $env:SystemRoot 'System32\wsl.exe'
$Curl = Join-Path $env:SystemRoot 'System32\curl.exe'
$MaxJoinAttempts = 3
$Utf8 = New-Object System.Text.UTF8Encoding $false
$env:WSL_UTF8 = '1'
try { [Console]::OutputEncoding = $Utf8 } catch { $null = $_ }

function Add-LogLine([string]$Message) {
    $line = (Get-Date -Format 'yyyy-MM-dd HH:mm:ss') + ' ' + $Message + "`r`n"
    for ($i = 0; $i -lt 5; $i++) {
        try { [IO.File]::AppendAllText($Log, $line, $Utf8); return } catch { Start-Sleep -Milliseconds 200 }
    }
}

# Keep install.log under 5 MB: keep its last 1 MB.
function Limit-Log {
    try {
        $f = Get-Item -LiteralPath $Log -ErrorAction Stop
        if ($f.Length -le 5MB) { return }
        $fs = [IO.File]::Open($Log, 'Open', 'Read', 'ReadWrite')
        try {
            $keep = 1MB
            $null = $fs.Seek(-$keep, 'End')
            $buf = New-Object byte[] $keep
            $n = $fs.Read($buf, 0, $keep)
        } finally { $fs.Close() }
        $text = $Utf8.GetString($buf, 0, $n)
        $cut = $text.IndexOf("`n")
        if ($cut -ge 0) { $text = $text.Substring($cut + 1) }
        [IO.File]::WriteAllText($Log, "(install.log trimmed to its last 1 MB)`r`n" + $text, $Utf8)
    } catch { $null = $_ }
}

function ConvertTo-CleanLine($Item) {
    return ([string]$Item) -replace "`0", '' -replace "`r", ''
}

# Invoke-Logged FILE ARGS: runs a program, logs its output line by line as it comes, returns its
# exit code. Lines also go to $script:Captured.
function Invoke-Logged([string]$File, [string[]]$ArgList) {
    $script:Captured = New-Object System.Collections.Generic.List[string]
    & $File @ArgList 2>&1 | ForEach-Object {
        $s = ConvertTo-CleanLine $_
        if ($s.Trim() -ne '') {
            $script:Captured.Add($s)
            Add-LogLine ('  | ' + $s)
        }
    }
    return $LASTEXITCODE
}

# Invoke-InDistro NAME LINES [ARGS] [EXTRAENV]: runs a shell script as root in the distro. The
# script travels base64-encoded in the environment (WSLENV, /u: Windows to Linux only), never
# on the command line, and so do the names in EXTRAENV. ARGS must be plain words (validated).
function Invoke-InDistro([string]$Name, [string[]]$Lines, [string[]]$ScriptArgs = @(), [string[]]$ExtraEnv = @()) {
    $text = ($Lines -join "`n") + "`n"
    $env:PITLANE_STEP = [Convert]::ToBase64String($Utf8.GetBytes($text))
    $names = @('PITLANE_STEP') + $ExtraEnv
    $env:WSLENV = (($names | ForEach-Object { $_ + '/u' }) -join ':')
    $sh = 'umask 077; mkdir -p /root/.pitlane; printf %s $PITLANE_STEP | base64 -d >/root/.pitlane/' + $Name + '.sh; exec /bin/sh /root/.pitlane/' + $Name + '.sh $*'
    $argList = @('-d', $Distro, '-u', 'root', '--cd', '/', '--exec', '/bin/sh', '-c', $sh, $Name) + $ScriptArgs
    try {
        return (Invoke-Logged $Wsl $argList)
    } finally {
        Remove-Item Env:\PITLANE_STEP -ErrorAction SilentlyContinue
        Remove-Item Env:\WSLENV -ErrorAction SilentlyContinue
    }
}

function Get-NativeArch {
    $a = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE
    switch ($a) {
        'AMD64' { return 'amd64' }
        'ARM64' { return 'arm64' }
        default { throw "unsupported CPU architecture $a" }
    }
}

# Test-Distro: is the distro registered for this account? (Read from the registry: wsl.exe's
# messages are localized.)
function Test-Distro {
    $key = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Lxss'
    if (-not (Test-Path $key)) { return $false }
    foreach ($k in @(Get-ChildItem $key -ErrorAction SilentlyContinue)) {
        $p = Get-ItemProperty -LiteralPath $k.PSPath -ErrorAction SilentlyContinue
        if ($p -and $p.PSObject.Properties['DistributionName'] -and $p.DistributionName -eq $Distro) { return $true }
    }
    return $false
}

function Invoke-Download([string]$Url, [string]$Dest) {
    if (Test-Path $Curl) {
        $code = Invoke-Logged $Curl @('-fsSL', '--retry', '5', '--retry-delay', '10', '-o', $Dest, $Url)
        return ($code -eq 0)
    }
    try {
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
        (New-Object Net.WebClient).DownloadFile($Url, $Dest)
        return $true
    } catch {
        Add-LogLine ('  | ' + $_.Exception.Message)
        return $false
    }
}

# Get-UbuntuImage: downloads Ubuntu 24.04's WSL image for this CPU and checks it against the
# SHA256SUMS published next to it. Candidates in order: the newest 24.04.x point release's .wsl
# image, then the cloud-images build (a gzipped root filesystem, like the .wsl).
function Get-UbuntuImage([string]$Dir) {
    $arch = Get-NativeArch
    if ($arch -eq 'amd64') { $release = 'https://releases.ubuntu.com/noble/' } else { $release = 'https://cdimage.ubuntu.com/ubuntu/releases/noble/release/' }
    $candidates = @(
        @{ Base = $release; Pattern = '^ubuntu-24\.04(\.(\d+))?-wsl-' + $arch + '\.wsl$' },
        @{ Base = 'https://cloud-images.ubuntu.com/wsl/releases/24.04/current/'; Pattern = '^ubuntu-noble-wsl-' + $arch + '-wsl\.rootfs\.tar\.gz$' }
    )
    $null = New-Item -ItemType Directory -Force -Path $Dir
    foreach ($c in $candidates) {
        $sums = Join-Path $Dir 'SHA256SUMS'
        Add-LogLine ('Fetching ' + $c.Base + 'SHA256SUMS')
        if (-not (Invoke-Download ($c.Base + 'SHA256SUMS') $sums)) { continue }
        $best = $null; $bestHash = $null; $bestRank = -1
        foreach ($l in [IO.File]::ReadAllLines($sums)) {
            if ($l -notmatch '^([0-9a-fA-F]{64}) [ *](\S+)$') { continue }
            $hash = $Matches[1]; $file = $Matches[2]
            if ($file -notmatch $c.Pattern) { continue }
            $rank = 0
            if ($Matches.Count -gt 2 -and $Matches[2]) { $rank = [int]$Matches[2] }
            if ($rank -gt $bestRank) { $best = $file; $bestHash = $hash.ToLowerInvariant(); $bestRank = $rank }
        }
        if (-not $best) { Add-LogLine ('  no image for ' + $arch + ' listed there'); continue }
        # A .wsl image is a gzipped tar; --import is given it under that name.
        $dest = Join-Path $Dir ($best -replace '\.wsl$', '.tar.gz')
        if ((Test-Path $dest) -and ((Get-FileHash -Algorithm SHA256 -LiteralPath $dest).Hash.ToLowerInvariant() -eq $bestHash)) {
            Add-LogLine ('Already downloaded: ' + $best)
            return $dest
        }
        Add-LogLine ('Downloading ' + $c.Base + $best + ' (about 400 MB)')
        if (-not (Invoke-Download ($c.Base + $best) $dest)) { continue }
        $got = (Get-FileHash -Algorithm SHA256 -LiteralPath $dest).Hash.ToLowerInvariant()
        if ($got -ne $bestHash) {
            Add-LogLine ('  checksum mismatch for ' + $best + ' (SHA256SUMS: ' + $bestHash + ', downloaded: ' + $got + ')')
            Remove-Item -LiteralPath $dest -Force -ErrorAction SilentlyContinue
            continue
        }
        Add-LogLine '  checksum verified'
        return $dest
    }
    throw 'could not download a verified Ubuntu 24.04 WSL image (see above)'
}

function Install-Distro {
    $vhdx = Join-Path $DistroDir 'ext4.vhdx'
    if (Test-Path $vhdx) {
        # A disk without a registration (e.g. the registry entry was lost): adopt it.
        Add-LogLine ('Registering the existing distro disk ' + $vhdx)
        if ((Invoke-Logged $Wsl @('--import-in-place', $Distro, $vhdx)) -eq 0) { return }
        $aside = $vhdx + '.broken-' + (Get-Date -Format 'yyyyMMddHHmmss')
        Add-LogLine ('  could not register it; moving it aside as ' + $aside)
        Move-Item -LiteralPath $vhdx -Destination $aside -Force
    }
    $dl = Join-Path $State 'download'
    $image = Get-UbuntuImage $dl
    $null = New-Item -ItemType Directory -Force -Path $DistroDir
    Add-LogLine ('Importing the WSL distro ' + $Distro + ' into ' + $DistroDir)
    $code = Invoke-Logged $Wsl @('--import', $Distro, $DistroDir, $image, '--version', '2')
    if ($code -ne 0) {
        throw ('wsl.exe --import failed (exit code ' + $code + '). Is virtualization turned on in the firmware (BIOS/UEFI) and is "Virtual Machine Platform" enabled?')
    }
    Remove-Item -LiteralPath $dl -Recurse -Force -ErrorAction SilentlyContinue
    Add-LogLine ('Imported the distro ' + $Distro)
}

function Set-WslConfig {
    $path = Join-Path $env:USERPROFILE '.wslconfig'
    $want = "# Written by Pitlane (pitlane-wsl.ps1) for this account.`r`n[wsl2]`r`nvmIdleTimeout=-1`r`n"
    $have = $null
    if (Test-Path -LiteralPath $path) { $have = [IO.File]::ReadAllText($path) }
    if ($have -ceq $want) { return }
    [IO.File]::WriteAllText($path, $want, $Utf8)
    Add-LogLine ('Wrote ' + $path + ' (vmIdleTimeout=-1)')
    # This account's WSL VM only; it applies the new setting.
    $null = Invoke-Logged $Wsl @('--shutdown')
}

function Set-WslConf {
    $conf = @(
        '# Written by Pitlane (pitlane-wsl.ps1); rewritten on every start.',
        '[boot]',
        'systemd=true',
        '',
        '[user]',
        'default=root',
        '',
        '# No C:\ (or any Windows drive) under /mnt: nothing in the distro needs Windows files.',
        '# /etc/fstab is read: its Pitlane line mounts only the owner''s control folder, read-only.',
        '# Interop stays on (WSLENV carries the join values in); Windows paths stay off $PATH.',
        '[automount]',
        'enabled=false',
        'mountFsTab=true',
        '',
        '[interop]',
        'appendWindowsPath=false',
        '',
        '# The schedule in availability.yaml is in local time: the same as Windows''.',
        '[time]',
        'useWindowsTimezone=true'
    )
    $env:PITLANE_WSLCONF = [Convert]::ToBase64String($Utf8.GetBytes(($conf -join "`n") + "`n"))
    $fstab = Get-OwnerFstabLine
    $env:PITLANE_FSTAB = ''
    if ($fstab) { $env:PITLANE_FSTAB = [Convert]::ToBase64String($Utf8.GetBytes("# Pitlane: the machine owner's availability.yaml (pitlane-wsl.ps1 keeps this line)`n" + $fstab + "`n")) }
    $lines = @(
        'set -eu',
        'changed=',
        'printf %s "$PITLANE_WSLCONF" | base64 -d >/etc/wsl.conf.pitlane',
        'if cmp -s /etc/wsl.conf.pitlane /etc/wsl.conf; then',
        '  rm -f /etc/wsl.conf.pitlane',
        'else',
        '  mv -f /etc/wsl.conf.pitlane /etc/wsl.conf',
        '  echo "wsl.conf: changed"',
        '  changed=1',
        'fi',
        '# /etc/fstab: its other lines as they are, then Pitlane''s own.',
        ('mkdir -p ' + $OwnerMount),
        'touch /etc/fstab',
        ('sed -e ''/^# Pitlane: /d'' -e ''\#[[:space:]]' + $OwnerMount + '[[:space:]]#d'' /etc/fstab >/etc/fstab.pitlane'),
        'if [ -s /etc/fstab.pitlane ]; then if [ -n "$(tail -c 1 /etc/fstab.pitlane)" ]; then echo >>/etc/fstab.pitlane; fi; fi',
        'printf %s "${PITLANE_FSTAB:-}" | base64 -d >>/etc/fstab.pitlane',
        'if cmp -s /etc/fstab.pitlane /etc/fstab; then',
        '  rm -f /etc/fstab.pitlane',
        'else',
        '  mv -f /etc/fstab.pitlane /etc/fstab',
        '  echo "fstab: changed"',
        '  changed=1',
        'fi',
        'if [ -n "$changed" ]; then echo "distro config: changed"; else echo "distro config: unchanged"; fi'
    )
    try {
        $code = Invoke-InDistro 'wslconf' $lines @() @('PITLANE_WSLCONF', 'PITLANE_FSTAB')
    } finally {
        Remove-Item Env:\PITLANE_WSLCONF, Env:\PITLANE_FSTAB -ErrorAction SilentlyContinue
    }
    if ($code -ne 0) { throw ('could not write /etc/wsl.conf and /etc/fstab in the distro (exit code ' + $code + ')') }
    if ($script:Captured -contains 'distro config: changed') {
        Add-LogLine 'Restarting the distro for the new /etc/wsl.conf and /etc/fstab'
        $null = Invoke-Logged $Wsl @('--terminate', $Distro)
    }
}

# Get-OwnerFstabLine: the /etc/fstab line that mounts control\ (and nothing else of Windows)
# read-only. fstab(5) escapes: a backslash is \134 and a space \040 (the mount helper gets
# C:\ProgramData\Pitlane\control back). The path also travels inside the 9p mount options, where
# , and ; would split it: such a path is not mounted ($null).
function Get-OwnerFstabLine {
    if ($ControlDir -cnotmatch '^[A-Za-z]:\\[A-Za-z0-9 ._()\\-]+$') {
        Add-LogLine ('warning: not mounting ' + $ControlDir + ' in the distro (characters /etc/fstab cannot carry): pitlane pause and schedule have no effect')
        return $null
    }
    $sb = New-Object Text.StringBuilder
    foreach ($ch in $ControlDir.ToCharArray()) {
        if ($ch -eq [char]'\') { $null = $sb.Append('\134') } elseif ($ch -eq [char]' ') { $null = $sb.Append('\040') } else { $null = $sb.Append($ch) }
    }
    # nofail: a failed mount must not fail the boot; Set-OwnerLink reports it.
    return ($sb.ToString() + ' ' + $OwnerMount + ' drvfs ro,noexec,nosuid,nodev,nofail 0 0')
}

# Set-OwnerLink: after boot, checks that control\ is mounted read-only (as systemd, and so the
# agent, sees it), and links the agent's availability.yaml to the owner's. Without the mount the
# link dangles, which the agent reads as no file: always available. So that is logged loudly.
function Set-OwnerLink {
    $lines = @(
        'set -u',
        ('m=' + $OwnerMount),
        'l=/root/.config/pitlane/availability.yaml',
        '# In the mount namespace of systemd (pid 1), where the agent runs.',
        'if nsenter -t 1 -m -- true 2>/dev/null; then in1() { nsenter -t 1 -m -- "$@"; }; else in1() { "$@"; }; fi',
        'if ! in1 mountpoint -q $m; then in1 mount $m 2>&1; fi',
        'if in1 mountpoint -q $m; then',
        '  if in1 findmnt -n -o OPTIONS --mountpoint $m | tr , "\n" | grep -qx ro; then',
        '    echo "owner control folder: mounted read-only at $m"',
        '  else',
        '    in1 mount -o remount,ro $m',
        '    echo "owner control folder: remounted read-only at $m"',
        '  fi',
        'else',
        '  echo "warning: the owner control folder is not mounted at $m: pitlane pause and schedule on Windows have no effect"',
        'fi',
        'mkdir -p /root/.config/pitlane',
        'if [ "$(readlink $l)" != "$m/availability.yaml" ]; then',
        '  if [ -L $l ]; then rm -f $l; elif [ -e $l ]; then mv -f $l $l.replaced-$(date +%Y%m%d%H%M%S); echo "moved the old $l aside"; fi',
        '  ln -s $m/availability.yaml $l',
        '  echo "linked $l to $m/availability.yaml"',
        'fi',
        'echo "time zone: $(readlink /etc/localtime) ($(date +%Z%z))"'
    )
    $code = Invoke-InDistro 'owner' $lines
    if ($code -ne 0) { Add-LogLine ('warning: linking the owner''s availability.yaml failed (exit code ' + $code + ')') }
}

function Wait-Systemd {
    $lines = @(
        'i=0',
        's=',
        'while [ $i -lt 120 ]; do',
        '  s=$(systemctl is-system-running 2>/dev/null)',
        '  case $s in running|degraded) echo "systemd: $s"; exit 0 ;; esac',
        '  i=$((i + 1))',
        '  sleep 1',
        'done',
        'if [ -d /run/systemd/system ]; then echo "systemd: still $s after 2 minutes; going on"; exit 0; fi',
        'echo "systemd is not running in the distro (is [boot] systemd=true in /etc/wsl.conf honoured?)"',
        'exit 1'
    )
    $code = Invoke-InDistro 'systemd' $lines
    if ($code -ne 0) { throw 'systemd did not start in the distro' }
}

# Read-JoinEnv: the PITLANE_* values of join.env, validated again (it is only a file).
function Read-JoinEnv {
    $v = @{}
    foreach ($l in [IO.File]::ReadAllLines($JoinEnv)) {
        if ($l -match '^(PITLANE_SERVER|PITLANE_SERVER_PIN|PITLANE_JOIN_URL|PITLANE_JOIN_CODE|PITLANE_INSTALL_ARGS)=(.*)$') { $v[$Matches[1]] = $Matches[2] }
    }
    $url = '^https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$'
    if (-not ($v['PITLANE_SERVER'] -match $url)) { throw 'join.env: PITLANE_SERVER is missing or not an http(s) URL' }
    if (-not ($v['PITLANE_JOIN_URL'] -match $url)) { throw 'join.env: PITLANE_JOIN_URL is missing or not an http(s) URL' }
    if (-not ($v['PITLANE_JOIN_CODE'] -match '^[A-Za-z0-9_.~-]{8,256}$')) { throw 'join.env: PITLANE_JOIN_CODE is missing or malformed' }
    if ($v['PITLANE_SERVER_PIN'] -and -not ($v['PITLANE_SERVER_PIN'] -cmatch $PinPattern)) { throw 'join.env: PITLANE_SERVER_PIN is malformed' }
    $words = @()
    if ($v['PITLANE_INSTALL_ARGS']) { $words = @($v['PITLANE_INSTALL_ARGS'] -split '\s+' | Where-Object { $_ -ne '' }) }
    if ($words.Count % 2 -ne 0) { throw 'join.env: PITLANE_INSTALL_ARGS must be pairs of an option and a value' }
    for ($i = 0; $i -lt $words.Count; $i += 2) {
        if ($words[$i] -cnotmatch '^--(name|cpus|memory|label)$' -or $words[$i + 1] -notmatch '^[A-Za-z0-9._:/-]+$' -or $words[$i + 1].StartsWith('-')) {
            throw ('join.env: PITLANE_INSTALL_ARGS: not allowed: ' + $words[$i])
        }
    }
    $v['Args'] = $words
    return $v
}

function Get-FailureCount([string]$Hash) {
    if (-not (Test-Path -LiteralPath $Attempts)) { return 0 }
    $l = @([IO.File]::ReadAllLines($Attempts))
    if ($l.Count -ge 2 -and $l[0] -eq $Hash) { return [int]$l[1] }
    return 0
}

function Invoke-Join {
    $hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $JoinEnv).Hash
    $failures = Get-FailureCount $hash
    $reason = $null
    try {
        $v = Read-JoinEnv
    } catch {
        $reason = $_.Exception.Message
        $v = $null
    }
    if ($v) {
        Add-LogLine ((@('Running the Linux installer in the distro: install.sh --server', $v['PITLANE_SERVER'], '--yes') + $v['Args']) -join ' ')
        Add-LogLine '  (the join code is in its environment, not shown)'
        $lines = @(
            'exec 2>&1',
            'set -u',
            ': "${PITLANE_SERVER:?is not set}" "${PITLANE_JOIN_URL:?is not set}" "${PITLANE_JOIN_CODE:?is not set}"',
            '# PITLANE_SERVER_PIN (optional) is read by install.sh itself: the server key it trusts.',
            'need=',
            'for t in curl ssh-keygen; do',
            '  if ! command -v $t >/dev/null 2>&1; then need=1; fi',
            'done',
            'if [ -n "$need" ]; then',
            '  echo "Installing curl and openssh-client"',
            '  apt-get update -q',
            '  DEBIAN_FRONTEND=noninteractive apt-get install -y -q curl ca-certificates openssh-client',
            'fi',
            'd=$(mktemp -d)',
            'trap "rm -rf $d" EXIT',
            'echo "Downloading $PITLANE_JOIN_URL/join/install.sh"',
            'if ! curl -fsSL --retry 5 --retry-delay 5 -o "$d/install.sh" "$PITLANE_JOIN_URL/join/install.sh"; then',
            '  echo "error: cannot download $PITLANE_JOIN_URL/join/install.sh"',
            '  exit 3',
            'fi',
            'sh "$d/install.sh" --server "$PITLANE_SERVER" --yes "$@" </dev/null'
        )
        $env:PITLANE_SERVER = $v['PITLANE_SERVER']
        $env:PITLANE_JOIN_URL = $v['PITLANE_JOIN_URL']
        $env:PITLANE_JOIN_CODE = $v['PITLANE_JOIN_CODE']
        $pass = @('PITLANE_SERVER', 'PITLANE_JOIN_URL', 'PITLANE_JOIN_CODE')
        if ($v['PITLANE_SERVER_PIN']) {
            $env:PITLANE_SERVER_PIN = $v['PITLANE_SERVER_PIN']
            $pass += 'PITLANE_SERVER_PIN'
        }
        try {
            $code = Invoke-InDistro 'join' $lines $v['Args'] $pass
        } finally {
            Remove-Item Env:\PITLANE_JOIN_CODE, Env:\PITLANE_JOIN_URL, Env:\PITLANE_SERVER, Env:\PITLANE_SERVER_PIN -ErrorAction SilentlyContinue
        }
        if ($code -eq 0) {
            Remove-Item -LiteralPath $JoinEnv, $Attempts -Force -ErrorAction SilentlyContinue
            Add-LogLine 'PITLANE-JOINED'
            return
        }
        $reason = 'install.sh exited with code ' + $code
        $err = @($script:Captured | Where-Object { $_ -match '^error: ' })
        if ($err.Count -gt 0) { $reason = $err[$err.Count - 1].Substring(7) }
    }
    $failures++
    if ($failures -ge $MaxJoinAttempts) {
        # join.env.failed keeps the rest for diagnostics, not the join code.
        $failed = $JoinEnv + '.failed'
        $kept = @([IO.File]::ReadAllLines($JoinEnv) | ForEach-Object { if ($_ -match '^PITLANE_JOIN_CODE=') { 'PITLANE_JOIN_CODE=(removed)' } else { $_ } })
        [IO.File]::WriteAllText($failed, (($kept -join "`r`n") + "`r`n"), $Utf8)
        Remove-Item -LiteralPath $JoinEnv, $Attempts -Force -ErrorAction SilentlyContinue
        Add-LogLine ('PITLANE-FAILED: ' + $reason + ' (attempt ' + $failures + ' of ' + $MaxJoinAttempts + '; join.env renamed to join.env.failed without the join code, not retrying: paste the install line again, with a new join code if it was the code)')
        return
    }
    [IO.File]::WriteAllText($Attempts, $hash + "`r`n" + $failures + "`r`n", $Utf8)
    Add-LogLine ('PITLANE-FAILED: ' + $reason + ' (attempt ' + $failures + ' of ' + $MaxJoinAttempts + '; retrying in about a minute)')
    exit 1
}

try {
    Limit-Log
    Add-LogLine ('pitlane-wsl.ps1 started as ' + $env:USERDOMAIN + '\' + $env:USERNAME + ' (pid ' + $PID + ')')
    Set-WslConfig
    if (-not (Test-Distro)) { Install-Distro }
    Set-WslConf
    Wait-Systemd
    Set-OwnerLink
    if (Test-Path -LiteralPath $JoinEnv) { Invoke-Join }
    Add-LogLine 'Keeping the distro running'
    $code = Invoke-Logged $Wsl @('-d', $Distro, '-u', 'root', '--cd', '/', '--exec', '/bin/sleep', 'infinity')
    Add-LogLine ('The distro stopped (exit code ' + $code + '); the task starts it again')
    exit 1
} catch {
    Add-LogLine ('PITLANE-FAILED: ' + $_.Exception.Message + ' (retrying in about a minute)')
    exit 1
}
'@

# The task runs this wrapper: tasks that run whether a user is logged on or not are reported to
# behave better through a .cmd than with powershell.exe as the action. It passes the exit code on.
$RunnerCmd = @(
    '@echo off',
    'rem Written by the Pitlane installer (install.ps1). Run by the scheduled task "Pitlane".',
    '"%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "%~dp0pitlane-wsl.ps1"',
    'exit /b %ERRORLEVEL%'
) -join "`r`n"

# ---------------------------------------------------------------------------------------------
# The owner's command: C:\ProgramData\Pitlane\bin\pitlane-owner.ps1, run by bin\pitlane.cmd (bin\
# is on the machine PATH) from the PC owner's normal, non-elevated PowerShell or cmd. (Not named
# pitlane.ps1: PowerShell would pick a pitlane.ps1 on PATH before pitlane.cmd, and the default
# execution policy refuses it.) It must not contain a line starting with '@.
# ---------------------------------------------------------------------------------------------
$OwnerScript = @'
# pitlane-owner.ps1: written by the Pitlane installer (install.ps1); rewritten on every install.
# Run by pitlane.cmd: when this PC takes Pitlane jobs, set by its owner.
#   pitlane [availability] status | pause [--finish] [--for 2h] | resume
#   pitlane [availability] schedule "Sun-Fri 18:00-08:00, Sat-Sun" [--on-stop requeue|finish]
#   pitlane [availability] schedule --clear
# It writes ..\control\availability.yaml. The Pitlane agent in the WSL distro reads that file
# (mounted read-only at /etc/pitlane-owner) every 15 seconds. The file's format and the schedule
# grammar are the agent's (Go: internal/availability); keep this in step with it.
# pitlane-tray.ps1 dot-sources this file for its functions: then the command does not run.

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 2

$Root = Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)
$Control = Join-Path $Root 'control'
$AvailFile = Join-Path $Control 'availability.yaml'
$TaskName = 'Pitlane'
$Inv = [Globalization.CultureInfo]::InvariantCulture
$DayNumbers = @{ 'sun' = 0; 'mon' = 1; 'tue' = 2; 'wed' = 3; 'thu' = 4; 'fri' = 5; 'sat' = 6 }

# --- The schedule: a port of the agent's ParseSchedule, In and Next. -------------------------

# ConvertFrom-Clock "HH:MM": minutes from midnight, 00:00 to 24:00. Like Go's strconv.Atoi,
# each part may have a sign and any number of digits ("8:00" and "+8:5" are accepted).
function ConvertFrom-Clock([string]$Text) {
    $hh = -1
    $mm = -1
    $i = $Text.IndexOf(':')
    if ($i -ge 0) {
        $h = $Text.Substring(0, $i)
        $m = $Text.Substring($i + 1)
        $hv = 0
        $mv = 0
        $sign = [Globalization.NumberStyles]::AllowLeadingSign
        if ($h -cmatch '^[+-]{0,1}[0-9]+$' -and $m -cmatch '^[+-]{0,1}[0-9]+$' -and [int]::TryParse($h, $sign, $Inv, [ref]$hv) -and [int]::TryParse($m, $sign, $Inv, [ref]$mv)) {
            $hh = $hv
            $mm = $mv
        }
    }
    if ($hh -lt 0 -or $hh -gt 24 -or $mm -lt 0 -or $mm -gt 59 -or ($hh -eq 24 -and $mm -ne 0)) {
        throw ('schedule time "' + $Text + '": want HH:MM, 00:00 to 24:00')
    }
    return ($hh * 60 + $mm)
}

# Get-DayNumber: Sunday 0 to Saturday 6, from the first three letters (as the agent: "monday"
# is Monday); -1 if none.
function Get-DayNumber([string]$Text) {
    if ($Text.Length -gt 3) { $Text = $Text.Substring(0, 3) }
    if ($DayNumbers.ContainsKey($Text)) { return [int]$DayNumbers[$Text] }
    return -1
}

# Get-ScheduleDay "Mon-Fri": the day numbers; a range may wrap (Fri-Mon).
function Get-ScheduleDay([string]$Text) {
    $l = $Text.ToLowerInvariant()
    if ($l -ceq 'daily' -or $l -ceq 'everyday' -or $l -ceq 'mon-sun') { return @(0, 1, 2, 3, 4, 5, 6) }
    $i = $l.IndexOf('-')
    if ($i -ge 0) {
        $from = Get-DayNumber $l.Substring(0, $i)
        $to = Get-DayNumber $l.Substring($i + 1)
    } else {
        $from = Get-DayNumber $l
        $to = $from
    }
    if ($from -lt 0 -or $to -lt 0) { throw ('schedule days "' + $Text + '": want Mon, Mon-Fri, Sat-Sun or daily') }
    $out = @()
    $d = $from
    while ($true) {
        $out += $d
        if ($d -eq $to) { return $out }
        $d = ($d + 1) % 7
    }
}

# ConvertFrom-Schedule "Sun-Fri 18:00-08:00, Sat-Sun": the windows, each @(day, start, end) in
# minutes; an end at or before the start runs past midnight. Empty: none (always available).
# Stricter than the agent in one way: printable ASCII only, so the file needs no other escapes.
function ConvertFrom-Schedule([string]$Spec) {
    $list = New-Object System.Collections.Generic.List[object]
    if ($Spec -cnotmatch '^[\x20-\x7e]*$') { throw 'schedule: use only letters, digits, spaces and , - : (e.g. "Sun-Fri 18:00-08:00, Sat-Sun")' }
    $Spec = $Spec.Trim()
    if ($Spec -eq '') { return , $list }
    foreach ($entry in $Spec.Split(',')) {
        $f = @($entry.Split([char[]]@(' '), [StringSplitOptions]::RemoveEmptyEntries))
        if ($f.Count -eq 0 -or $f.Count -gt 2) { throw ('schedule entry "' + $entry.Trim() + '": want days and an optional time range, e.g. Mon-Fri 18:00-08:00') }
        $days = @(Get-ScheduleDay $f[0])
        $start = 0
        $end = 24 * 60
        if ($f.Count -eq 2) {
            $i = $f[1].IndexOf('-')
            if ($i -lt 0) { throw ('schedule time "' + $f[1] + '": want HH:MM-HH:MM') }
            $start = ConvertFrom-Clock $f[1].Substring(0, $i)
            $end = ConvertFrom-Clock $f[1].Substring($i + 1)
            if ($start -eq $end) { throw ('schedule time "' + $f[1] + '" is empty; leave the time out for the whole day') }
        }
        foreach ($d in $days) { $list.Add(@($d, $start, $end)) }
    }
    return , $list
}

function Test-InSchedule($Windows, [datetime]$At) {
    $mins = $At.Hour * 60 + $At.Minute
    $today = [int]$At.DayOfWeek
    $yesterday = ($today + 6) % 7
    foreach ($w in $Windows) {
        if ($w[2] -gt $w[1]) {
            if ($w[0] -eq $today -and $mins -ge $w[1] -and $mins -lt $w[2]) { return $true }
        } elseif (($w[0] -eq $today -and $mins -ge $w[1]) -or ($w[0] -eq $yesterday -and $mins -lt $w[2])) {
            return $true
        }
    }
    return $false
}

# Get-NextChange: the first minute after AT, within a week, at which Test-InSchedule changes
# ($null: never). It only changes where a window starts or ends, so only those are tried.
function Get-NextChange($Windows, [datetime]$At) {
    $now = Test-InSchedule $Windows $At
    $m = $At.Date.AddHours($At.Hour).AddMinutes($At.Minute)
    $last = $m.AddDays(7)
    $cands = New-Object System.Collections.Generic.List[datetime]
    for ($k = -1; $k -le 8; $k++) {
        $day = $m.Date.AddDays($k)
        foreach ($w in $Windows) {
            if ([int]$day.DayOfWeek -ne $w[0]) { continue }
            $cands.Add($day.AddMinutes($w[1]))
            if ($w[2] -gt $w[1]) { $cands.Add($day.AddMinutes($w[2])) } else { $cands.Add($day.AddDays(1).AddMinutes($w[2])) }
        }
    }
    foreach ($c in @($cands | Sort-Object)) {
        if ($c -le $m -or $c -gt $last) { continue }
        if ((Test-InSchedule $Windows $c) -ne $now) { return $c }
    }
    return $null
}

# --- availability.yaml ------------------------------------------------------------------------

function ConvertFrom-YamlScalar([string]$Text) {
    $t = $Text.Trim()
    if ($t.StartsWith('"')) {
        $sb = New-Object Text.StringBuilder
        for ($i = 1; $i -lt $t.Length; $i++) {
            $c = $t[$i]
            if ($c -eq [char]'"') {
                $after = $t.Substring($i + 1).Trim()
                if ($after -ne '' -and -not $after.StartsWith('#')) { throw ('unexpected text after a quoted value: ' + $Text) }
                return $sb.ToString()
            }
            if ($c -eq [char]'\') {
                $i++
                if ($i -ge $t.Length) { break }
                switch -CaseSensitive ([string]$t[$i]) {
                    '\' { $null = $sb.Append('\') }
                    '"' { $null = $sb.Append('"') }
                    '/' { $null = $sb.Append('/') }
                    't' { $null = $sb.Append("`t") }
                    default { throw ('unsupported escape \' + $t[$i] + ' in ' + $Text) }
                }
                continue
            }
            $null = $sb.Append($c)
        }
        throw ('unterminated quoted value: ' + $Text)
    }
    if ($t.StartsWith("'")) {
        $j = $t.LastIndexOf("'")
        if ($j -lt 1) { throw ('unterminated quoted value: ' + $Text) }
        $after = $t.Substring($j + 1).Trim()
        if ($after -ne '' -and -not $after.StartsWith('#')) { throw ('unexpected text after a quoted value: ' + $Text) }
        return $t.Substring(1, $j - 1).Replace("''", "'")
    }
    $hash = $t.IndexOf(' #')
    if ($hash -ge 0) { $t = $t.Substring(0, $hash).Trim() }
    if ($t -ceq '~' -or $t -ceq 'null') { return '' }
    return $t
}

# Read-Availability: the file's settings (a missing file: none, always available), checked as
# the agent checks them.
function Read-Availability {
    $f = New-AvailabilitySetting
    if (-not (Test-Path -LiteralPath $AvailFile)) { return $f }
    foreach ($raw in [IO.File]::ReadAllLines($AvailFile)) {
        $l = $raw.TrimEnd()
        if ($l -cmatch '^\s*(#|$)' -or $l -ceq '---' -or $l -ceq '{}') { continue }
        if ($l -cnotmatch '^([A-Za-z_]+):(\s+(.*))?$') { throw ($AvailFile + ': cannot read the line "' + $l + '". Delete the file to start again') }
        $key = $Matches[1]
        $value = ''
        if ($Matches.ContainsKey(3)) { $value = $Matches[3] }
        if ($f.ContainsKey($key)) {
            try { $f[$key] = ConvertFrom-YamlScalar $value } catch { throw ($AvailFile + ': ' + $_.Exception.Message) }
        }
    }
    if (@('', 'now', 'finish') -cnotcontains $f.paused) { throw ($AvailFile + ': paused "' + $f.paused + '": want now or finish (or nothing)') }
    if (@('', 'requeue', 'finish') -cnotcontains $f.on_stop) { throw ($AvailFile + ': on_stop "' + $f.on_stop + '": want requeue or finish') }
    if ($f.paused_until) {
        if (-not $f.paused) { throw ($AvailFile + ': paused_until without paused') }
        try { $null = ConvertFrom-Rfc3339 $f.paused_until } catch { throw ($AvailFile + ': ' + $_.Exception.Message) }
    }
    try { $null = ConvertFrom-Schedule $f.schedule } catch { throw ($AvailFile + ': ' + $_.Exception.Message) }
    return $f
}

# Test-ReadFailure: did reading the file fail (I/O, access), not its contents? A change may write
# a broken file afresh (a broken file is no reason to keep the owner from pausing), but never one
# that did not read: rewriting it would lose the settings in it.
function Test-ReadFailure($e) {
    foreach ($x in @($e, $e.InnerException)) {
        if ($x -is [IO.IOException] -or $x -is [UnauthorizedAccessException]) { return $true }
    }
    return $false
}

function New-AvailabilitySetting { return @{ paused = ''; paused_until = ''; schedule = ''; on_stop = '' } }

# ConvertFrom-Rfc3339 "2026-12-15T08:00:00+01:00" (or ...Z, with fractions of a second): the
# local time it names.
function ConvertFrom-Rfc3339([string]$Text) {
    $t = $Text
    if ($t.EndsWith('Z')) { $t = $t.Substring(0, $t.Length - 1) + '+00:00' } # as Go: not z
    $dto = [DateTimeOffset]::MinValue
    $formats = [string[]]@("yyyy-MM-dd'T'HH:mm:sszzz", "yyyy-MM-dd'T'HH:mm:ss.FFFFFFFFFzzz")
    if (-not [DateTimeOffset]::TryParseExact($t, $formats, $Inv, [Globalization.DateTimeStyles]::None, [ref]$dto)) {
        throw ('paused_until "' + $Text + '": want a time like 2026-12-15T08:00:00+01:00')
    }
    return $dto.LocalDateTime
}

function ConvertTo-Rfc3339([datetime]$At) {
    return ([DateTimeOffset]$At.ToLocalTime()).ToString("yyyy-MM-dd'T'HH:mm:sszzz", $Inv)
}

# Get-AvailabilityState: what the agent makes of the settings F at AT (the Go File.At):
# available, reason (paused, off_schedule or empty), until (when that changes by itself, or
# $null) and requeue (running jobs go back to the queue).
function Get-AvailabilityState($f, [datetime]$At) {
    if ($f.paused) {
        $until = $null
        if ($f.paused_until) { $until = ConvertFrom-Rfc3339 $f.paused_until }
        if ($null -eq $until -or $At -lt $until) {
            return @{ available = $false; reason = 'paused'; until = $until; requeue = ($f.paused -ceq 'now') }
        }
    }
    $w = ConvertFrom-Schedule $f.schedule
    if ($w.Count -eq 0) { return @{ available = $true; reason = ''; until = $null; requeue = $false } }
    $in = Test-InSchedule $w $At
    $st = @{ available = $in; reason = ''; until = (Get-NextChange $w $At); requeue = $false }
    if (-not $in) {
        $st.reason = 'off_schedule'
        $st.requeue = ($f.on_stop -cne 'finish')
    }
    return $st
}

# Write-Availability: through a temporary file in control\, swapped in with one rename, so the
# agent never sees half a file (or none).
function Write-Availability($f) {
    $lines = @('# When this machine takes Pitlane jobs: pitlane help')
    if ($f.paused) { $lines += ('paused: ' + $f.paused) }
    if ($f.paused -and $f.paused_until) { $lines += ('paused_until: "' + $f.paused_until + '"') }
    if ($f.schedule) { $lines += ('schedule: "' + $f.schedule.Replace('\', '\\').Replace('"', '\"') + '"') }
    if ($f.on_stop) { $lines += ('on_stop: ' + $f.on_stop) }
    $text = ($lines -join "`n") + "`n"
    $a = $null
    try { $a = [IO.File]::GetAttributes($Control) } catch { $a = $null }
    if ($null -eq $a -or -not ($a -band [IO.FileAttributes]::Directory) -or ($a -band [IO.FileAttributes]::ReparsePoint)) {
        throw ($Control + ' is missing or not a plain folder; run the Pitlane installer again')
    }
    $tmp = Join-Path $Control ('.availability-' + [Guid]::NewGuid().ToString('N') + '.tmp')
    try {
        [IO.File]::WriteAllText($tmp, $text, (New-Object Text.UTF8Encoding $false))
        for ($try = 1; ; $try++) {
            try {
                if ([IO.File]::Exists($AvailFile)) { [IO.File]::Replace($tmp, $AvailFile, [NullString]::Value) } else { [IO.File]::Move($tmp, $AvailFile) }
                return
            } catch {
                # The agent may be reading it this moment.
                if ($try -ge 10) { throw }
                Start-Sleep -Milliseconds 300
            }
        }
    } catch {
        $e = $_.Exception
        while ($null -ne $e.InnerException) { $e = $e.InnerException }
        if ($e -is [UnauthorizedAccessException]) { throw ('not allowed to change ' + $AvailFile + ': only the user who installed Pitlane and administrators may') }
        throw ('could not write ' + $AvailFile + ': ' + $e.Message)
    } finally {
        if ([IO.File]::Exists($tmp)) { try { [IO.File]::Delete($tmp) } catch { $null = $_ } }
    }
}

# --- The command ------------------------------------------------------------------------------

# Write-Line: to the console, not the pipeline (Invoke-Owner's output is its exit code).
function Write-Line([string]$Text) { [Console]::Out.WriteLine($Text) }

function Write-Usage {
    Write-Line 'Usage: when this PC takes Pitlane jobs (times are local).'
    Write-Line '  pitlane status                 show the settings and whether it takes jobs now'
    Write-Line '  pitlane pause [--finish]       take no jobs; running jobs go back to the queue (--finish: they finish)'
    Write-Line '  pitlane pause --for 2h         the same, ending by itself (2h, 30m, 1h30m)'
    Write-Line '  pitlane resume                 take jobs again'
    Write-Line '  pitlane schedule "Sun-Fri 18:00-08:00, Sat-Sun" [--on-stop requeue|finish]'
    Write-Line '                                 take jobs only then; at the end of a window running jobs'
    Write-Line '                                 go back to the queue (requeue, the default) or finish'
    Write-Line '  pitlane schedule --clear       take jobs at any time'
    Write-Line 'Days: Mon, Mon-Fri, Sat-Sun, daily; times HH:MM-HH:MM (an end before the start runs past midnight).'
}

function Format-When([datetime]$At) { return $At.ToString('ddd HH:mm', $Inv) }

function Write-AvailabilityStatus($f, [string]$Verb) {
    $st = Get-AvailabilityState $f (Get-Date)
    $until = ''
    if ($null -ne $st.until) { $until = ' until ' + (Format-When $st.until) }
    if ($st.reason -ceq 'paused' -and $st.requeue) {
        Write-Line ('This machine is paused' + $until + ': it takes no jobs.')
        if ($Verb -ceq 'pause') { Write-Line 'Running jobs go back to the queue within 15 seconds.' }
    } elseif ($st.reason -ceq 'paused') {
        Write-Line ('This machine is paused' + $until + ': it takes no new jobs; running jobs finish.')
    } elseif ($st.available) {
        Write-Line ('This machine takes jobs' + $until + '.')
    } else {
        Write-Line ('This machine is off schedule' + $until + ': it takes no jobs.')
    }
    if ($f.schedule) {
        $stop = 'go back to the queue'
        if ($f.on_stop -ceq 'finish') { $stop = 'finish' }
        Write-Line ('Schedule (local time): ' + $f.schedule + '; when a window ends, running jobs ' + $stop + '.')
    }
    $state = 'not visible from this account (run "pitlane status" as administrator)'
    try {
        $t = Get-ScheduledTask -TaskName $TaskName -TaskPath '\' -ErrorAction Stop
        $state = [string]$t.State
    } catch { $null = $_ }
    Write-Line ('Task ' + $TaskName + ' (runs the machine): ' + $state)
    Write-Line ('(' + $AvailFile + ')')
}

# ConvertFrom-PauseLength "1h30m": a TimeSpan (hours and minutes; more than zero).
function ConvertFrom-PauseLength([string]$Text) {
    if ($Text -cnotmatch '^(?:([0-9]{1,4})h)?(?:([0-9]{1,5})m)?$' -or $Text -eq '') { throw ('--for "' + $Text + '": want hours and minutes, e.g. 2h, 30m or 1h30m') }
    $h = 0
    $m = 0
    if ($Matches[1]) { $h = [int]$Matches[1] }
    if ($Matches.ContainsKey(2) -and $Matches[2]) { $m = [int]$Matches[2] }
    $span = New-Object TimeSpan $h, $m, 0
    if ($span -le [TimeSpan]::Zero) { throw '--for must be more than zero' }
    return $span
}

function Invoke-Owner([string[]]$Argv) {
    $words = @($Argv)
    if ($words.Count -gt 0 -and $words[0] -eq 'availability') { $words = @($words | Select-Object -Skip 1) }
    $pos = New-Object System.Collections.Generic.List[string]
    $finish = $false
    $clear = $false
    $onStop = $null
    $for = $null
    for ($i = 0; $i -lt $words.Count; $i++) {
        $w = [string]$words[$i]
        if (@('help', '-h', '--help', '-help', '/?') -contains $w) { Write-Usage; return 0 }
        if ($w -ceq '--finish' -or $w -ceq '-finish') { $finish = $true; continue }
        if ($w -ceq '--clear' -or $w -ceq '-clear') { $clear = $true; continue }
        if ($w -ceq '--on-stop' -or $w -ceq '-on-stop') {
            if ($i + 1 -ge $words.Count) { throw '--on-stop needs requeue or finish' }
            $i++
            $onStop = [string]$words[$i]
            continue
        }
        if ($w -cmatch '^--?on-stop=(.*)$') { $onStop = $Matches[1]; continue }
        if ($w -ceq '--for' -or $w -ceq '-for') {
            if ($i + 1 -ge $words.Count) { throw '--for needs a time, e.g. 2h or 30m' }
            $i++
            $for = ConvertFrom-PauseLength ([string]$words[$i])
            continue
        }
        if ($w -cmatch '^--?for=(.*)$') { $for = ConvertFrom-PauseLength $Matches[1]; continue }
        if ($w.StartsWith('-')) { throw ('unknown option ' + $w + ' (pitlane help)') }
        $pos.Add($w)
    }
    $verb = 'status'
    if ($pos.Count -gt 0) { $verb = $pos[0].ToLowerInvariant() }
    $want = @{ 'status' = 1; 'pause' = 1; 'resume' = 1; 'schedule' = 2 }
    if (-not $want.ContainsKey($verb)) { throw ('unknown command "' + $pos[0] + '": want status, pause, resume or schedule (pitlane help)') }
    $n = $want[$verb]
    if ($verb -ceq 'schedule' -and $clear) { $n = 1 }
    if ($pos.Count -gt $n -or ($pos.Count -lt $n -and $verb -cne 'status')) { throw ($verb + ': wrong number of arguments (pitlane help)') }
    if (($finish -or $null -ne $for) -and $verb -cne 'pause') { throw '--finish and --for go with pause' }
    if (($clear -or $null -ne $onStop) -and $verb -cne 'schedule') { throw '--clear and --on-stop go with schedule' }
    if ($null -ne $onStop -and @('requeue', 'finish') -cnotcontains $onStop) { throw ('--on-stop "' + $onStop + '": want requeue or finish') }

    if ($clear -and $null -ne $onStop) { throw 'schedule --clear takes no --on-stop' }
    try {
        $f = Read-Availability
    } catch {
        if ($verb -ceq 'status' -or (Test-ReadFailure $_.Exception)) { throw }
        [Console]::Error.WriteLine('warning: ' + $_.Exception.Message + '; writing it afresh')
        $f = New-AvailabilitySetting
    }
    switch ($verb) {
        'pause' {
            if ($finish) { $f.paused = 'finish' } else { $f.paused = 'now' }
            $f.paused_until = ''
            if ($null -ne $for) { $f.paused_until = ConvertTo-Rfc3339 ((Get-Date).Add($for)) }
        }
        'resume' {
            $f.paused = ''
            $f.paused_until = ''
        }
        'schedule' {
            if ($clear) {
                $f.schedule = ''
                $f.on_stop = ''
            } else {
                $null = ConvertFrom-Schedule $pos[1]
                $f.schedule = $pos[1].Trim()
            }
            if ($null -ne $onStop) { $f.on_stop = $onStop }
        }
    }
    if ($verb -cne 'status') { Write-Availability $f }
    Write-AvailabilityStatus $f $verb
    return 0
}

# --- main (not when dot-sourced by pitlane-tray.ps1) ---
if ($MyInvocation.InvocationName -ne '.') {
    try {
        $code = Invoke-Owner $args
    } catch {
        [Console]::Error.WriteLine('error: ' + $_.Exception.Message)
        $code = 1
    }
    exit $code
}
'@

$OwnerCmd = @(
    '@echo off',
    'rem Written by the Pitlane installer (install.ps1): when this PC takes Pitlane jobs. Try: pitlane help',
    '"%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe" -NoProfile -ExecutionPolicy Bypass -File "%~dp0pitlane-owner.ps1" %*',
    'exit /b %ERRORLEVEL%'
) -join "`r`n"

# ---------------------------------------------------------------------------------------------
# The owner's tray icon: C:\ProgramData\Pitlane\bin\pitlane-tray.ps1, started at the owner's
# sign-in by the task "Pitlane tray" through bin\pitlane-tray.exe, a launcher compiled here (by
# Add-Type, from the C# below) that runs it without a console window. Like $OwnerScript, it must
# not contain a line starting with '@.
# ---------------------------------------------------------------------------------------------
$TrayScript = @'
# pitlane-tray.ps1: written by the Pitlane installer (install.ps1); rewritten on every install.
# The Pitlane icon next to the clock, for the PC's owner: whether this PC takes Pitlane jobs now,
# and a menu to pause, resume and set working hours. It writes the same availability.yaml as the
# pitlane command (whose functions it loads from pitlane-owner.ps1). Started at sign-in by the
# task "Pitlane tray" (pitlane-tray.exe, which runs this without a console window). Closing it
# changes nothing: Pitlane keeps working by the settings.

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 2

. (Join-Path (Split-Path -Parent $MyInvocation.MyCommand.Path) 'pitlane-owner.ps1')

$NightsAndWeekends = 'Sun-Fri 18:00-08:00, Sat-Sun'
$GridDays = @('Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun') # rows; row r is DayOfWeek (r + 1) % 7

# --- Working hours as a grid: 7 days x 24 hours -----------------------------------------------

# ConvertTo-HourGrid: the schedule as bool[7,24] (rows Mon..Sun), or $null when it has times
# that are not whole hours (the dialog then shows it as text, never rounded). Empty: all hours.
function ConvertTo-HourGrid([string]$Schedule) {
    $g = New-Object 'bool[,]' 7, 24
    $w = ConvertFrom-Schedule $Schedule
    if ($w.Count -eq 0) {
        for ($r = 0; $r -lt 7; $r++) { for ($h = 0; $h -lt 24; $h++) { $g[$r, $h] = $true } }
        return , $g
    }
    foreach ($x in $w) {
        if (($x[1] % 60) -ne 0 -or ($x[2] % 60) -ne 0) { return $null }
    }
    foreach ($x in $w) {
        $row = ([int]$x[0] + 6) % 7
        $a = [int]($x[1] / 60)
        $b = [int]($x[2] / 60)
        if ($b -gt $a) {
            for ($h = $a; $h -lt $b; $h++) { $g[$row, $h] = $true }
        } else {
            for ($h = $a; $h -lt 24; $h++) { $g[$row, $h] = $true }
            for ($h = 0; $h -lt $b; $h++) { $g[(($row + 1) % 7), $h] = $true }
        }
    }
    return , $g
}

# ConvertFrom-HourGrid: the schedule text for a grid: '' for all hours; each run of hours on
# the days that share it, e.g. "Mon-Fri 00:00-08:00, Mon-Fri 18:00-24:00, Sat-Sun".
function ConvertFrom-HourGrid($Grid) {
    $all = $true
    $none = $true
    for ($r = 0; $r -lt 7; $r++) {
        for ($h = 0; $h -lt 24; $h++) { if ($Grid[$r, $h]) { $none = $false } else { $all = $false } }
    }
    if ($all) { return '' }
    if ($none) { throw 'no hours chosen: to take no jobs at all, use Pause' }
    # run "a-b" -> rows that have it
    $runs = New-Object 'System.Collections.Generic.SortedDictionary[int,System.Collections.Generic.List[int]]'
    for ($r = 0; $r -lt 7; $r++) {
        $h = 0
        while ($h -lt 24) {
            if (-not $Grid[$r, $h]) { $h++; continue }
            $a = $h
            while ($h -lt 24 -and $Grid[$r, $h]) { $h++ }
            $key = $a * 100 + $h
            if (-not $runs.ContainsKey($key)) { $runs[$key] = New-Object 'System.Collections.Generic.List[int]' }
            $runs[$key].Add($r)
        }
    }
    $parts = New-Object 'System.Collections.Generic.List[string]'
    foreach ($key in $runs.Keys) {
        $a = [int][Math]::Floor($key / 100)
        $b = $key % 100
        $rows = $runs[$key]
        $time = ''
        if (-not ($a -eq 0 -and $b -eq 24)) { $time = ' ' + ('{0:00}:00-{1:00}:00' -f $a, $b) }
        $i = 0
        while ($i -lt $rows.Count) {
            $j = $i
            while ($j + 1 -lt $rows.Count -and $rows[$j + 1] -eq $rows[$j] + 1) { $j++ }
            $days = $GridDays[$rows[$i]]
            if ($j -gt $i) { $days += '-' + $GridDays[$rows[$j]] }
            $parts.Add($days + $time)
            $i = $j + 1
        }
    }
    return ($parts -join ', ')
}

# --- What the icon shows ----------------------------------------------------------------------

# Get-TrayStatus: kind (working, paused, off, problem), a short line and a detail line.
function Get-TrayStatus {
    $f = $null
    try { $f = Read-Availability } catch {
        return @{ kind = 'problem'; text = 'Settings file cannot be read'; detail = $_.Exception.Message; settings = $null; paused = $false }
    }
    $task = Get-PitlaneTaskState
    $st = Get-AvailabilityState $f (Get-Date)
    $until = ''
    if ($null -ne $st.until) { $until = ' until ' + (Format-When $st.until) }
    $out = @{ settings = $f; detail = ''; paused = ($st.reason -ceq 'paused') }
    if ($out.paused) {
        $out.kind = 'paused'
        $out.text = 'Paused' + $until
        if (-not $st.requeue) { $out.detail = 'Running jobs finish; no new ones start.' }
    } elseif (-not $st.available) {
        $out.kind = 'off'
        $out.text = 'Outside working hours' + $until
    } else {
        $out.kind = 'working'
        $out.text = 'Takes jobs' + $until
    }
    if ($task -ceq 'Disabled') {
        $out.kind = 'problem'
        $out.detail = 'Pitlane is turned off (the task ' + $TaskName + ' is disabled): run the installer again.'
    } elseif ($null -ne $task -and $task -cne 'Running') {
        $out.detail = 'Pitlane is not running just now (task ' + $TaskName + ': ' + $task + '); it starts with Windows.'
    }
    return $out
}

# Get-NextMorning: the next 08:00 after AT.
function Get-NextMorning([datetime]$At) {
    $m = $At.Date.AddHours(8)
    if ($m -le $At) { $m = $m.AddDays(1) }
    return $m
}

# Get-PitlaneTaskState: the task's state (Running, Ready, Disabled; $null when this account may
# not see it), asked of Task Scheduler at most once a minute: the icon refreshes every 10 seconds
# on the UI thread.
$script:TaskStateAt = [datetime]::MinValue
$script:TaskState = $null
function Get-PitlaneTaskState {
    if (((Get-Date) - $script:TaskStateAt).TotalSeconds -lt 60) { return $script:TaskState }
    $script:TaskStateAt = Get-Date
    try { $script:TaskState = [string](Get-ScheduledTask -TaskName $TaskName -TaskPath '\' -ErrorAction Stop).State } catch { $script:TaskState = $null }
    return $script:TaskState
}

function Get-HoursText($f) {
    if (-not $f -or -not $f.schedule) { return 'Working hours: any time' }
    if ($f.schedule -ceq $NightsAndWeekends) { return 'Working hours: nights and weekends' }
    return ('Working hours: ' + $f.schedule)
}

# --- The window: working hours ----------------------------------------------------------------

function Show-HoursDialog {
    $f = Read-Availability
    $form = New-Object Windows.Forms.Form
    $form.Text = 'Pitlane: working hours'
    $form.FormBorderStyle = 'FixedDialog'
    $form.MaximizeBox = $false
    $form.MinimizeBox = $false
    $form.StartPosition = 'CenterScreen'
    $form.Font = New-Object Drawing.Font 'Segoe UI', 9
    $form.ClientSize = New-Object Drawing.Size 560, 420
    $form.TopMost = $true

    $intro = New-Object Windows.Forms.Label
    $intro.Text = 'When may Pitlane use this PC? Times are this PC''s local time.'
    $intro.SetBounds(16, 14, 520, 20)
    $form.Controls.Add($intro)

    $any = New-Object Windows.Forms.RadioButton
    $any.Text = 'Any time'
    $any.SetBounds(16, 40, 520, 22)
    $nights = New-Object Windows.Forms.RadioButton
    $nights.Text = 'Nights and weekends (weekdays 18:00 to 08:00, all of Saturday and Sunday)'
    $nights.SetBounds(16, 64, 520, 22)
    $custom = New-Object Windows.Forms.RadioButton
    $custom.Text = 'Only the hours marked below (click or drag to mark)'
    $custom.SetBounds(16, 88, 520, 22)
    $form.Controls.AddRange(@($any, $nights, $custom))

    # The grid, or a text box for a schedule with minutes.
    $grid = ConvertTo-HourGrid $f.schedule
    $text = $null
    $box = $null
    $cellW = 19
    $cellH = 22
    $left = 50
    $top = 22
    if ($null -ne $grid) {
        $script:HoursGrid = $grid
        $box = New-Object Windows.Forms.PictureBox
        $box.SetBounds(16, 118, ($left + 24 * $cellW + 2), ($top + 7 * $cellH + 2))
        $box.add_Paint({
                param($sender, $e)
                $g = $e.Graphics
                $on = New-Object Drawing.SolidBrush ([Drawing.Color]::FromArgb(46, 158, 91))
                $off = New-Object Drawing.SolidBrush ([Drawing.Color]::FromArgb(236, 238, 241))
                if (-not $custom.Checked) {
                    $on.Color = [Drawing.Color]::FromArgb(170, 205, 184)
                }
                $pen = New-Object Drawing.Pen ([Drawing.Color]::White)
                $font = $sender.Parent.Font
                $grey = [Drawing.Brushes]::DimGray
                for ($h = 0; $h -lt 24; $h += 3) { $g.DrawString(('{0:00}' -f $h), $font, $grey, ($left + $h * $cellW - 2), 2) }
                for ($r = 0; $r -lt 7; $r++) {
                    $g.DrawString($GridDays[$r], $font, $grey, 4, ($top + $r * $cellH + 3))
                    for ($h = 0; $h -lt 24; $h++) {
                        $rect = New-Object Drawing.Rectangle ($left + $h * $cellW), ($top + $r * $cellH), $cellW, $cellH
                        if ($script:HoursGrid[$r, $h]) { $g.FillRectangle($on, $rect) } else { $g.FillRectangle($off, $rect) }
                        $g.DrawRectangle($pen, $rect)
                    }
                }
                $on.Dispose(); $off.Dispose(); $pen.Dispose()
            })
        $script:HoursPaint = $null
        $hit = {
            param($x, $y)
            $h = [int][Math]::Floor(($x - $left) / $cellW)
            $r = [int][Math]::Floor(($y - $top) / $cellH)
            if ($h -lt 0 -or $h -ge 24 -or $r -lt 0 -or $r -ge 7) { return $null }
            return @($r, $h)
        }
        $box.add_MouseDown({
                param($sender, $e)
                $c = & $hit $e.X $e.Y
                if ($null -eq $c) { return }
                $custom.Checked = $true
                $script:HoursPaint = -not $script:HoursGrid[$c[0], $c[1]]
                $script:HoursGrid[$c[0], $c[1]] = $script:HoursPaint
                $sender.Invalidate()
            })
        $box.add_MouseMove({
                param($sender, $e)
                if ($null -eq $script:HoursPaint -or $e.Button -ne [Windows.Forms.MouseButtons]::Left) { return }
                $c = & $hit $e.X $e.Y
                if ($null -eq $c -or $script:HoursGrid[$c[0], $c[1]] -eq $script:HoursPaint) { return }
                $script:HoursGrid[$c[0], $c[1]] = $script:HoursPaint
                $sender.Invalidate()
            })
        $box.add_MouseUp({ $script:HoursPaint = $null })
        $form.Controls.Add($box)
    } else {
        $note = New-Object Windows.Forms.Label
        $note.Text = 'These hours have minutes, so they are shown as text (as for the pitlane schedule command):'
        $note.SetBounds(16, 122, 520, 20)
        $text = New-Object Windows.Forms.TextBox
        $text.Text = $f.schedule
        $text.SetBounds(16, 146, 520, 24)
        $text.add_TextChanged({ $custom.Checked = $true })
        $form.Controls.AddRange(@($note, $text))
    }

    $stopLabel = New-Object Windows.Forms.Label
    $stopLabel.Text = 'When working hours end, jobs still running:'
    $stopLabel.SetBounds(16, 306, 260, 22)
    $stop = New-Object Windows.Forms.ComboBox
    $stop.DropDownStyle = 'DropDownList'
    [void]$stop.Items.Add('go back to the queue (the PC is free on time)')
    [void]$stop.Items.Add('finish first')
    $stop.SelectedIndex = 0
    if ($f.on_stop -ceq 'finish') { $stop.SelectedIndex = 1 }
    $stop.SetBounds(280, 302, 256, 24)
    $form.Controls.AddRange(@($stopLabel, $stop))

    $hint = New-Object Windows.Forms.Label
    $hint.ForeColor = [Drawing.Color]::DimGray
    $hint.Text = 'A pause (from the icon''s menu) always comes first. Changes reach Pitlane within 15 seconds.'
    $hint.SetBounds(16, 338, 520, 20)
    $form.Controls.Add($hint)

    $ok = New-Object Windows.Forms.Button
    $ok.Text = 'Save'
    $ok.SetBounds(360, 374, 84, 30)
    $cancel = New-Object Windows.Forms.Button
    $cancel.Text = 'Cancel'
    $cancel.DialogResult = 'Cancel'
    $cancel.SetBounds(452, 374, 84, 30)
    $form.AcceptButton = $ok
    $form.CancelButton = $cancel
    $form.Controls.AddRange(@($ok, $cancel))

    if (-not $f.schedule) { $any.Checked = $true } elseif ($f.schedule -ceq $NightsAndWeekends) { $nights.Checked = $true } else { $custom.Checked = $true }
    if ($null -ne $box) {
        $repaint = { $box.Invalidate() }
        $any.add_CheckedChanged($repaint)
        $nights.add_CheckedChanged($repaint)
        $custom.add_CheckedChanged($repaint)
        # Picking a preset shows its hours in the grid, to start a custom one from.
        $nights.add_Click({ $script:HoursGrid = ConvertTo-HourGrid $NightsAndWeekends; $box.Invalidate() })
        $any.add_Click({ $script:HoursGrid = ConvertTo-HourGrid ''; $box.Invalidate() })
    }

    $ok.add_Click({
            try {
                $g = Read-Availability
                if ($any.Checked) {
                    $g.schedule = ''
                } elseif ($nights.Checked) {
                    $g.schedule = $NightsAndWeekends
                } elseif ($null -ne $text) {
                    $null = ConvertFrom-Schedule $text.Text
                    $g.schedule = $text.Text.Trim()
                } else {
                    $g.schedule = ConvertFrom-HourGrid $script:HoursGrid
                }
                $g.on_stop = ''
                if ($g.schedule -and $stop.SelectedIndex -eq 1) { $g.on_stop = 'finish' }
                Write-Availability $g
                $form.DialogResult = 'OK'
                $form.Close()
            } catch {
                [void][Windows.Forms.MessageBox]::Show($form, $_.Exception.Message, 'Pitlane', 'OK', 'Warning')
            }
        })
    [void]$form.ShowDialog()
    $form.Dispose()
}

# --- The icon ---------------------------------------------------------------------------------

function New-StatusIcon([Drawing.Color]$Color, [bool]$Hollow) {
    $bmp = New-Object Drawing.Bitmap 32, 32
    $g = [Drawing.Graphics]::FromImage($bmp)
    $g.SmoothingMode = 'AntiAlias'
    $g.TextRenderingHint = 'AntiAliasGridFit'
    $brush = New-Object Drawing.SolidBrush $Color
    $g.FillEllipse($brush, 1, 1, 30, 30)
    if ($Hollow) {
        $inner = New-Object Drawing.SolidBrush ([Drawing.Color]::White)
        $g.FillEllipse($inner, 7, 7, 18, 18)
        $inner.Dispose()
    } else {
        $font = New-Object Drawing.Font 'Segoe UI', 15, ([Drawing.FontStyle]::Bold), ([Drawing.GraphicsUnit]::Pixel)
        $fmt = New-Object Drawing.StringFormat
        $fmt.Alignment = 'Center'
        $fmt.LineAlignment = 'Center'
        $g.DrawString('P', $font, [Drawing.Brushes]::White, (New-Object Drawing.RectangleF 0, 1, 32, 32), $fmt)
        $font.Dispose()
    }
    $brush.Dispose()
    $g.Dispose()
    $icon = [Drawing.Icon]::FromHandle($bmp.GetHicon()) # four, made once: the handles live as long as the icon
    return $icon
}

function Start-Tray {
    Add-Type -AssemblyName System.Windows.Forms
    Add-Type -AssemblyName System.Drawing
    [Windows.Forms.Application]::EnableVisualStyles()

    $created = $false
    $script:TrayMutex = New-Object Threading.Mutex $true, 'Local\PitlaneTray', ([ref]$created)
    if (-not $created) { return } # already running in this session

    $icons = @{
        working = New-StatusIcon ([Drawing.Color]::FromArgb(46, 158, 91)) $false
        paused  = New-StatusIcon ([Drawing.Color]::FromArgb(128, 134, 144)) $true
        off     = New-StatusIcon ([Drawing.Color]::FromArgb(91, 125, 177)) $true
        problem = New-StatusIcon ([Drawing.Color]::FromArgb(217, 130, 43)) $false
    }
    $tray = New-Object Windows.Forms.NotifyIcon
    $menu = New-Object Windows.Forms.ContextMenuStrip
    $bold = New-Object Drawing.Font $menu.Font, ([Drawing.FontStyle]::Bold)
    $tray.ContextMenuStrip = $menu

    $head = New-Object Windows.Forms.ToolStripMenuItem
    $head.Enabled = $false
    $detail = New-Object Windows.Forms.ToolStripMenuItem
    $detail.Enabled = $false
    $hours = New-Object Windows.Forms.ToolStripMenuItem
    $hours.Enabled = $false
    $pauseNow = New-Object Windows.Forms.ToolStripMenuItem 'Pause now (running jobs go back to the queue)'
    $pauseFinish = New-Object Windows.Forms.ToolStripMenuItem 'Pause after the running jobs finish'
    $pauseHour = New-Object Windows.Forms.ToolStripMenuItem 'Pause for 1 hour'
    $pauseMorning = New-Object Windows.Forms.ToolStripMenuItem 'Pause until 08:00'
    $resume = New-Object Windows.Forms.ToolStripMenuItem 'Resume'
    $setHours = New-Object Windows.Forms.ToolStripMenuItem 'Working hours...'
    $hide = New-Object Windows.Forms.ToolStripMenuItem 'Hide this icon (Pitlane keeps working)'
    [void]$menu.Items.AddRange(@($head, $detail, $hours, (New-Object Windows.Forms.ToolStripSeparator),
            $pauseNow, $pauseFinish, $pauseHour, $pauseMorning, $resume, (New-Object Windows.Forms.ToolStripSeparator),
            $setHours, (New-Object Windows.Forms.ToolStripSeparator), $hide))

    $refresh = {
        $s = Get-TrayStatus
        $tray.Icon = $icons[$s.kind]
        $tip = 'Pitlane: ' + $s.text
        if ($s.kind -ceq 'problem') { $tip = 'Pitlane: needs attention' }
        if ($tip.Length -gt 63) { $tip = $tip.Substring(0, 63) }
        $tray.Text = $tip
        $head.Text = 'Pitlane: ' + $s.text
        $detail.Text = $s.detail
        $detail.Visible = [bool]$s.detail
        $hours.Text = Get-HoursText $s.settings
        $resume.Enabled = $s.paused
        if ($s.paused) { $resume.Font = $bold } else { $resume.Font = $menu.Font }
    }
    # change: a scriptblock that edits the settings; written, then shown.
    $apply = {
        param([scriptblock]$Change)
        try {
            $f = $null
            try { $f = Read-Availability } catch {
                if (Test-ReadFailure $_.Exception) { throw } # did not read: keep it (and its hours)
                $f = New-AvailabilitySetting # broken: a change writes it afresh
            }
            & $Change $f
            Write-Availability $f
        } catch {
            [void][Windows.Forms.MessageBox]::Show($_.Exception.Message, 'Pitlane', 'OK', 'Warning')
        }
        & $refresh
    }
    $pauseNow.add_Click({ & $apply { param($f) $f.paused = 'now'; $f.paused_until = '' } })
    $pauseFinish.add_Click({ & $apply { param($f) $f.paused = 'finish'; $f.paused_until = '' } })
    $pauseHour.add_Click({ & $apply { param($f) $f.paused = 'now'; $f.paused_until = ConvertTo-Rfc3339 ((Get-Date).AddHours(1)) } })
    $pauseMorning.add_Click({ & $apply { param($f) $f.paused = 'now'; $f.paused_until = ConvertTo-Rfc3339 (Get-NextMorning (Get-Date)) } })
    $resume.add_Click({ & $apply { param($f) $f.paused = ''; $f.paused_until = '' } })
    $setHours.add_Click({
            try { Show-HoursDialog } catch { [void][Windows.Forms.MessageBox]::Show($_.Exception.Message, 'Pitlane', 'OK', 'Warning') }
            & $refresh
        })
    $hide.add_Click({ $tray.Visible = $false; [Windows.Forms.Application]::Exit() })
    $menu.add_Opening({ & $refresh })
    # A left click opens the same menu.
    $tray.add_MouseUp({
            param($sender, $e)
            if ($e.Button -eq [Windows.Forms.MouseButtons]::Left) {
                $m = [Windows.Forms.NotifyIcon].GetMethod('ShowContextMenu', [Reflection.BindingFlags]'Instance,NonPublic')
                if ($m) { [void]$m.Invoke($tray, $null) }
            }
        })
    $timer = New-Object Windows.Forms.Timer
    $timer.Interval = 10000
    $timer.add_Tick({ try { & $refresh } catch { $null = $_ } })

    & $refresh
    $tray.Visible = $true
    $timer.Start()
    try {
        [Windows.Forms.Application]::Run()
    } finally {
        $timer.Stop()
        $tray.Visible = $false
        $tray.Dispose()
        $script:TrayMutex.ReleaseMutex()
    }
}

# --- main (not when dot-sourced, as the tests do) ---
if ($MyInvocation.InvocationName -ne '.') {
    try {
        Start-Tray
    } catch {
        try {
            Add-Type -AssemblyName System.Windows.Forms
            [void][Windows.Forms.MessageBox]::Show('The Pitlane icon stopped: ' + $_.Exception.Message, 'Pitlane')
        } catch { $null = $_ }
        exit 1
    }
}
'@

$TrayLauncherSource = @'
using System;
using System.Diagnostics;
using System.IO;

public static class PitlaneTrayLauncher {
    [STAThread]
    public static int Main() {
        string ps1 = Path.Combine(AppDomain.CurrentDomain.BaseDirectory, "pitlane-tray.ps1");
        string ps = Path.Combine(Environment.GetFolderPath(Environment.SpecialFolder.System), @"WindowsPowerShell\v1.0\powershell.exe");
        ProcessStartInfo psi = new ProcessStartInfo(ps, "-NoProfile -ExecutionPolicy Bypass -STA -WindowStyle Hidden -File \"" + ps1 + "\"");
        psi.UseShellExecute = false;
        psi.CreateNoWindow = true;
        using (Process p = Process.Start(psi)) {
            p.WaitForExit();
            return p.ExitCode;
        }
    }
}
'@

# ---------------------------------------------------------------------------------------------
# Helpers
# ---------------------------------------------------------------------------------------------

function Write-Step([string]$Message) { Write-Host ('==> ' + $Message) }
function Write-Say([string]$Message) { Write-Host $Message }
function Write-Warn([string]$Message) { Write-Host ('warning: ' + $Message) -ForegroundColor Yellow }

# Invoke-Native FILE ARGS [TIMEOUTSEC]: runs a program with stdin closed (so a program that asks
# cannot hang), and returns @{ Code; Output }. wsl.exe writes UTF-16 unless WSL_UTF8=1; NULs are
# stripped either way. A program still running after TIMEOUTSEC is stopped (Code -1).
function Invoke-Native([string]$File, [string[]]$ArgList, [int]$TimeoutSec = 120) {
    $psi = New-Object Diagnostics.ProcessStartInfo
    $psi.FileName = $File
    $psi.Arguments = (($ArgList | ForEach-Object { if ($_ -match '[\s"]') { '"' + ($_ -replace '"', '\"') + '"' } else { $_ } }) -join ' ')
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    $psi.RedirectStandardInput = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $psi.StandardOutputEncoding = [Text.Encoding]::UTF8
    $psi.StandardErrorEncoding = [Text.Encoding]::UTF8
    $psi.EnvironmentVariables['WSL_UTF8'] = '1'
    $p = New-Object Diagnostics.Process
    $p.StartInfo = $psi
    try {
        $null = $p.Start()
    } catch {
        return @{ Code = -2; Output = $_.Exception.Message }
    }
    $p.StandardInput.Close()
    $out = $p.StandardOutput.ReadToEndAsync()
    $err = $p.StandardError.ReadToEndAsync()
    if (-not $p.WaitForExit($TimeoutSec * 1000)) {
        try { $p.Kill() } catch { $null = $_ }
        return @{ Code = -1; Output = 'timed out after ' + $TimeoutSec + 's' }
    }
    $p.WaitForExit()
    $text = ($out.Result + $err.Result) -replace "`0", ''
    return @{ Code = $p.ExitCode; Output = $text.Trim() }
}

function Write-Indented([string]$Text) {
    foreach ($l in ($Text -split "`r?`n")) { if ($l.Trim() -ne '') { Write-Say ('    ' + $l) } }
}

function Test-Admin {
    $id = [Security.Principal.WindowsIdentity]::GetCurrent()
    return (New-Object Security.Principal.WindowsPrincipal $id).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Get-NativeArch {
    # The machine's, not this process's: x64 PowerShell on ARM64 Windows reports AMD64 itself.
    $a = (Get-ItemProperty 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment').PROCESSOR_ARCHITECTURE
    switch ($a) {
        'AMD64' { return 'x64' }
        'ARM64' { return 'ARM64' }
        default { return $a }
    }
}

function Get-WindowsBuild {
    return [int](Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion').CurrentBuildNumber
}

function Write-Utf8File([string]$Path, [string]$Text) {
    [IO.File]::WriteAllText($Path, $Text, (New-Object Text.UTF8Encoding $false))
}

function Get-Sid([string]$Sid) { return New-Object Security.Principal.SecurityIdentifier $Sid }

function Get-AccountSid {
    $u = Get-LocalUser -Name $PitlaneAccount -ErrorAction SilentlyContinue
    if ($u) { return $u.SID }
    return $null
}

# Get-RandomPassword: 40 random characters with upper and lower case letters, digits and
# symbols, for any password policy. It is never shown or written anywhere.
function Get-RandomPassword {
    $sets = @('ABCDEFGHJKLMNPQRSTUVWXYZ', 'abcdefghijkmnopqrstuvwxyz', '23456789', '!#%+-=?@^_~')
    $all = ($sets -join '').ToCharArray()
    $rng = New-Object Security.Cryptography.RNGCryptoServiceProvider
    $buf = New-Object byte[] 1
    while ($true) {
        $sb = New-Object Text.StringBuilder
        while ($sb.Length -lt 40) {
            $rng.GetBytes($buf)
            # Rejection sampling keeps the choice uniform.
            if ($buf[0] -lt (256 - (256 % $all.Length))) { $null = $sb.Append($all[$buf[0] % $all.Length]) }
        }
        $pw = $sb.ToString()
        $ok = $true
        foreach ($s in $sets) { if ($pw.IndexOfAny($s.ToCharArray()) -lt 0) { $ok = $false } }
        if ($ok) { return $pw }
    }
}

# LSA: grant and remove user rights ("Log on as a batch job") without secedit.
function Initialize-Lsa {
    if ('PitlaneSetup.Lsa' -as [type]) { return }
    Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;

namespace PitlaneSetup {
    public static class Lsa {
        [StructLayout(LayoutKind.Sequential)]
        private struct LSA_UNICODE_STRING {
            public ushort Length;
            public ushort MaximumLength;
            public IntPtr Buffer;
        }

        [StructLayout(LayoutKind.Sequential)]
        private struct LSA_OBJECT_ATTRIBUTES {
            public int Length;
            public IntPtr RootDirectory;
            public IntPtr ObjectName;
            public uint Attributes;
            public IntPtr SecurityDescriptor;
            public IntPtr SecurityQualityOfService;
        }

        [DllImport("advapi32.dll")]
        private static extern uint LsaOpenPolicy(IntPtr systemName, ref LSA_OBJECT_ATTRIBUTES attributes, uint access, out IntPtr policy);

        [DllImport("advapi32.dll")]
        private static extern uint LsaAddAccountRights(IntPtr policy, byte[] sid, LSA_UNICODE_STRING[] rights, uint count);

        [DllImport("advapi32.dll")]
        private static extern uint LsaRemoveAccountRights(IntPtr policy, byte[] sid, [MarshalAs(UnmanagedType.U1)] bool allRights, LSA_UNICODE_STRING[] rights, uint count);

        [DllImport("advapi32.dll")]
        private static extern uint LsaClose(IntPtr policy);

        [DllImport("advapi32.dll")]
        private static extern int LsaNtStatusToWinError(uint status);

        private const uint POLICY_ALL_ACCESS = 0x000F0FFF;
        private const uint STATUS_OBJECT_NAME_NOT_FOUND = 0xC0000034;

        private static IntPtr Open() {
            LSA_OBJECT_ATTRIBUTES attrs = new LSA_OBJECT_ATTRIBUTES();
            attrs.Length = Marshal.SizeOf(typeof(LSA_OBJECT_ATTRIBUTES));
            IntPtr policy;
            uint status = LsaOpenPolicy(IntPtr.Zero, ref attrs, POLICY_ALL_ACCESS, out policy);
            if (status != 0) {
                throw new System.ComponentModel.Win32Exception(LsaNtStatusToWinError(status));
            }
            return policy;
        }

        public static void AddRight(byte[] sid, string right) {
            IntPtr policy = Open();
            LSA_UNICODE_STRING[] rights = new LSA_UNICODE_STRING[1];
            rights[0].Buffer = Marshal.StringToHGlobalUni(right);
            rights[0].Length = (ushort)(right.Length * 2);
            rights[0].MaximumLength = (ushort)(right.Length * 2 + 2);
            try {
                uint status = LsaAddAccountRights(policy, sid, rights, 1);
                if (status != 0) {
                    throw new System.ComponentModel.Win32Exception(LsaNtStatusToWinError(status));
                }
            } finally {
                Marshal.FreeHGlobal(rights[0].Buffer);
                LsaClose(policy);
            }
        }

        public static void RemoveAllRights(byte[] sid) {
            IntPtr policy = Open();
            try {
                uint status = LsaRemoveAccountRights(policy, sid, true, null, 0);
                // An account without rights is not found: nothing to remove.
                if (status != 0) {
                    if (status != STATUS_OBJECT_NAME_NOT_FOUND) {
                        throw new System.ComponentModel.Win32Exception(LsaNtStatusToWinError(status));
                    }
                }
            } finally {
                LsaClose(policy);
            }
        }
    }
}
'@
}

# Get-DistroRegistered KEY: does the Lxss key (WSL's registrations of one account) hold the
# distro? Read from the registry: wsl.exe's messages are localized.
function Get-DistroRegistered([string]$Key) {
    foreach ($k in @(Get-ChildItem -LiteralPath $Key -ErrorAction SilentlyContinue)) {
        $p = Get-ItemProperty -LiteralPath $k.PSPath -ErrorAction SilentlyContinue
        if ($p -and $p.PSObject.Properties['DistributionName'] -and $p.DistributionName -eq $PitlaneDistro) { return $true }
    }
    return $false
}

function Get-SidBinary($Sid) {
    $b = New-Object byte[] $Sid.BinaryLength
    $Sid.GetBinaryForm($b, 0)
    return , $b
}

# ---------------------------------------------------------------------------------------------
# Install
# ---------------------------------------------------------------------------------------------

function Read-InstallEnv {
    $s = @{
        Server   = [string]$env:PITLANE_SERVER
        JoinUrl  = [string]$env:PITLANE_JOIN_URL
        JoinCode = [string]$env:PITLANE_JOIN_CODE
        Pin      = [string]$env:PITLANE_SERVER_PIN
        Args     = @()
    }
    $missing = @()
    if (-not $s.Server) { $missing += 'PITLANE_SERVER' }
    if (-not $s.JoinUrl) { $missing += 'PITLANE_JOIN_URL' }
    if (-not $s.JoinCode) { $missing += 'PITLANE_JOIN_CODE' }
    if ($missing.Count -gt 0) {
        throw ('not set: ' + ($missing -join ', ') + '. Paste the whole line from the join page: it sets them before irm ... | iex')
    }
    $url = '^https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$'
    $s.Server = $s.Server.Trim().TrimEnd('/')
    $s.JoinUrl = $s.JoinUrl.Trim().TrimEnd('/')
    $s.JoinCode = $s.JoinCode.Trim()
    if ($s.Server -notmatch $url) { throw ('PITLANE_SERVER is not an http(s) URL: ' + $s.Server) }
    if ($s.JoinUrl -notmatch $url) { throw ('PITLANE_JOIN_URL is not an http(s) URL: ' + $s.JoinUrl) }
    if ($s.JoinCode -notmatch '^[A-Za-z0-9_.~-]{8,256}$') { throw 'PITLANE_JOIN_CODE does not look like a join code (not shown); copy the line from the join page again' }
    $s.Pin = $s.Pin.Trim()
    if ($s.Pin) {
        if ($s.Pin -cnotmatch $PinPattern) { throw ('PITLANE_SERVER_PIN is not sha256// followed by base64: ' + $s.Pin) }
        if (-not $s.Server.StartsWith('https://')) { throw 'PITLANE_SERVER_PIN is for an https:// server' }
    }
    $words = @()
    if ($env:PITLANE_INSTALL_ARGS) { $words = @($env:PITLANE_INSTALL_ARGS.Trim() -split '\s+' | Where-Object { $_ -ne '' }) }
    if ($words.Count % 2 -ne 0) { throw 'PITLANE_INSTALL_ARGS must be pairs of an option and a value, e.g. --cpus 8 --memory 16GiB' }
    for ($i = 0; $i -lt $words.Count; $i += 2) {
        if ($words[$i] -cnotmatch '^--(name|cpus|memory|label)$') {
            throw ('PITLANE_INSTALL_ARGS: only --name, --cpus, --memory and --label are allowed, not ' + $words[$i])
        }
        if ($words[$i + 1] -notmatch '^[A-Za-z0-9._:/-]+$' -or $words[$i + 1].StartsWith('-')) {
            throw ('PITLANE_INSTALL_ARGS: ' + $words[$i] + ' needs a plain value (letters, digits, . _ : / -), not ' + $words[$i + 1])
        }
    }
    $s.Args = $words
    return $s
}

function Test-WslReady {
    $st = Invoke-Native $PitlaneWsl @('--status') 60
    if ($st.Code -ne 0) { return $false }
    # Only the Store WSL (the one `wsl --install`/`--update` installs) knows --version.
    $v = Invoke-Native $PitlaneWsl @('--version') 60
    return ($v.Code -eq 0)
}

# Test-RebootPending: a WSL feature is turned on but waits for a restart.
function Test-RebootPending {
    foreach ($f in @('VirtualMachinePlatform', 'Microsoft-Windows-Subsystem-Linux')) {
        $s = Get-WindowsOptionalFeature -Online -FeatureName $f -ErrorAction SilentlyContinue
        if ($s -and [string]$s.State -eq 'EnablePending') { return $true }
    }
    return $false
}

# Install-Wsl: returns $true when WSL 2 is ready, $false when Windows must restart first.
function Install-Wsl {
    if (-not (Test-Path $PitlaneWsl)) { throw ($PitlaneWsl + ' is missing: this Windows has no WSL support') }
    if (Test-WslReady) {
        Write-Step 'WSL is installed; updating it (wsl --update)'
        $u = Invoke-Native $PitlaneWsl @('--update') 900
        if ($u.Code -ne 0) { Write-Warn 'wsl --update did not succeed; going on with the installed WSL' }
        if (Test-RebootPending) { return $false }
        $vmp = Get-WindowsOptionalFeature -Online -FeatureName VirtualMachinePlatform -ErrorAction SilentlyContinue
        if ($vmp -and [string]$vmp.State -eq 'Disabled') {
            Write-Step 'Enabling the Windows feature Virtual Machine Platform (WSL 2 needs it)'
            $null = Enable-WindowsOptionalFeature -Online -FeatureName VirtualMachinePlatform -All -NoRestart
            return $false
        }
        return $true
    }
    Write-Step 'Installing WSL (wsl --install --no-distribution); this can take a few minutes'
    $r = Invoke-Native $PitlaneWsl @('--install', '--no-distribution') 1800
    Write-Indented $r.Output
    if ($r.Code -ne 0) {
        # Older inbox wsl.exe has no --install --no-distribution: turn the features on directly.
        Write-Step 'Enabling the Windows features for WSL 2 (Microsoft-Windows-Subsystem-Linux, VirtualMachinePlatform)'
        $null = Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Windows-Subsystem-Linux -All -NoRestart
        $null = Enable-WindowsOptionalFeature -Online -FeatureName VirtualMachinePlatform -All -NoRestart
    }
    if (Test-RebootPending) { return $false }
    if (Test-WslReady) { return $true }
    $u = Invoke-Native $PitlaneWsl @('--update') 900
    Write-Indented $u.Output
    if (Test-WslReady) { return $true }
    # Not ready and nothing says why: most often a restart finishes the installation.
    return $false
}

function Test-Virtualization {
    try {
        $cs = Get-CimInstance Win32_ComputerSystem
        if ($cs.HypervisorPresent) { return }
        $cpu = @(Get-CimInstance Win32_Processor)[0]
        if ($cpu -and -not $cpu.VirtualizationFirmwareEnabled) {
            Write-Warn 'hardware virtualization looks turned off in the firmware (BIOS/UEFI). WSL 2 needs it: turn on Intel VT-x / AMD SVM, then paste the line again.'
        }
    } catch { $null = $_ }
}

# The folders. Any member of Users may create a folder in C:\ProgramData, so the root may be there
# before this script: a folder (or a link to one, e.g. to C:\Windows\System32) that someone else
# controls. A root that is a link, or that is not owned by SYSTEM or an administrator, is refused.
# The root is created with its final ACL in one step, owned by Administrators:
#   root\     SYSTEM, Administrators: full control; pitlane: read and execute (no delete, no write)
#   state\    the same, and pitlane: write (not delete) on the folder itself, modify inside it
# so the account can neither rename nor delete the root, state\ or the scripts that run as it or as
# an administrator. It can turn an empty state\ into a link, so that is checked wherever state\ is
# used.

# Get-PathAttribute: a path's own attributes, not a link target's (GetFileAttributesEx does not
# follow reparse points, and works on broken links); $null if there is nothing there.
function Get-PathAttribute([string]$Path) {
    try { return [IO.File]::GetAttributes($Path) } catch [IO.FileNotFoundException], [IO.DirectoryNotFoundException] { return $null }
}

function Test-ReparsePoint([string]$Path) {
    $a = Get-PathAttribute $Path
    return ($null -ne $a -and ($a -band [IO.FileAttributes]::ReparsePoint))
}

# Assert-TrustedDir: PATH is a real folder (not a link, not a file), owned by SYSTEM,
# Administrators or the administrator running this.
function Assert-TrustedDir([string]$Path) {
    $a = Get-PathAttribute $Path
    if ($null -eq $a) { throw ($Path + ' is missing') }
    if ($a -band [IO.FileAttributes]::ReparsePoint) { throw ($Path + ' is a link (junction or symbolic link), not a folder: someone may be redirecting this installer. Check it, delete the link (rmdir "' + $Path + '"), then run this again') }
    if (-not ($a -band [IO.FileAttributes]::Directory)) { throw ($Path + ' is a file, not a folder; delete it, then run this again') }
    $owner = (Get-Acl -LiteralPath $Path).GetOwner([Security.Principal.SecurityIdentifier])
    $trusted = @($SidSystem, $SidAdministrators, [Security.Principal.WindowsIdentity]::GetCurrent().User.Value)
    if ($trusted -notcontains $owner.Value) {
        $name = $owner.Value
        try { $name = $owner.Translate([Security.Principal.NTAccount]).Value } catch { $null = $_ }
        throw ($Path + ' already exists and is owned by ' + $name + ', not by SYSTEM or Administrators: someone else made it. Check it, delete it, then run this again')
    }
}

#   control\  SYSTEM, Administrators: full control; the owner (the user who ran the installer):
#             write (not delete) on the folder itself, modify inside it; pitlane and Users: read
#   bin\      SYSTEM, Administrators: full control; Users (pitlane too): read and execute
function Get-DirSecurity([switch]$State, [switch]$Control, [switch]$Bin) {
    $acl = New-Object Security.AccessControl.DirectorySecurity
    $acl.SetOwner((Get-Sid $SidAdministrators))
    $acl.SetAccessRuleProtection($true, $false)
    $all = [Security.AccessControl.InheritanceFlags]'ContainerInherit, ObjectInherit'
    $none = [Security.AccessControl.PropagationFlags]::None
    foreach ($sid in @($SidSystem, $SidAdministrators)) {
        $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule((Get-Sid $sid), 'FullControl', $all, $none, 'Allow')))
    }
    $account = Get-AccountSid
    if ($Bin) {
        $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule((Get-Sid $SidUsers), 'ReadAndExecute', $all, $none, 'Allow')))
    } elseif ($Control) {
        $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule((Get-Sid $SidUsers), 'ReadAndExecute', $all, $none, 'Allow')))
        $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule($account, 'ReadAndExecute', $all, $none, 'Allow')))
        $owner = $script:OwnerSid
        if ($owner) {
            # As the account in state\: the folder itself without DELETE, modify inside it.
            $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule($owner, 'ReadAndExecute, Write', [Security.AccessControl.InheritanceFlags]::None, $none, 'Allow')))
            $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule($owner, 'Modify', $all, [Security.AccessControl.PropagationFlags]::InheritOnly, 'Allow')))
        }
    } elseif (-not $State) {
        $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule($account, 'ReadAndExecute', $all, $none, 'Allow')))
    } else {
        # The folder itself: list, create files and folders; no DELETE (no renaming state\).
        $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule($account, 'ReadAndExecute, Write', [Security.AccessControl.InheritanceFlags]::None, $none, 'Allow')))
        # Everything in it: modify.
        $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule($account, 'Modify', $all, [Security.AccessControl.PropagationFlags]::InheritOnly, 'Allow')))
    }
    return $acl
}

# Initialize-PitlaneDir: the root and state\ (needs the account). A state\ that is a link is removed
# (the link, not what it points to) and made again.
function Initialize-PitlaneDir {
    if ($null -eq (Get-PathAttribute $PitlaneRoot)) {
        # Created with its ACL: there is no moment in which others may write in it. If someone
        # made it in between, this returns their folder, and the check below refuses it.
        $null = [IO.Directory]::CreateDirectory($PitlaneRoot, (Get-DirSecurity))
    }
    Assert-TrustedDir $PitlaneRoot
    Set-Acl -LiteralPath $PitlaneRoot -AclObject (Get-DirSecurity)
    if (Test-ReparsePoint $PitlaneState) {
        Write-Warn ($PitlaneState + ' was a link; removing the link and making the folder again')
        [IO.Directory]::Delete($PitlaneState, $false)
    }
    if ($null -eq (Get-PathAttribute $PitlaneState)) {
        $null = [IO.Directory]::CreateDirectory($PitlaneState, (Get-DirSecurity -State))
    }
    Assert-TrustedDir $PitlaneState
    Set-Acl -LiteralPath $PitlaneState -AclObject (Get-DirSecurity -State)
    Initialize-SubDir $PitlaneControl (Get-DirSecurity -Control)
    Initialize-SubDir $PitlaneBin (Get-DirSecurity -Bin)
}

# Initialize-SubDir PATH ACL: control\ and bin\, checked and made as state\ is.
function Initialize-SubDir([string]$Path, $Acl) {
    if (Test-ReparsePoint $Path) {
        Write-Warn ($Path + ' was a link; removing the link and making the folder again')
        [IO.Directory]::Delete($Path, $false)
    }
    if ($null -eq (Get-PathAttribute $Path)) { $null = [IO.Directory]::CreateDirectory($Path, $Acl) }
    Assert-TrustedDir $Path
    Set-Acl -LiteralPath $Path -AclObject $Acl
}

# Get-OwnerSid: the PC's owner, who gets the pitlane command's control\ folder: the user who ran
# this installer. This PowerShell is elevated, so its token may be another account's (an
# administrator who typed their password for a standard user). Taken in order: the owner of
# explorer.exe in this session (the interactive user, also over Remote Desktop), the console user
# (Win32_ComputerSystem.UserName), this token's user. Never SYSTEM, a service or pitlane ($null).
function Get-OwnerSid {
    $sid = $null
    try {
        $session = [Diagnostics.Process]::GetCurrentProcess().SessionId
        foreach ($p in @(Get-CimInstance Win32_Process -Filter "Name='explorer.exe'" -ErrorAction Stop)) {
            if ($p.SessionId -ne $session) { continue }
            $o = Invoke-CimMethod -InputObject $p -MethodName GetOwnerSid -ErrorAction Stop
            if ($o -and $o.ReturnValue -eq 0 -and $o.Sid) { $sid = Get-Sid $o.Sid; break }
        }
    } catch { $null = $_ }
    if (-not $sid) {
        try {
            $name = (Get-CimInstance Win32_ComputerSystem -ErrorAction Stop).UserName
            if ($name) { $sid = (New-Object Security.Principal.NTAccount $name).Translate([Security.Principal.SecurityIdentifier]) }
        } catch { $null = $_ }
    }
    if (-not $sid) { $sid = [Security.Principal.WindowsIdentity]::GetCurrent().User }
    $account = Get-AccountSid
    if ($sid.Value -in @($SidSystem, 'S-1-5-19', 'S-1-5-20') -or ($account -and $sid.Value -eq $account.Value)) { return $null }
    return $sid
}

# The machine PATH, read and written unexpanded (it holds %SystemRoot% and the like).
function Set-MachinePathEntry([string]$Dir, [bool]$Present) {
    $key = [Microsoft.Win32.Registry]::LocalMachine.OpenSubKey('SYSTEM\CurrentControlSet\Control\Session Manager\Environment', $true)
    try {
        $old = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
        $kind = [Microsoft.Win32.RegistryValueKind]::ExpandString
        if ($null -ne $key.GetValue('Path')) { $kind = $key.GetValueKind('Path') }
        $parts = @($old.Split(';') | Where-Object { $_ -ne '' })
        $rest = @($parts | Where-Object { $_.TrimEnd('\') -ne $Dir.TrimEnd('\') })
        $new = $rest
        if ($Present) { $new = $rest + $Dir }
        if (($new -join ';') -eq ($parts -join ';')) { return $false }
        $key.SetValue('Path', ($new -join ';'), $kind)
    } finally {
        $key.Close()
    }
    Send-EnvironmentChange
    return $true
}

# Send-EnvironmentChange: tells Explorer (and so new windows) that the environment changed.
function Send-EnvironmentChange {
    try {
        if (-not ('PitlaneSetup.Env' -as [type])) {
            Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;

namespace PitlaneSetup {
    public static class Env {
        [DllImport("user32.dll", CharSet = CharSet.Unicode)]
        private static extern IntPtr SendMessageTimeout(IntPtr hWnd, uint msg, UIntPtr wParam, string lParam, uint flags, uint timeout, out UIntPtr result);

        public static void Broadcast() {
            UIntPtr result;
            // HWND_BROADCAST, WM_SETTINGCHANGE, SMTO_ABORTIFHUNG, 5 seconds.
            SendMessageTimeout((IntPtr)0xffff, 0x1A, UIntPtr.Zero, "Environment", 2, 5000, out result);
        }
    }
}
'@
        }
        [PitlaneSetup.Env]::Broadcast()
    } catch {
        Write-Warn ('could not announce the new PATH: ' + $_.Exception.Message + ' (it applies after signing out and in)')
    }
}

# Install-OwnerCommand: bin\pitlane.cmd and bin\pitlane-owner.ps1, bin\ on the machine PATH.
function Install-OwnerCommand {
    $ps1 = Join-Path $PitlaneBin 'pitlane-owner.ps1'
    $cmd = Join-Path $PitlaneBin 'pitlane.cmd'
    Write-Utf8File $ps1 ($OwnerScript -replace "`r`n", "`n")
    Write-Utf8File $cmd $OwnerCmd
    Protect-File $ps1 -UsersRead
    Protect-File $cmd -UsersRead
    if (Set-MachinePathEntry $PitlaneBin $true) { Write-Step ('Added ' + $PitlaneBin + ' to the PATH (for the command pitlane)') }
    if (@($env:Path.Split(';') | Where-Object { $_.TrimEnd('\') -eq $PitlaneBin }).Count -eq 0) { $env:Path = $env:Path.TrimEnd(';') + ';' + $PitlaneBin }
    if (-not $script:OwnerSid) {
        Write-Warn 'could not tell which user ran this installer: only administrators may change when this PC takes jobs (pitlane pause, pitlane schedule)'
    }
}

# Stop-Tray: ends the owner's tray icon (its launcher and its PowerShell), in every session.
function Stop-Tray {
    Stop-ScheduledTask -TaskName $PitlaneTrayTask -ErrorAction SilentlyContinue
    $exe = Join-Path $PitlaneBin 'pitlane-tray.exe'
    $ps1 = Join-Path $PitlaneBin 'pitlane-tray.ps1'
    $ids = @()
    foreach ($p in @(Get-CimInstance Win32_Process -Filter "Name='pitlane-tray.exe' OR Name='powershell.exe'" -ErrorAction SilentlyContinue)) {
        $line = [string]$p.CommandLine
        if ($p.ExecutablePath -eq $exe -or $line.IndexOf($ps1, [StringComparison]::OrdinalIgnoreCase) -ge 0) {
            Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue
            $ids += $p.ProcessId
        }
    }
    # Stop-Process does not wait: the launcher must be gone before it is replaced.
    if ($ids.Count -gt 0) { Wait-Process -Id $ids -Timeout 15 -ErrorAction SilentlyContinue }
}

# Install-Tray: bin\pitlane-tray.ps1 and its launcher, the task "Pitlane tray" that starts it
# when the owner signs in (as the owner, not elevated), and starts it now. Without a known owner
# there is no icon: the pitlane command still works for administrators.
function Install-Tray {
    Stop-Tray
    $ps1 = Join-Path $PitlaneBin 'pitlane-tray.ps1'
    $exe = Join-Path $PitlaneBin 'pitlane-tray.exe'
    Write-Utf8File $ps1 ($TrayScript -replace "`r`n", "`n")
    Protect-File $ps1 -UsersRead
    $launch = $null
    try {
        foreach ($old in @(Get-ChildItem -LiteralPath $PitlaneBin -Filter 'pitlane-tray.exe.old-*' -ErrorAction SilentlyContinue)) {
            Remove-Item -LiteralPath $old.FullName -Force -ErrorAction SilentlyContinue
        }
        if (Test-Path -LiteralPath $exe) {
            # A running exe cannot be deleted but can be renamed: set aside, removed next time.
            try { Remove-Item -LiteralPath $exe -Force } catch { Rename-Item -LiteralPath $exe -NewName ('pitlane-tray.exe.old-' + [Guid]::NewGuid().ToString('N')) }
        }
        Add-Type -TypeDefinition $TrayLauncherSource -OutputAssembly $exe -OutputType WindowsApplication
        Protect-File $exe -UsersRead
        $launch = New-ScheduledTaskAction -Execute $exe
    } catch {
        # Without the launcher the icon still works; a console window flashes at sign-in.
        Write-Warn ('could not build the tray launcher (' + $_.Exception.Message + '); starting the icon with PowerShell directly')
        $ps = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'
        $launch = New-ScheduledTaskAction -Execute $ps -Argument ('-NoProfile -ExecutionPolicy Bypass -STA -WindowStyle Hidden -File "' + $ps1 + '"')
    }
    if (-not $script:OwnerSid) {
        Unregister-ScheduledTask -TaskName $PitlaneTrayTask -Confirm:$false -ErrorAction SilentlyContinue
        Write-Warn 'could not tell which user ran this installer: no Pitlane icon next to the clock (pitlane pause and pitlane schedule work as administrator)'
        return
    }
    try {
        $user = $script:OwnerSid.Translate([Security.Principal.NTAccount]).Value
        $trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
        $principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
        $settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -MultipleInstances IgnoreNew -Priority 7
        $null = Register-ScheduledTask -TaskName $PitlaneTrayTask -Action $launch -Trigger $trigger -Principal $principal -Settings $settings -Description 'The Pitlane icon next to the clock: when this PC takes Pitlane jobs.' -Force
        Start-ScheduledTask -TaskName $PitlaneTrayTask
        Write-Step ('Added the Pitlane icon next to the clock for ' + $user + ' (it starts at sign-in)')
    } catch {
        Write-Warn ('could not set up the Pitlane icon next to the clock: ' + $_.Exception.Message + ' (pitlane pause and pitlane schedule still work)')
    }
}

# Grant-TaskRead: lets Users read the task (not change or run it), so that `pitlane status` in the
# owner's normal window can show its state.
function Grant-TaskRead {
    try {
        $svc = New-Object -ComObject Schedule.Service
        $svc.Connect()
        $task = $svc.GetFolder('\').GetTask($PitlaneTask)
        # 4: DACL_SECURITY_INFORMATION.
        $sd = New-Object Security.AccessControl.RawSecurityDescriptor ([string]$task.GetSecurityDescriptor(4))
        $users = Get-Sid $SidUsers
        foreach ($ace in @($sd.DiscretionaryAcl)) {
            if ($ace -is [Security.AccessControl.CommonAce] -and $ace.SecurityIdentifier -eq $users -and $ace.AceQualifier -eq 'AccessAllowed') { return }
        }
        # 0x120089: FILE_GENERIC_READ ("FR").
        $ace = New-Object Security.AccessControl.CommonAce ([Security.AccessControl.AceFlags]::None), ([Security.AccessControl.AceQualifier]::AccessAllowed), 0x120089, $users, $false, $null
        $sd.DiscretionaryAcl.InsertAce($sd.DiscretionaryAcl.Count, $ace)
        $task.SetSecurityDescriptor($sd.GetSddlForm([Security.AccessControl.AccessControlSections]::Access), 0)
    } catch {
        Write-Warn ('could not let users see the task ' + $PitlaneTask + ' (pitlane status shows its state to administrators only): ' + $_.Exception.Message)
    }
}

# Test-StateDir: may an administrator read and write in state\? (A real folder, not a link.)
function Test-StateDir {
    $a = Get-PathAttribute $PitlaneState
    return ($null -ne $a -and ($a -band [IO.FileAttributes]::Directory) -and -not ($a -band [IO.FileAttributes]::ReparsePoint))
}

# Remove-Tree: deletes PATH and everything in it without following links: a junction or
# symbolic link is removed itself, never what it points to. (Windows PowerShell 5.1's
# Remove-Item -Recurse follows junctions.)
function Remove-Tree([string]$Path) {
    $a = Get-PathAttribute $Path
    if ($null -eq $a) { return }
    if ($a -band [IO.FileAttributes]::ReparsePoint) {
        if ($a -band [IO.FileAttributes]::Directory) { [IO.Directory]::Delete($Path, $false) } else { [IO.File]::Delete($Path) }
        return
    }
    if ($a -band [IO.FileAttributes]::Directory) {
        foreach ($e in @([IO.Directory]::GetFileSystemEntries($Path))) { Remove-Tree $e }
        [IO.Directory]::Delete($Path, $false)
        return
    }
    if ($a -band [IO.FileAttributes]::ReadOnly) { [IO.File]::SetAttributes($Path, [IO.FileAttributes]::Normal) }
    [IO.File]::Delete($Path)
}

# ConvertTo-SafeText: install.log is written by the account pitlane (and by what runs in the
# distro): drop control and format characters (escape sequences, bidi overrides) but tabs before
# an administrator's console shows it.
function ConvertTo-SafeText([string]$Text) {
    return ($Text -replace '(?!\t)[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]', '')
}

# Protect-File: owned by Administrators; SYSTEM and Administrators only, plus read for pitlane if
# asked: the scripts the task runs, and the copy of this installer that administrators run, are
# not the account's to change.
function Protect-File([string]$Path, [switch]$AccountReads, [switch]$UsersRead) {
    $acl = New-Object Security.AccessControl.FileSecurity
    $acl.SetOwner((Get-Sid $SidAdministrators))
    $acl.SetAccessRuleProtection($true, $false)
    foreach ($sid in @($SidSystem, $SidAdministrators)) {
        $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule((Get-Sid $sid), 'FullControl', 'Allow')))
    }
    if ($AccountReads) {
        $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule((Get-AccountSid), 'ReadAndExecute', 'Allow')))
    }
    if ($UsersRead) {
        $acl.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule((Get-Sid $SidUsers), 'ReadAndExecute', 'Allow')))
    }
    Set-Acl -LiteralPath $Path -AclObject $acl
}

# Set-Account creates or updates the local account pitlane with a new random password and
# returns that password (to be handed to Task Scheduler and then dropped).
function Set-Account {
    $pw = Get-RandomPassword
    $secure = ConvertTo-SecureString $pw -AsPlainText -Force
    $u = Get-LocalUser -Name $PitlaneAccount -ErrorAction SilentlyContinue
    if ($u) {
        Write-Step ('Account ' + $PitlaneAccount + ': exists; setting a new random password')
        Set-LocalUser -Name $PitlaneAccount -Password $secure -PasswordNeverExpires $true -AccountNeverExpires -UserMayChangePassword $false
        Enable-LocalUser -Name $PitlaneAccount
    } else {
        Write-Step ('Creating the hidden local account ' + $PitlaneAccount + ' (not an administrator; random password, not shown or saved)')
        $null = New-LocalUser -Name $PitlaneAccount -Password $secure -PasswordNeverExpires -AccountNeverExpires -UserMayNotChangePassword `
            -FullName 'Pitlane' -Description 'Runs the Pitlane WSL machine (task Pitlane)'
    }
    $sid = Get-AccountSid
    # A member of Users like any local account (fails harmlessly when it is one already).
    Add-LocalGroupMember -SID $SidUsers -Member (Get-LocalUser -Name $PitlaneAccount) -ErrorAction SilentlyContinue
    # Not on the sign-in screen.
    $key = 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon\SpecialAccounts\UserList'
    # Never New-Item -Force on an existing key: it would drop the other values.
    if (-not (Test-Path $key)) { $null = New-Item -Path $key -Force }
    $null = New-ItemProperty -Path $key -Name $PitlaneAccount -Value 0 -PropertyType DWord -Force
    Initialize-Lsa
    [PitlaneSetup.Lsa]::AddRight((Get-SidBinary $sid), 'SeBatchLogonRight')
    return $pw
}

function Save-InstallerCopy([string]$JoinUrl) {
    $dest = Join-Path $PitlaneRoot 'install.ps1'
    try {
        if ($PitlaneSelf -and (Test-Path -LiteralPath $PitlaneSelf)) {
            if ((Resolve-Path -LiteralPath $PitlaneSelf).Path -ne $dest) { Copy-Item -LiteralPath $PitlaneSelf -Destination $dest -Force }
        } else {
            [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
            (New-Object Net.WebClient).DownloadFile($JoinUrl + '/join/install.ps1', $dest)
        }
        Protect-File $dest
        return $true
    } catch {
        Write-Warn ('could not keep a copy of this installer in ' + $dest + ': ' + $_.Exception.Message)
        return $false
    }
}

function Register-PitlaneTask([string]$Password) {
    $action = New-ScheduledTaskAction -Execute (Join-Path $PitlaneRoot 'pitlane-wsl.cmd') -WorkingDirectory $PitlaneRoot
    $boot = New-ScheduledTaskTrigger -AtStartup
    # Every 5 minutes as well, indefinitely: starts the runner again if it is not running (a
    # running one makes the new start a no-op, MultipleInstances IgnoreNew).
    $watch = New-ScheduledTaskTrigger -Once -At ((Get-Date).AddMinutes(5)) -RepetitionInterval (New-TimeSpan -Minutes 5)
    $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) `
        -StartWhenAvailable -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -DontStopOnIdleEnd -MultipleInstances IgnoreNew
    # -User with -Password: LogonType Password, "run whether user is logged on or not".
    $null = Register-ScheduledTask -TaskName $PitlaneTask -TaskPath '\' -Action $action -Trigger @($boot, $watch) -Settings $settings `
        -User ($env:COMPUTERNAME + '\' + $PitlaneAccount) -Password $Password -RunLevel Limited -Force `
        -Description 'Pitlane: keeps the WSL distro pitlane (the Pitlane machine agent) running, with nobody logged in.'
}

function Stop-PitlaneTask {
    $t = Get-ScheduledTask -TaskName $PitlaneTask -ErrorAction SilentlyContinue
    if ($t -and [string]$t.State -eq 'Running') {
        Stop-ScheduledTask -TaskName $PitlaneTask
        Start-Sleep -Seconds 2
    }
}

function Get-LogSize {
    if ((Test-StateDir) -and (Test-Path -LiteralPath $PitlaneLog)) { return (Get-Item -LiteralPath $PitlaneLog).Length }
    return 0
}

# Watch-Log prints install.log from OFFSET on until PITLANE-JOINED (returns 'joined'), a
# final PITLANE-FAILED or three failures (returns 'failed'), the task stopping without writing
# anything (returns 'stopped') or 30 minutes (returns 'timeout').
function Watch-Log([long]$Offset) {
    $deadline = (Get-Date).AddMinutes(30)
    $lastGrowth = Get-Date
    $seen = $false
    $pending = ''
    $failures = 0
    $script:LastFailure = $null
    $utf8 = New-Object Text.UTF8Encoding $false
    while ((Get-Date) -lt $deadline) {
        if ((Test-StateDir) -and -not (Test-ReparsePoint $PitlaneLog) -and (Test-Path -LiteralPath $PitlaneLog)) {
            $fs = $null
            try {
                $fs = [IO.File]::Open($PitlaneLog, 'Open', 'Read', 'ReadWrite, Delete')
                if ($fs.Length -lt $Offset) { $Offset = 0 }
                if ($fs.Length -gt $Offset) {
                    $null = $fs.Seek($Offset, 'Begin')
                    $buf = New-Object byte[] ($fs.Length - $Offset)
                    $n = $fs.Read($buf, 0, $buf.Length)
                    $Offset += $n
                    $pending += $utf8.GetString($buf, 0, $n)
                    $lastGrowth = Get-Date
                    $seen = $true
                }
            } catch {
                $null = $_
            } finally {
                if ($fs) { $fs.Close() }
            }
            while (($i = $pending.IndexOf("`n")) -ge 0) {
                $line = ConvertTo-SafeText ($pending.Substring(0, $i).TrimEnd("`r"))
                $pending = $pending.Substring($i + 1)
                Write-Say ('    ' + $line)
                if ($line -match 'PITLANE-JOINED') { return 'joined' }
                if ($line -match 'PITLANE-FAILED: (.*)$') {
                    $failures++
                    $script:LastFailure = $Matches[1]
                    if ($line -match 'not retrying' -or $failures -ge 3) { return 'failed' }
                }
            }
        }
        # Nothing at all for 3 minutes: the task never got going (logon refused?). Once it has
        # written, give the restarts (every minute, and the 5-minute trigger) time.
        $quiet = 180
        if ($seen) { $quiet = 420 }
        if (((Get-Date) - $lastGrowth).TotalSeconds -gt $quiet) {
            $t = Get-ScheduledTask -TaskName $PitlaneTask -ErrorAction SilentlyContinue
            if (-not $t -or [string]$t.State -ne 'Running') { return 'stopped' }
        }
        Start-Sleep -Seconds 2
    }
    return 'timeout'
}

function Format-TaskResult($Code) {
    $c = [int64]$Code
    if ($c -lt 0) { $c += 4294967296 }
    switch ($c) {
        0 { return '0 (success)' }
        267009 { return '0x41301 (running)' }
        267011 { return '0x41303 (has not run yet)' }
        2147943726 { return '0x8007052E (logon failure: the account or its password was refused)' }
        2147942405 { return '0x80070005 (access denied)' }
        default { return ('0x{0:X8}' -f $c) }
    }
}

function Write-ManageHelp {
    $copy = Join-Path $PitlaneRoot 'install.ps1'
    Write-Say ('  status:     powershell -NoProfile -ExecutionPolicy Bypass -File "' + $copy + '" -Status')
    Write-Say ('  uninstall:  powershell -NoProfile -ExecutionPolicy Bypass -File "' + $copy + '" -Uninstall')
    Write-Say ('  log:        ' + $PitlaneLog)
    Write-Say 'When this PC takes jobs: the Pitlane icon next to the clock (click it; it may sit under the ^ arrow),'
    Write-Say 'or in a new (normal) PowerShell or cmd window:'
    Write-Say '  pitlane pause           (pitlane resume; pitlane status)'
    Write-Say '  pitlane schedule "Sun-Fri 18:00-08:00, Sat-Sun"   (local time; pitlane schedule --clear)'
}

function Invoke-Install {
    $s = Read-InstallEnv
    Write-Step ('Pitlane installer for Windows: server ' + $s.Server + ', this PC ' + $env:COMPUTERNAME + ' (' + (Get-NativeArch) + ', build ' + (Get-WindowsBuild) + ')')
    Test-Virtualization
    if (-not (Install-Wsl)) {
        Write-Say ''
        Write-Say 'WSL is installed, but Windows must restart to finish.'
        Write-Say 'Restart this PC, then open PowerShell as administrator and paste the same line again.'
        return 0
    }
    Write-Step ('WSL 2 is ready')

    # Checked before anything else is done (Initialize-PitlaneDir checks again).
    if ($null -ne (Get-PathAttribute $PitlaneRoot)) { Assert-TrustedDir $PitlaneRoot }
    $pw = Set-Account
    $script:OwnerSid = Get-OwnerSid
    try {
        Write-Step ('Writing ' + $PitlaneRoot)
        Initialize-PitlaneDir
        Install-OwnerCommand
        $runner = Join-Path $PitlaneRoot 'pitlane-wsl.ps1'
        $cmd = Join-Path $PitlaneRoot 'pitlane-wsl.cmd'
        Write-Utf8File $runner ($RunnerScript -replace "`r`n", "`n")
        Write-Utf8File $cmd $RunnerCmd
        Protect-File $runner -AccountReads
        Protect-File $cmd -AccountReads
        $null = Save-InstallerCopy $s.JoinUrl
        # A fresh join.env starts the attempts again. (Remove-Tree: the account may have put links
        # there.)
        foreach ($f in @('join.env', 'join.env.failed', 'join.attempts')) { Remove-Tree (Join-Path $PitlaneState $f) }
        # Left in the root by an earlier version of this installer.
        foreach ($f in @('join.env', 'join.env.failed', 'join.attempts', 'install.log', 'download')) { Remove-Tree (Join-Path $PitlaneRoot $f) }
        $envLines = @(
            '# Written by the Pitlane installer; deleted by pitlane-wsl.ps1 once the machine has joined.',
            ('PITLANE_SERVER=' + $s.Server),
            ('PITLANE_SERVER_PIN=' + $s.Pin),
            ('PITLANE_JOIN_URL=' + $s.JoinUrl),
            ('PITLANE_JOIN_CODE=' + $s.JoinCode),
            ('PITLANE_INSTALL_ARGS=' + ($s.Args -join ' '))
        )
        if (-not (Test-StateDir)) { throw ($PitlaneState + ' changed into a link while being written; run this again') }
        Write-Utf8File (Join-Path $PitlaneState 'join.env') (($envLines -join "`r`n") + "`r`n")

        Stop-PitlaneTask
        Write-Step ('Registering the scheduled task ' + $PitlaneTask + ' (runs as ' + $PitlaneAccount + ' at startup, whether anyone is logged on or not)')
        Register-PitlaneTask $pw
        Grant-TaskRead
        Install-Tray
    } finally {
        $pw = $null
    }
    $offset = Get-LogSize
    Start-ScheduledTask -TaskName $PitlaneTask
    Write-Step 'Started. Following install.log (the first run downloads Ubuntu and installs Docker and Tailscale: 5 to 15 minutes)'

    $result = Watch-Log $offset
    Write-Say ''
    switch ($result) {
        'joined' {
            Write-Say 'Pitlane machine ready.'
            Write-Say '  It appears on the server''s Machines page under this PC''s name.'
            Write-Say ('  It runs in the WSL distro "' + $PitlaneDistro + '" of the hidden account ' + $PitlaneAccount + ', started by the task ' + $PitlaneTask + ' at every startup:')
            Write-Say '  it works with nobody logged in to Windows. Keep the PC on and plugged in, and sleep off if it should take jobs.'
            Write-ManageHelp
            return 0
        }
        'failed' {
            Write-Say ('The machine did not join: ' + (ConvertTo-SafeText $script:LastFailure))
            Write-ManageHelp
            return 1
        }
        'stopped' {
            $info = Get-ScheduledTaskInfo -TaskName $PitlaneTask -ErrorAction SilentlyContinue
            $res = 'unknown'
            if ($info) { $res = Format-TaskResult $info.LastTaskResult }
            Write-Say ('The task ' + $PitlaneTask + ' is not running and has written nothing for minutes (last result ' + $res + ').')
            Write-Say '  Check Task Scheduler (taskschd.msc), task Pitlane, History; and that nothing blocks "Log on as a batch job" for local accounts.'
            Write-ManageHelp
            return 1
        }
        default {
            Write-Say 'Still not joined after 30 minutes. The task keeps working in the background; check on it later:'
            Write-ManageHelp
            return 1
        }
    }
}

# ---------------------------------------------------------------------------------------------
# Status
# ---------------------------------------------------------------------------------------------

function Invoke-Status {
    $t = Get-ScheduledTask -TaskName $PitlaneTask -ErrorAction SilentlyContinue
    if (-not $t) {
        Write-Say ('Task ' + $PitlaneTask + ': not installed')
    } else {
        $info = Get-ScheduledTaskInfo -TaskName $PitlaneTask
        Write-Say ('Task ' + $PitlaneTask + ': ' + $t.State + ', last run ' + $info.LastRunTime + ', last result ' + (Format-TaskResult $info.LastTaskResult))
    }
    $u = Get-LocalUser -Name $PitlaneAccount -ErrorAction SilentlyContinue
    if ($u) { Write-Say ('Account ' + $PitlaneAccount + ': present, ' + $(if ($u.Enabled) { 'enabled' } else { 'disabled' })) } else { Write-Say ('Account ' + $PitlaneAccount + ': not present') }
    # The distro is registered for the account pitlane, so `wsl -l` here would not list it. Its
    # registration is in that account's registry (loaded while the task runs); its disk is in
    # C:\ProgramData\Pitlane\distro.
    $registered = $null
    if ($u) {
        $key = 'Registry::HKEY_USERS\' + $u.SID.Value + '\Software\Microsoft\Windows\CurrentVersion\Lxss'
        if (Test-Path -LiteralPath $key) { $registered = Get-DistroRegistered $key }
    }
    $stateOk = Test-StateDir
    if (-not $stateOk -and (Test-ReparsePoint $PitlaneState)) { Write-Warn ($PitlaneState + ' is a link, not a folder: not reading it. Run the installer again (it replaces the link) or uninstall') }
    $vhdx = Join-Path $PitlaneState 'distro\ext4.vhdx'
    $disk = 'no disk'
    if ($stateOk -and (Test-Path -LiteralPath $vhdx)) { $disk = ('disk ' + $vhdx + ', ' + [math]::Round((Get-Item -LiteralPath $vhdx).Length / 1GB, 1) + ' GB') }
    if ($null -eq $registered) {
        Write-Say ('Distro ' + $PitlaneDistro + ': registration not readable (the account is not logged on); ' + $disk)
    } elseif ($registered) {
        Write-Say ('Distro ' + $PitlaneDistro + ': registered; ' + $disk)
    } else {
        Write-Say ('Distro ' + $PitlaneDistro + ': not registered; ' + $disk)
    }
    foreach ($f in @('join.env', 'join.env.failed')) {
        if ($stateOk -and (Test-Path -LiteralPath (Join-Path $PitlaneState $f))) { Write-Say ($f + ': present' + $(if ($f -eq 'join.env') { ' (not joined yet)' } else { ' (join gave up: paste the install line again)' })) }
    }
    if ($stateOk -and -not (Test-ReparsePoint $PitlaneLog) -and (Test-Path -LiteralPath $PitlaneLog)) {
        # Written by the account pitlane: printed without control characters.
        $marks = @(Select-String -LiteralPath $PitlaneLog -Pattern 'PITLANE-(JOINED|FAILED)' -ErrorAction SilentlyContinue)
        if ($marks.Count -gt 0) { Write-Say ('Last result: ' + (ConvertTo-SafeText $marks[$marks.Count - 1].Line)) }
        Write-Say ('Last lines of ' + $PitlaneLog + ':')
        Get-Content -LiteralPath $PitlaneLog -Tail 25 | ForEach-Object { Write-Say ('    ' + (ConvertTo-SafeText $_)) }
    } else {
        Write-Say ($PitlaneLog + ': none yet')
    }
    return 0
}

# ---------------------------------------------------------------------------------------------
# Uninstall
# ---------------------------------------------------------------------------------------------

# Remove-Distro unregisters the distro. It belongs to the account pitlane, so it runs
# `wsl.exe --unregister pitlane` as that account, in a one-off task.
function Remove-Distro {
    $pw = Get-RandomPassword
    try {
        Set-LocalUser -Name $PitlaneAccount -Password (ConvertTo-SecureString $pw -AsPlainText -Force)
        $action = New-ScheduledTaskAction -Execute $PitlaneWsl -Argument ('--unregister ' + $PitlaneDistro)
        $settings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit (New-TimeSpan -Minutes 10) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
        $null = Register-ScheduledTask -TaskName $PitlaneUninstallTask -TaskPath '\' -Action $action -Settings $settings `
            -User ($env:COMPUTERNAME + '\' + $PitlaneAccount) -Password $pw -RunLevel Limited -Force
    } finally {
        $pw = $null
    }
    try {
        $before = (Get-ScheduledTaskInfo -TaskName $PitlaneUninstallTask).LastRunTime
        Start-ScheduledTask -TaskName $PitlaneUninstallTask
        $deadline = (Get-Date).AddMinutes(10)
        while ((Get-Date) -lt $deadline) {
            Start-Sleep -Seconds 2
            $t = Get-ScheduledTask -TaskName $PitlaneUninstallTask
            $info = Get-ScheduledTaskInfo -TaskName $PitlaneUninstallTask
            if ([string]$t.State -ne 'Running' -and $info.LastRunTime -ne $before -and $info.LastTaskResult -ne 267009) {
                if ($info.LastTaskResult -eq 0) {
                    Write-Step ('Unregistered the WSL distro ' + $PitlaneDistro)
                } else {
                    Write-Warn ('wsl.exe --unregister ' + $PitlaneDistro + ' as ' + $PitlaneAccount + ' ended with ' + (Format-TaskResult $info.LastTaskResult) + ' (fine if the distro was never imported)')
                }
                return
            }
        }
        Write-Warn 'unregistering the distro did not finish within 10 minutes'
    } finally {
        Unregister-ScheduledTask -TaskName $PitlaneUninstallTask -Confirm:$false -ErrorAction SilentlyContinue
    }
}

# Stop-AccountProcess: ends whatever still runs as the account, so that nothing changes state\
# while it is deleted.
function Stop-AccountProcess($Sid) {
    foreach ($p in @(Get-CimInstance Win32_Process -ErrorAction SilentlyContinue)) {
        $o = Invoke-CimMethod -InputObject $p -MethodName GetOwnerSid -ErrorAction SilentlyContinue
        if ($o -and $o.Sid -eq $Sid.Value) { Stop-Process -Id $p.ProcessId -Force -ErrorAction SilentlyContinue }
    }
}

function Invoke-Uninstall {
    Write-Step 'Removing Pitlane from this PC'
    Stop-Tray
    if (Get-ScheduledTask -TaskName $PitlaneTrayTask -ErrorAction SilentlyContinue) {
        Unregister-ScheduledTask -TaskName $PitlaneTrayTask -Confirm:$false
        Write-Step ('Removed the scheduled task ' + $PitlaneTrayTask + ' (the icon next to the clock)')
    }
    if (Get-ScheduledTask -TaskName $PitlaneTask -ErrorAction SilentlyContinue) {
        Stop-PitlaneTask
        Unregister-ScheduledTask -TaskName $PitlaneTask -Confirm:$false
        Write-Step ('Removed the scheduled task ' + $PitlaneTask)
    }
    $sid = Get-AccountSid
    if ($sid) {
        Remove-Distro
        Stop-AccountProcess $sid
        # The account's logon session can take a moment to end after its tasks.
        $profileGone = $false
        for ($i = 0; $i -lt 30 -and -not $profileGone; $i++) {
            $p = Get-CimInstance Win32_UserProfile -Filter ("SID='" + $sid.Value + "'") -ErrorAction SilentlyContinue
            if (-not $p) { $profileGone = $true; break }
            if (-not $p.Loaded) {
                try { $p | Remove-CimInstance -ErrorAction Stop; $profileGone = $true; Write-Step ('Removed the profile of ' + $PitlaneAccount) } catch { $null = $_ }
            }
            if (-not $profileGone) { Start-Sleep -Seconds 2 }
        }
        if (-not $profileGone) { Write-Warn ('could not remove the profile of ' + $PitlaneAccount + ' (still in use); remove it after a restart: System Properties, Advanced, User Profiles') }
        Initialize-Lsa
        try { [PitlaneSetup.Lsa]::RemoveAllRights((Get-SidBinary $sid)) } catch { Write-Warn ('could not remove the user rights of ' + $PitlaneAccount + ': ' + $_.Exception.Message) }
        Remove-LocalUser -SID $sid
        Write-Step ('Removed the account ' + $PitlaneAccount)
    }
    Remove-ItemProperty -Path 'HKLM:\SOFTWARE\Microsoft\Windows NT\CurrentVersion\Winlogon\SpecialAccounts\UserList' -Name $PitlaneAccount -ErrorAction SilentlyContinue
    if (Set-MachinePathEntry $PitlaneBin $false) { Write-Step ('Removed ' + $PitlaneBin + ' from the PATH') }
    if ($null -ne (Get-PathAttribute $PitlaneRoot)) {
        Set-Location -LiteralPath $env:SystemRoot
        # The join values first, whatever else cannot be deleted yet (e.g. a disk still in use).
        if (Test-StateDir) {
            foreach ($f in @('join.env', 'join.env.failed', 'join.attempts')) {
                try { Remove-Tree (Join-Path $PitlaneState $f) } catch { Write-Warn ('could not delete ' + (Join-Path $PitlaneState $f) + ': ' + $_.Exception.Message) }
            }
        }
        $gone = $false
        for ($i = 0; $i -lt 15 -and -not $gone; $i++) {
            # Never Remove-Item -Recurse: the account may have left links in state\.
            try { Remove-Tree $PitlaneRoot } catch { $null = $_ }
            $gone = ($null -eq (Get-PathAttribute $PitlaneRoot))
            if (-not $gone) { Start-Sleep -Seconds 2 }
        }
        if ($gone) { Write-Step ('Removed ' + $PitlaneRoot) } else { Write-Warn ('could not remove all of ' + $PitlaneRoot + '; delete it after a restart') }
    }
    Write-Say ''
    Write-Say 'Pitlane is removed from this PC. WSL itself stays installed.'
    Write-Say '  The server still lists this machine (offline) until an admin runs: pitlane machine remove <name>'
    Write-Say '  Its Tailscale device stays in the tailnet until it is removed in the Tailscale admin console (Machines).'
    return 0
}

# ---------------------------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------------------------

function Invoke-Pitlane([bool]$WantUninstall, [bool]$WantStatus) {
    Set-StrictMode -Version 2
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'
    $action = 'install'
    if ($env:PITLANE_ACTION) { $action = $env:PITLANE_ACTION.Trim().ToLowerInvariant() }
    if ($WantUninstall) { $action = 'uninstall' }
    if ($WantStatus) { $action = 'status' }
    try {
        if ($action -notin @('install', 'status', 'uninstall')) { throw ('PITLANE_ACTION must be install, status or uninstall, not ' + $action) }
        # A 32-bit PowerShell sees SysWOW64 as System32, where there is no wsl.exe.
        if (-not [Environment]::Is64BitProcess) { throw 'this is 32-bit PowerShell (x86): open "Windows PowerShell" (not x86) as administrator and paste the line again' }
        if (-not (Test-Admin)) { throw 'run this in PowerShell as administrator (right-click PowerShell, Run as administrator), then paste the line again' }
        $build = Get-WindowsBuild
        if ($build -lt 19041) { throw ('Windows build ' + $build + ' is too old: Pitlane needs Windows 10 version 2004 (build 19041) or later, or Windows 11') }
        $arch = Get-NativeArch
        if ($arch -ne 'x64' -and $arch -ne 'ARM64') { throw ('unsupported CPU architecture ' + $arch + ': Pitlane needs x64 or ARM64 Windows') }
        switch ($action) {
            'status' { return (Invoke-Status) }
            'uninstall' { return (Invoke-Uninstall) }
            default { return (Invoke-Install) }
        }
    } catch {
        Write-Host ('error: ' + $_.Exception.Message) -ForegroundColor Red
        return 1
    }
}

# Under `irm ... | iex` this runs in the caller's session: no `exit` there, it would close the
# window before the message can be read. As a file, the exit code is the result.
$PitlaneResult = Invoke-Pitlane $Uninstall.IsPresent $Status.IsPresent
if ($PitlaneSelf) { exit $PitlaneResult }
