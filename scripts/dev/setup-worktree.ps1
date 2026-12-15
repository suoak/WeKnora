# Run from any directory; the repository has no root Node package.
[CmdletBinding()]
param()

$ErrorActionPreference = 'Stop'
$repositoryRoot = [System.IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../..'))
$frontendRoot = Join-Path $repositoryRoot 'frontend'
if (!(Test-Path -LiteralPath (Join-Path $frontendRoot 'package-lock.json'))) {
    throw "Frontend package-lock.json is missing: $frontendRoot"
}

$npmCommand = Get-Command npm.cmd -ErrorAction SilentlyContinue
if (!$npmCommand) {
    $npmCommand = Get-Command npm -ErrorAction Stop
}
& $npmCommand.Source ci --prefix $frontendRoot --no-audit --no-fund
if ($LASTEXITCODE -ne 0) {
    throw "Frontend dependency installation failed (exit $LASTEXITCODE)."
}
Write-Output 'Frontend dependencies installed from frontend/package-lock.json.'
