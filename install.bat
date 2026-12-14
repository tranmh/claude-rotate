@echo off
rem Installs claude-rotate for the current Windows user. No administrator rights needed.
rem
rem   install.bat                    build, install, start, and start at every logon
rem   install.bat \\server\share     the same, and sync with that network share
rem
rem Safe to run again: it stops the running copy, rebuilds and starts it again.
setlocal
cd /d "%~dp0"

where go >nul 2>nul
if errorlevel 1 goto :nogo

where claude >nul 2>nul
if errorlevel 1 echo Warning: the claude command is not on PATH. claude-rotate needs it to read usage.

set "DEST=%LOCALAPPDATA%\claude-rotate"
if not exist "%DEST%" mkdir "%DEST%"

rem Stop a running copy so its file can be replaced.
taskkill /IM claude-rotatew.exe /F >nul 2>nul
ping -n 2 127.0.0.1 >nul

echo Building...
rem claude-rotate.exe  : console program, for running by hand (-once, -dry-run, -share-init)
rem claude-rotatew.exe : the same without a console window, for running in the background
go build -o "%DEST%\claude-rotate.exe" .
if errorlevel 1 goto :buildfailed
go build -ldflags "-H=windowsgui" -o "%DEST%\claude-rotatew.exe" .
if errorlevel 1 goto :buildfailed
echo Installed in %DEST%

if "%~1"=="" goto :noshare
setx CLAUDE_ROTATE_SHARE "%~1" >nul
if errorlevel 1 goto :sharefailed
set "CLAUDE_ROTATE_SHARE=%~1"
echo Share set to %~1 (user environment variable CLAUDE_ROTATE_SHARE)
goto :shareready
:noshare
rem No share given: keep the one stored by an earlier run. Read it from the
rem registry, because a console window that was opened before that run (or the
rem very window it ran in) does not have the variable.
for /f "tokens=2,*" %%A in ('reg query "HKCU\Environment" /v CLAUDE_ROTATE_SHARE 2^>nul ^| find /I "CLAUDE_ROTATE_SHARE"') do set "CLAUDE_ROTATE_SHARE=%%B"
if defined CLAUDE_ROTATE_SHARE echo Share kept: %CLAUDE_ROTATE_SHARE%
:shareready

rem Start at every logon of this user.
reg add "HKCU\Software\Microsoft\Windows\CurrentVersion\Run" /v claude-rotate /t REG_SZ /d "\"%DEST%\claude-rotatew.exe\"" /f >nul
if errorlevel 1 goto :regfailed

start "" "%DEST%\claude-rotatew.exe"
ping -n 3 127.0.0.1 >nul
tasklist /FI "IMAGENAME eq claude-rotatew.exe" 2>nul | find /I "claude-rotatew.exe" >nul
if errorlevel 1 goto :notrunning
echo claude-rotate is running in the background and will start at every logon.

echo.
echo Log:   %USERPROFILE%\.claude\credentials-rotation.log
echo Stop:  taskkill /IM claude-rotatew.exe /F
if "%~1"=="" goto :done
echo If the pool file does not exist on the share yet, create it once:
echo   taskkill /IM claude-rotatew.exe /F
echo   "%DEST%\claude-rotate.exe" -once -share "%~1" -share-init
echo   start "" "%DEST%\claude-rotatew.exe"
:done
endlocal
exit /b 0

:nogo
echo Go is not installed or not on PATH. Get it from https://go.dev/dl/
exit /b 1

:buildfailed
echo Build failed.
exit /b 1

:sharefailed
echo Could not store the share path.
exit /b 1

:regfailed
echo Could not register claude-rotate to start at logon.
exit /b 1

:notrunning
echo claude-rotate did not stay running. See %USERPROFILE%\.claude\credentials-rotation.log
exit /b 1
