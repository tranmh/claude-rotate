@echo off
rem Installs claude-rotate for the current Windows user. No administrator rights needed.
rem
rem   install.bat                    build, install, start, and start at every logon
rem   install.bat \\server\share     the same, and sync with that network share
rem
rem Safe to run again; without a share it keeps the one set earlier.
rem The work is done by install.ps1. This wrapper exists because Windows does not
rem run .ps1 files on a double click and blocks unsigned scripts by default.
powershell -NoProfile -ExecutionPolicy Bypass -File "%~dp0install.ps1" %*
exit /b %errorlevel%
