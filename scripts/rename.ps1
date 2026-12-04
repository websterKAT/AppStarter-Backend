<#
.SYNOPSIS
    Turns this AppStarter copy into your own app.

.DESCRIPTION
    Replaces the boilerplate's three placeholder tokens across every git-tracked text file:

        com.example.appstarter  ->  -PackageId   (Android package / Play package name)
        AppStarter              ->  -Name        (display name, in docs and comments)
        appstarter              ->  -Slug        (Go module, resource names, table name)

    The package id is replaced first, so it is never half-rewritten by the slug.

    Run it once, from the repo root, on a clean working tree, then review `git diff` and
    commit. Works in Windows PowerShell 5.1 and PowerShell 7.

.EXAMPLE
    .\scripts\rename.ps1 -Name "Budgetly" -PackageId "com.acme.budgetly"
#>
param(
    [Parameter(Mandatory = $true)]
    [string]$Name,

    [string]$Slug,

    [string]$PackageId
)

$ErrorActionPreference = "Stop"

if (-not $Slug) {
    $Slug = ($Name.ToLowerInvariant() -replace '[^a-z0-9]', '')
}
if ($Slug -notmatch '^[a-z][a-z0-9]*$') {
    throw "Slug '$Slug' must start with a letter and contain only lowercase letters and digits. Pass -Slug explicitly."
}
if (-not $PackageId) {
    $PackageId = "com.example.$Slug"
}
if ($PackageId -notmatch '^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$') {
    throw "PackageId '$PackageId' is not a valid Android package name (e.g. com.acme.myapp)."
}
# Same rule as the mobile repo's rename.ps1, which must be given the same -Name.
if ($Name -notmatch '^[A-Za-z][A-Za-z0-9]*$') {
    throw "Name '$Name' should be letters and digits, starting with a letter (the same -Name as the mobile repo)."
}

# A new value containing a later token would be rewritten a second time.
foreach ($value in @($PackageId, $Name, $Slug)) {
    if ($value -cmatch 'appstarter|AppStarter') {
        throw "'$value' still contains an AppStarter token; pick a different name."
    }
}

$root = git rev-parse --show-toplevel 2>$null
if ($LASTEXITCODE -ne 0) { throw "Run this inside the git repository." }
Set-Location $root

# A clean tree means `git diff` afterwards shows exactly what the rename did, and
# `git checkout .` undoes it.
$dirty = git status --porcelain
if ($dirty) {
    throw "The working tree has uncommitted changes. Commit or stash them first, so the rename can be reviewed and undone on its own."
}

# Ordered: the most specific token first. Case-sensitive keys: a PowerShell hash literal
# treats AppStarter and appstarter as the same key and refuses to parse.
$replacements = New-Object System.Collections.Specialized.OrderedDictionary ([StringComparer]::Ordinal)
$replacements.Add('com.example.appstarter', $PackageId)
$replacements.Add('AppStarter', $Name)
$replacements.Add('appstarter', $Slug)

$utf8NoBom = New-Object System.Text.UTF8Encoding($false)
$binaryExtensions = @('.png', '.jpg', '.jpeg', '.gif', '.webp', '.ico', '.jar', '.zip', '.keystore', '.jks', '.ttf', '.otf')
$changed = @()

foreach ($relative in (git ls-files)) {
    # This script names the tokens it looks for; rewriting it would break a second run.
    if ($relative -eq 'scripts/rename.ps1') { continue }

    $extension = [System.IO.Path]::GetExtension($relative).ToLowerInvariant()
    if ($binaryExtensions -contains $extension) { continue }

    $path = Join-Path $root $relative
    if (-not (Test-Path -LiteralPath $path -PathType Leaf)) { continue }

    $original = [System.IO.File]::ReadAllText($path)
    $text = $original
    foreach ($token in $replacements.Keys) {
        # Case-sensitive on purpose: AppStarter and appstarter map to different values.
        $text = $text.Replace($token, $replacements[$token])
    }

    if ($text -cne $original) {
        [System.IO.File]::WriteAllText($path, $text, $utf8NoBom)
        $changed += $relative
    }
}

Write-Host ""
Write-Host "Renamed AppStarter -> $Name, appstarter -> $Slug, com.example.appstarter -> $PackageId"
Write-Host "Changed $($changed.Count) files:"
$changed | ForEach-Object { Write-Host "  $_" }

Write-Host ""
Write-Host "Next steps:"
Write-Host "  1. Review:  git diff"
Write-Host "  2. Check:   cd lambdas/api; go mod tidy; go test ./..."
Write-Host "  3. Commit:  git commit -am `"Rename to $Name`""
Write-Host "  4. Follow 'Quick start' in README.md from step 2 (Terraform)."
