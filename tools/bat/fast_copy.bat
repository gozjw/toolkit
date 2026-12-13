@echo off
setlocal enabledelayedexpansion

:: fast_copy.bat multi‑thread file copy wrapper for robocopy
:: Usage: fast_copy.bat "source_dir" "dest_dir" [threads]
:: Examples:
::   fast_copy.bat "D:\a\mm" "D:\a\mm1"
::   fast_copy.bat "D:\a\mm" "E:\backup\mm" 6

if "%~2"=="" (
    echo Usage:
    echo   fast_copy.bat "source_dir" "dest_dir" [threads]
    echo Examples:
    echo   fast_copy.bat "D:\a\mm" "D:\a\mm1"      # default 4 threads
    echo   fast_copy.bat "D:\a\mm" "E:\backup\mm" 6 # set 6 threads
    pause
    exit /b 1
)

set "SRC=%~1"
set "DST=%~2"
set "THREADS=%~3"
if "!THREADS!"=="" set "THREADS=4"

echo Source: !SRC!
echo Dest:   !DST!
echo Threads: !THREADS!
echo.

::  /XF "desktop.ini" "Thumbs.db" "*~$*" "*.tmp" "*.log" "*.lnk" ^
robocopy "!SRC!" "!DST!" ^
/MT:!THREADS! ^
/E ^
/R:2 ^
/W:3 ^
/XD "$RECYCLE.BIN" "System Volume Information" "$Recycle.Bin" "$Extend" ^
/A-:SH ^
/NP

set RC=%errorlevel%
:: robocopy exit code: 0‑7 = success, >=8 = real error
if !RC! geq 8 (
    echo.
    echo robocopy fatal error, exitcode: !RC!
    exit /b !RC!
)

echo.
echo Copy done, robocopy exitcode: !RC! (0-7 is normal status)
endlocal
