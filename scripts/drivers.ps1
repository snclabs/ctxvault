<#
.SYNOPSIS
  Shows and changes the database driver versions compiled into ctxvault (Windows).

.EXAMPLE
  .\scripts\drivers.ps1 list
  .\scripts\drivers.ps1 versions postgres
  .\scripts\drivers.ps1 set postgres v5.12.0 redis v9.17.0
#>
param([Parameter(Position = 0)][string]$Command = "list", [Parameter(ValueFromRemainingArguments = $true)][string[]]$Rest)
$ErrorActionPreference = "Stop"
Set-Location (Join-Path $PSScriptRoot "..")
$modules = [ordered]@{
    postgres  = "github.com/jackc/pgx/v5"
    mysql     = "github.com/go-sql-driver/mysql"
    oracle    = "github.com/sijms/go-ora/v2"
    sqlserver = "github.com/microsoft/go-mssqldb"
    sqlite    = "modernc.org/sqlite"
    redis     = "github.com/redis/go-redis/v9"
    mongodb   = "go.mongodb.org/mongo-driver/v2"
    cassandra = "github.com/gocql/gocql"
}
$aliases = @{ mariadb = "mysql"; tidb = "mysql"; postgresql = "postgres"; mssql = "sqlserver"; valkey = "redis"; mongo = "mongodb"; scylladb = "cassandra" }
function Resolve-Module([string]$kind) {
    if ($aliases.ContainsKey($kind)) { $kind = $aliases[$kind] }
    if (-not $modules.Contains($kind)) { throw "unknown or built-in kind '$kind' (dynamodb and elasticsearch use the built-in client)" }
    return $modules[$kind]
}
switch ($Command) {
    "list" {
        foreach ($k in $modules.Keys) { "{0,-12} {1,-34} {2}" -f $k, $modules[$k], (go list -m -f "{{.Version}}" $modules[$k]) }
    }
    "versions" { go list -m -versions (Resolve-Module $Rest[0]) }
    "set" {
        if ($Rest.Count -lt 2 -or $Rest.Count % 2 -ne 0) { throw "usage: drivers.ps1 set KIND VERSION [KIND VERSION ...]" }
        for ($i = 0; $i -lt $Rest.Count; $i += 2) {
            $v = $Rest[$i + 1]; if (-not $v.StartsWith("v")) { $v = "v$v" }
            go get "$(Resolve-Module $Rest[$i])@$v"; if ($LASTEXITCODE -ne 0) { exit 1 }
        }
        go mod tidy; go build ./...; if ($LASTEXITCODE -eq 0) { "ok: rebuild and check with: ctxvault drivers" }
    }
    default { throw "usage: drivers.ps1 list | versions KIND | set KIND VERSION ..." }
}
