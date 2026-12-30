param(
  [Parameter(Mandatory)][string]$ClientDir,
  [string]$OutFile = (Join-Path $PSScriptRoot '..\铁锈工坊-本地便携版.exe')
)

$ErrorActionPreference = 'Stop'
$ClientDir = (Resolve-Path -LiteralPath $ClientDir).Path
Set-Location -LiteralPath $ClientDir

if (-not (Test-Path 'dist.prod.bak')) { Copy-Item -Recurse -LiteralPath 'dist' -Destination 'dist.prod.bak' }
if (-not (Test-Path 'dist-electron.prod.bak')) { Copy-Item -Recurse -LiteralPath 'dist-electron' -Destination 'dist-electron.prod.bak' }

$env:VITE_COMMUNITY_ENDPOINT = 'http://localhost:3000'
$env:NODE_OPTIONS = '--max-old-space-size=4096'

Write-Output '1/4 构建渲染层（本地端点）...'
npm run build:renderer
if ($LASTEXITCODE -ne 0) { throw '渲染层构建失败' }

Write-Output '2/4 构建 Electron 主进程...'
npm run build:electron
if ($LASTEXITCODE -ne 0) { throw 'Electron 主进程构建失败' }

Write-Output '3/4 将主进程默认社区地址改为 http://localhost:3000 ...'
$originFile = Join-Path $ClientDir 'dist-electron\electron\communityOrigin.js'
$js = Get-Content -LiteralPath $originFile -Raw -Encoding UTF8
$patched = [regex]::Replace($js, 'return exports\.PRODUCTION_COMMUNITY_ORIGIN;\s*\}', "return exports.LOCAL_COMMUNITY_ORIGIN;`n}")
$patched = [regex]::Replace($patched, 'if \(url\.origin === exports\.LOCAL_COMMUNITY_ORIGIN && process\.env\.OHMYTX_COMMUNITY_ORIGIN\?\.trim\(\) !== exports\.LOCAL_COMMUNITY_ORIGIN && !process\.env\.VITE_DEV_SERVER_URL\)', 'if (false)')
if ($patched -eq $js) { throw '主进程端点补丁未生效' }
[System.IO.File]::WriteAllText($originFile, $patched, [System.Text.UTF8Encoding]::new($false))

Write-Output '4/4 打包便携版 exe ...'
$pkgForElectron = Get-Content -LiteralPath (Join-Path $ClientDir 'package.json') -Raw | ConvertFrom-Json
$electronVersion = ($pkgForElectron.devDependencies.electron -replace '[^\d.]', '')
$electronZip = Get-ChildItem (Join-Path $env:LOCALAPPDATA 'electron\Cache') -Recurse -Filter "electron-v$electronVersion-win32-x64.zip" -ErrorAction SilentlyContinue | Select-Object -First 1 -ExpandProperty FullName
$builderArgs = @('--win', 'portable', '--publish', 'never')
if ($electronZip) {
  Write-Output "使用本地 Electron 缓存: $electronZip"
  $builderArgs += "-c.electronDist=$electronZip"
}
& (Join-Path $ClientDir 'node_modules\.bin\electron-builder.cmd') @builderArgs
if ($LASTEXITCODE -ne 0) { throw 'electron-builder 打包失败' }

$pkg = Get-Content -LiteralPath (Join-Path $ClientDir 'package.json') -Raw | ConvertFrom-Json
$artifact = Join-Path $ClientDir "release\rust-assistant-desktop-$($pkg.version)-portable.exe"
if (-not (Test-Path $artifact)) { throw "未找到便携版产物: $artifact" }
Copy-Item -LiteralPath $artifact -Destination $OutFile -Force
Write-Output "便携版客户端已生成: $OutFile ($((Get-Item $OutFile).Length) bytes)"
