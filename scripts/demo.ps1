# Starts the local try-out page: a fresh demo database, the built front end and
# the server, on this computer only.
#
# The fake broker forgets everything when the program stops, so old data would
# make reconciliation halt every batch. That is why the database named
# kusoor_demo (and only that one) is deleted and made again on every run.
param(
    [int]$Port = 8080,
    [string]$BatchInterval = "5s"
)
$ErrorActionPreference = "Stop"

function Assert-Ok([string]$What) {
    if ($LASTEXITCODE -ne 0) { throw "$What failed (exit code $LASTEXITCODE)" }
}

function Find-Tool([string]$Name, [string]$Fallback) {
    $found = Get-Command $Name -ErrorAction SilentlyContinue
    if ($found) { return $found.Source }
    if (Test-Path $Fallback) { return $Fallback }
    throw "$Name was not found"
}

$go = Find-Tool "go" "C:\Program Files\Go\bin\go.exe"
$goose = Find-Tool "goose" (Join-Path $HOME "go\bin\goose.exe")

if (Get-NetTCPConnection -LocalPort $Port -State Listen -ErrorAction SilentlyContinue) {
    throw "Port $Port is busy. Stop the other program, or run: ./scripts/demo.ps1 -Port 8095"
}

$names = "DATABASE_URL", "GOOSE_DRIVER", "GOOSE_DBSTRING", "GOOSE_MIGRATION_DIR", "ADMIN_TOKEN", "DEMO_MODE", "HTTP_ADDR", "BATCH_INTERVAL", "DB_APP_ROLE", "WEB_DIR"
$saved = @{}
foreach ($n in $names) { $saved[$n] = [Environment]::GetEnvironmentVariable($n) }

Push-Location (Split-Path $PSScriptRoot -Parent)
try {
    docker compose up -d --wait
    Assert-Ok "starting the database"
    $open = "SELECT count(*) FROM pg_stat_activity WHERE datname = 'kusoor_demo';" |
        docker compose exec -T db psql -v ON_ERROR_STOP=1 -tA -U kusoor -d postgres
    Assert-Ok "checking for a running demo"
    if ([int]("$open".Trim()) -gt 0) {
        throw "A demo is already running on the kusoor_demo database. Stop it first."
    }
    # Sent on standard input: PowerShell 5.1 loses double quotes in arguments.
    "DROP DATABASE IF EXISTS kusoor_demo WITH (FORCE);`nCREATE DATABASE kusoor_demo;" |
        docker compose exec -T db psql -v ON_ERROR_STOP=1 -q -U kusoor -d postgres
    Assert-Ok "making the demo database"

    $url = "postgres://kusoor:kusoor_dev@localhost:5432/kusoor_demo?sslmode=disable"
    $env:GOOSE_DRIVER = "postgres"
    $env:GOOSE_DBSTRING = $url
    $env:GOOSE_MIGRATION_DIR = "db/migrations"
    & $goose up
    Assert-Ok "creating the tables"

    Push-Location web
    try {
        if (-not (Test-Path node_modules)) {
            npm.cmd ci
            Assert-Ok "installing the front-end libraries"
        }
        npm.cmd run build
        Assert-Ok "building the page"
    }
    finally { Pop-Location }

    # A new admin token every run.
    $bytes = New-Object byte[] 24
    [System.Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
    $token = -join ($bytes | ForEach-Object { $_.ToString("x2") })

    $env:DATABASE_URL = $url
    $env:ADMIN_TOKEN = $token
    $env:DEMO_MODE = "1"
    $env:HTTP_ADDR = "127.0.0.1:$Port"
    $env:BATCH_INTERVAL = $BatchInterval
    $env:DB_APP_ROLE = "kusoor_app"
    $env:WEB_DIR = "web/dist"

    Write-Host ""
    Write-Host "Open:         http://127.0.0.1:$Port"
    Write-Host "Admin token:  $token"
    Write-Host "Stop with Ctrl+C."
    Write-Host ""
    & $go run ./cmd/api
}
finally {
    Pop-Location
    foreach ($n in $names) { [Environment]::SetEnvironmentVariable($n, $saved[$n]) }
}
