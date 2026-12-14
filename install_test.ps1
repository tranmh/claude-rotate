# Tests for install.ps1 that run on any machine with PowerShell, Linux included:
#
#   pwsh -NoProfile -File install_test.ps1
#
# install.ps1 is dot-sourced and the functions that touch the system (registry,
# user environment, processes) are replaced by fakes that record what was
# asked of them. The two Windows programs are really cross-compiled.
# Not covered: the real registry, user environment and process handling, and
# the install.bat wrapper. Those need one run on a Windows machine.
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version 2

. (Join-Path $PSScriptRoot 'install.ps1')

$script:failed = 0
$script:checks = 0
function Check([string]$What, [bool]$Ok, $Detail = '') {
    $script:checks++
    if (-not $Ok) {
        $script:failed++
        Write-Host "FAIL: $What $Detail"
    }
}

# --- fakes -----------------------------------------------------------------
$script:state = $null
function Reset-Fakes {
    $script:state = @{
        Calls       = New-Object System.Collections.ArrayList
        Commands    = @('go', 'claude')
        BuildCodes  = @(0, 0)
        Builds      = New-Object System.Collections.ArrayList
        StoredShare = $null
        StoreFails  = $false
        RunValue    = $null
        RegFails    = $false
        Started     = $null
        StartedEnv  = $null
        Running     = $true
    }
    Remove-Item Env:CLAUDE_ROTATE_SHARE -ErrorAction SilentlyContinue
}
function Test-CommandExists([string]$Name) { return $script:state.Commands -contains $Name }
function Invoke-GoBuild([string[]]$Arguments) {
    [void]$script:state.Calls.Add('build')
    [void]$script:state.Builds.Add($Arguments)
    return $script:state.BuildCodes[$script:state.Builds.Count - 1]
}
function Stop-Rotator { [void]$script:state.Calls.Add('stop') }
function Test-RotatorRunning { return $script:state.Running }
function Get-StoredShare { return $script:state.StoredShare }
function Set-StoredShare([string]$Value) {
    if ($script:state.StoreFails) { throw 'access denied' }
    [void]$script:state.Calls.Add('store')
    $script:state.StoredShare = $Value
}
function Register-Logon([string]$Exe) {
    if ($script:state.RegFails) { throw 'access denied' }
    [void]$script:state.Calls.Add('register')
    $script:state.RunValue = $Exe
}
function Start-Rotator([string]$Exe) {
    [void]$script:state.Calls.Add('start')
    $script:state.Started = $Exe
    $script:state.StartedEnv = $env:CLAUDE_ROTATE_SHARE
}
function Wait-Seconds([int]$Seconds) { }

# Runs the installer with its messages captured; returns exit code and text.
function Run([string]$Share = '') {
    $out = Install-ClaudeRotate $Share 6>&1
    $code = $out | Where-Object { $_ -is [int] } | Select-Object -Last 1
    $text = ($out | Where-Object { $_ -isnot [int] } | ForEach-Object { "$_" }) -join "`n"
    return @{ Code = $code; Text = $text }
}

