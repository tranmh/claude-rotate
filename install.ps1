# Installs claude-rotate for the current Windows user. No administrator rights needed.
# Normally started through install.bat, which gets around the script execution policy:
#
#   install.bat                    build, install, start, and start at every logon
#   install.bat \\server\share     the same, and sync with that network share
#
# Safe to run again: it stops the running copy, rebuilds and starts it again.
# Run again without a share, it keeps the share stored by an earlier run.
#
# Written for Windows PowerShell 5.1, the version every Windows 10 and 11 has;
# it also runs on PowerShell 7. Keep it to 5.1 syntax and plain ASCII.
# Everything that touches the system is in a small function of its own, so
# install_test.ps1 can replace those and test the rest on any machine.
param(
    [Parameter(Position = 0)]
    [string]$Share = ''
)

$ErrorActionPreference = 'Stop'

$ShareVariable = 'CLAUDE_ROTATE_SHARE'
$RunKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Run'
$ProcessName = 'claude-rotatew'

function Test-CommandExists([string]$Name) {
    return [bool](Get-Command $Name -ErrorAction SilentlyContinue)
}

# Runs "go build" with the given arguments in the folder of this script and
# returns its exit code.
function Invoke-GoBuild([string[]]$Arguments) {
    Push-Location $PSScriptRoot
    try {
        & go build @Arguments | Out-Host
        return $LASTEXITCODE
    }
    finally {
        Pop-Location
    }
}

function Stop-Rotator {
    Get-Process -Name $ProcessName -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
}

function Test-RotatorRunning {
    return [bool](Get-Process -Name $ProcessName -ErrorAction SilentlyContinue)
}

# The share is kept in a permanent environment variable of the user.
function Get-StoredShare {
    return [Environment]::GetEnvironmentVariable($ShareVariable, 'User')
}

function Set-StoredShare([string]$Value) {
    [Environment]::SetEnvironmentVariable($ShareVariable, $Value, 'User')
}

function Register-Logon([string]$Exe) {
    Set-ItemProperty -Path $RunKey -Name 'claude-rotate' -Value ('"' + $Exe + '"')
}

# The background copy inherits the environment of this process.
function Start-Rotator([string]$Exe) {
    Start-Process -FilePath $Exe
}

function Wait-Seconds([int]$Seconds) {
    Start-Sleep -Seconds $Seconds
}

# Does the installation and returns the exit code.
function Install-ClaudeRotate([string]$Share) {
    if (-not (Test-CommandExists 'go')) {
        Write-Host 'Go is not installed or not on PATH. Get it from https://go.dev/dl/'
        return 1
    }
    if (-not (Test-CommandExists 'claude')) {
        Write-Host 'Warning: the claude command is not on PATH. claude-rotate needs it to read usage.'
    }

    $dest = Join-Path $env:LOCALAPPDATA 'claude-rotate'
    if (-not (Test-Path -LiteralPath $dest)) {
        New-Item -ItemType Directory -Path $dest | Out-Null
    }
    # claude-rotate.exe  : console program, for running by hand (-once, -dry-run, -share-init)
    # claude-rotatew.exe : the same without a console window, for running in the background
    $console = Join-Path $dest 'claude-rotate.exe'
    $background = Join-Path $dest 'claude-rotatew.exe'

    # Stop a running copy so its file can be replaced.
    Stop-Rotator
    Wait-Seconds 1

    Write-Host 'Building...'
    if ((Invoke-GoBuild @('-o', $console, '.')) -ne 0) {
        Write-Host 'Build failed.'
        return 1
    }
    if ((Invoke-GoBuild @('-ldflags', '-H=windowsgui', '-o', $background, '.')) -ne 0) {
        Write-Host 'Build failed.'
        return 1
    }
    Write-Host "Installed in $dest"

    if ($Share -ne '') {
        try {
            Set-StoredShare $Share
        }
        catch {
            Write-Host "Could not store the share path: $_"
            return 1
        }
        Write-Host "Share set to $Share (user environment variable $ShareVariable)"
    }
    else {
        # No share given: keep the one stored by an earlier run. Read the stored
        # value, because a console window that was opened before that run does
        # not have the variable.
        $Share = [string](Get-StoredShare)
        if ($Share -ne '') {
            Write-Host "Share kept: $Share"
        }
    }
    if ($Share -ne '') {
        Set-Item -Path "Env:$ShareVariable" -Value $Share
    }

    # Start at every logon of this user.
    try {
        Register-Logon $background
    }
    catch {
        Write-Host "Could not register claude-rotate to start at logon: $_"
        return 1
    }

    Start-Rotator $background
    Wait-Seconds 2
    $log = Join-Path (Join-Path $env:USERPROFILE '.claude') 'credentials-rotation.log'
    if (-not (Test-RotatorRunning)) {
        Write-Host "claude-rotate did not stay running. See $log"
        return 1
    }
    Write-Host 'claude-rotate is running in the background and will start at every logon.'

    Write-Host ''
    Write-Host "Log:   $log"
    Write-Host "Stop:  taskkill /IM $ProcessName.exe /F"
    if ($Share -ne '') {
        Write-Host 'If the pool file does not exist on the share yet, create it once:'
        Write-Host "  taskkill /IM $ProcessName.exe /F"
        Write-Host "  `"$console`" -once -share `"$Share`" -share-init"
        Write-Host "  start `"`" `"$background`""
    }
    return 0
}

# Dot-sourcing the script (as install_test.ps1 does) only defines the functions.
if ($MyInvocation.InvocationName -ne '.') {
    $code = Install-ClaudeRotate $Share | Select-Object -Last 1
    exit ([int]$code)
}
