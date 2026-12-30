// Package version 保存社区服务的版本号，构建时可用 -ldflags -X 覆盖。
package version

// Version 会被 makefile / 构建脚本注入（如 v0.4.0）。
var Version = "dev"
