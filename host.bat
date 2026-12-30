@echo off
chcp 65001 >nul
cd /d "%~dp0"
if not exist "dist\qingbackend.exe" (
  echo 未找到 dist\qingbackend.exe，请先构建。
  pause
  exit /b 1
)
echo 正在启动轻后端主机模式...
echo 管理页面: http://localhost:3000/admin
echo 按 Ctrl+C 停止服务。
set GIN_MODE=release
dist\qingbackend.exe -mode host -listen 0.0.0.0:3000 -data "%~dp0data"
pause