$tmp = Join-Path ([IO.Path]::GetTempPath()) ('claude-rotate-install-test-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tmp | Out-Null
$env:LOCALAPPDATA = Join-Path $tmp 'Local App Data'   # a space, as in real user names
$env:USERPROFILE = Join-Path $tmp 'profile'
New-Item -ItemType Directory -Path $env:LOCALAPPDATA | Out-Null
$dest = Join-Path $env:LOCALAPPDATA 'claude-rotate'
$console = Join-Path $dest 'claude-rotate.exe'
$background = Join-Path $dest 'claude-rotatew.exe'

try {
    # --- first install with a share ----------------------------------------
    Reset-Fakes
    $r = Run '\\server\share name'
    Check 'with share: exit code 0' ($r.Code -eq 0) $r.Code
    Check 'with share: order of steps' (($state.Calls -join ',') -eq 'stop,build,build,store,register,start') ($state.Calls -join ',')
    Check 'with share: install folder created' (Test-Path -LiteralPath $dest)
    Check 'with share: console build' (($state.Builds[0] -join '|') -eq "-o|$console|.") ($state.Builds[0] -join '|')
    Check 'with share: background build' (($state.Builds[1] -join '|') -eq "-ldflags|-H=windowsgui|-o|$background|.") ($state.Builds[1] -join '|')
    Check 'with share: share stored' ($state.StoredShare -eq '\\server\share name') $state.StoredShare
    Check 'with share: background copy gets the share' ($state.StartedEnv -eq '\\server\share name') $state.StartedEnv
    Check 'with share: logon entry is the background copy' ($state.RunValue -eq $background) $state.RunValue
    Check 'with share: background copy started' ($state.Started -eq $background) $state.Started
    Check 'with share: says share set' ($r.Text -match 'Share set to \\\\server\\share name') $r.Text
    Check 'with share: share-init hint' ($r.Text -match [regex]::Escape("`"$console`" -once -share `"\\server\share name`" -share-init")) $r.Text
    Check 'with share: no warning about claude' ($r.Text -notmatch 'Warning') $r.Text

    # --- run again without a share: the stored one is kept -------------------
    Reset-Fakes
    $state.StoredShare = '\\server\old'
    $r = Run
    Check 'kept share: exit code 0' ($r.Code -eq 0) $r.Code
    Check 'kept share: not stored again' (-not ($state.Calls -contains 'store')) ($state.Calls -join ',')
    Check 'kept share: stored value untouched' ($state.StoredShare -eq '\\server\old') $state.StoredShare
    Check 'kept share: background copy gets the share' ($state.StartedEnv -eq '\\server\old') $state.StartedEnv
    Check 'kept share: says share kept' ($r.Text -match 'Share kept: \\\\server\\old') $r.Text

    # --- a new share replaces the stored one --------------------------------
    Reset-Fakes
    $state.StoredShare = '\\server\old'
    $r = Run '\\server\new'
    Check 'new share: stored' ($state.StoredShare -eq '\\server\new') $state.StoredShare
    Check 'new share: background copy gets it' ($state.StartedEnv -eq '\\server\new') $state.StartedEnv

    # --- no share at all -----------------------------------------------------
    Reset-Fakes
    $r = Run
    Check 'no share: exit code 0' ($r.Code -eq 0) $r.Code
    Check 'no share: nothing stored' ($null -eq $state.StoredShare) $state.StoredShare
    Check 'no share: background copy has no share' ([string]$state.StartedEnv -eq '') $state.StartedEnv
    Check 'no share: no share lines' ($r.Text -notmatch 'Share|share-init') $r.Text
    Check 'no share: running message' ($r.Text -match 'is running in the background') $r.Text

    # --- failures ------------------------------------------------------------
    Reset-Fakes
    $state.Commands = @('claude')
    $r = Run '\\server\share'
    Check 'no go: exit code 1' ($r.Code -eq 1) $r.Code
    Check 'no go: nothing done' ($state.Calls.Count -eq 0) ($state.Calls -join ',')
    Check 'no go: message' ($r.Text -match 'Go is not installed') $r.Text

    Reset-Fakes
    $state.Commands = @('go')
    $r = Run
    Check 'no claude: still installs' ($r.Code -eq 0) $r.Code
    Check 'no claude: warning' ($r.Text -match 'Warning: the claude command is not on PATH') $r.Text

    foreach ($codes in @(@(1, 0), @(0, 2))) {
        Reset-Fakes
        $state.BuildCodes = $codes
        $r = Run '\\server\share'
        $label = "build fails ($($codes -join ','))"
        Check "${label}: exit code 1" ($r.Code -eq 1) $r.Code
        Check "${label}: message" ($r.Text -match 'Build failed') $r.Text
        Check "${label}: share not stored, nothing registered or started" (-not (($state.Calls -contains 'store') -or ($state.Calls -contains 'register') -or ($state.Calls -contains 'start'))) ($state.Calls -join ',')
    }

    Reset-Fakes
    $state.StoreFails = $true
    $r = Run '\\server\share'
    Check 'share cannot be stored: exit code 1' ($r.Code -eq 1) $r.Code
    Check 'share cannot be stored: message' ($r.Text -match 'Could not store the share path') $r.Text
    Check 'share cannot be stored: not started' (-not ($state.Calls -contains 'start')) ($state.Calls -join ',')

    Reset-Fakes
    $state.RegFails = $true
    $r = Run
    Check 'logon entry fails: exit code 1' ($r.Code -eq 1) $r.Code
    Check 'logon entry fails: message' ($r.Text -match 'Could not register') $r.Text
    Check 'logon entry fails: not started' (-not ($state.Calls -contains 'start')) ($state.Calls -join ',')

    Reset-Fakes
    $state.Running = $false
    $r = Run
    Check 'does not stay running: exit code 1' ($r.Code -eq 1) $r.Code
    Check 'does not stay running: message names the log' ($r.Text -match 'did not stay running' -and $r.Text -match 'credentials-rotation\.log') $r.Text

    # --- the real build, cross-compiled for Windows --------------------------
    # Load the real Invoke-GoBuild back in; the other fakes stay.
    $ast = [System.Management.Automation.Language.Parser]::ParseFile((Join-Path $PSScriptRoot 'install.ps1'), [ref]$null, [ref]$null)
    $real = $ast.Find({ param($n) $n -is [System.Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq 'Invoke-GoBuild' }, $true)
    . ([scriptblock]::Create($real.Extent.Text))
    function Test-CommandExists([string]$Name) { return $true }
    if (Get-Command go -ErrorAction SilentlyContinue) {
        Reset-Fakes
        Remove-Item -LiteralPath $dest -Recurse -Force
        $env:GOOS = 'windows'
        $env:GOARCH = 'amd64'
        try { $r = Run } finally { Remove-Item Env:GOOS, Env:GOARCH }
        Check 'real build: exit code 0' ($r.Code -eq 0) "$($r.Code) $($r.Text)"
        # A Windows program starts with MZ; the subsystem field says console (3) or windowed (2).
        function Get-Subsystem([string]$Path) {
            $b = [IO.File]::ReadAllBytes($Path)
            if ($b[0] -ne 0x4D -or $b[1] -ne 0x5A) { return -1 }
            $pe = [BitConverter]::ToInt32($b, 0x3C)
            return [BitConverter]::ToUInt16($b, $pe + 24 + 68)
        }
        Check 'real build: console program is a Windows console program' ((Test-Path -LiteralPath $console) -and (Get-Subsystem $console) -eq 3)
        Check 'real build: background program is a Windows program without console' ((Test-Path -LiteralPath $background) -and (Get-Subsystem $background) -eq 2)
    }
    else {
        Write-Host 'SKIP: go is not on PATH, the real build was not tested'
    }
}
finally {
    Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
}

if ($script:failed -gt 0) {
    Write-Host "$($script:failed) of $($script:checks) checks failed"
    exit 1
}
Write-Host "ok: $($script:checks) checks passed"
exit 0
