@echo off
chcp 65001 >nul
cd /d "%~dp0"
if not exist "dist\qingbackend.exe" (
  echo 未找到 dist\qingbackend.exe，请先构建。
  pause
  exit /b 1
)
if "%~1"=="" (
  echo 用法: agent.bat http://^<主机IP^>:3000
  pause
  exit /b 1
)
echo 正在启动本机代理: localhost:3000 -^> %~1
echo 请保持此窗口运行。
dist\qingbackend.exe -mode agent -listen 127.0.0.1:3000 -host "%~1"
pause
