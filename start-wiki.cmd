@echo off
setlocal
cd /d "%~dp0"
python -u scripts\serve_wiki.py --open
if errorlevel 1 pause
