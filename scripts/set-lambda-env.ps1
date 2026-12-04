# Sets the API Lambda's environment variables. Run from the repo root:
#
#     .\scripts\set-lambda-env.ps1
#
# --environment replaces the entire variable map rather than merging into it, so every
# variable the function needs is listed here, every time. Anything left out is deleted.
#
# terraform/main.tf ignores the function's environment for exactly this reason: an apply
# would otherwise put back a map holding only TABLE_NAME and take token verification
# down. If you ever remove that ignore_changes, re-run this script after every apply.

$ErrorActionPreference = "Stop"

# ---------------------------------------------------------------------------
# Settings. Keep these in step with the Terraform outputs and the Android app.
# ---------------------------------------------------------------------------
$functionName = "appstarter-api"             # terraform output function_name
$tableName    = "appstarter_data"            # terraform output table_name
$packageName  = "com.example.appstarter"     # applicationId in the Android app
$keyGlob      = "*firebase-adminsdk*.json"   # Firebase service account key, in the repo root (gitignored)
$playKeyPath  = "play-service-account.json"  # optional, see below (gitignored)
$secretPath   = "play-rtdn-secret.txt"       # Play webhook secret (gitignored)
$envFile      = Join-Path ([System.IO.Path]::GetTempPath()) "lambda-env.json"  # $env:TEMP is Windows-only

# ---------------------------------------------------------------------------

$keyFiles = @(Get-ChildItem -Path . -Filter $keyGlob -File)
if ($keyFiles.Count -eq 0) {
    throw "No Firebase service account key matching $keyGlob in $(Get-Location). Download one from Firebase console > Project settings > Service accounts."
}
if ($keyFiles.Count -gt 1) {
    throw "More than one file matches ${keyGlob}: $($keyFiles.Name -join ', '). Keep only the current key."
}

# Re-serialised compact to save space against Lambda's 4 KB total environment limit.
$key = Get-Content $keyFiles[0].FullName -Raw | ConvertFrom-Json | ConvertTo-Json -Compress -Depth 10

# The shared secret Pub/Sub appends to the webhook URL as ?token=, which is the only thing
# standing between the Play webhook and the open internet. Kept out of the repo: put it
# in play-rtdn-secret.txt, or set APP_PLAY_RTDN_SECRET for a CI run.
$rtdnSecret = $env:APP_PLAY_RTDN_SECRET
if (-not $rtdnSecret -and (Test-Path $secretPath)) {
    $rtdnSecret = (Get-Content $secretPath -Raw).Trim()
}
if (-not $rtdnSecret) {
    throw "No RTDN secret. Create $secretPath or set APP_PLAY_RTDN_SECRET. Generate one with: [Convert]::ToBase64String((1..32 | ForEach-Object { Get-Random -Max 256 })).Replace('+','-').Replace('/','_').TrimEnd('=')"
}

$variables = @{
    TABLE_NAME                    = $tableName
    FIREBASE_SERVICE_ACCOUNT_JSON = $key
    PLAY_PACKAGE_NAME             = $packageName
    PLAY_RTDN_SECRET              = $rtdnSecret
    # Add your own variables here. Every existing key must stay listed.
}

# A second service account key almost certainly will not fit beside the Firebase one —
# see initPlayClient in lambdas/api/subscription.go. Without this variable the Play API
# is called with the Firebase credential, which works once that service account has been
# invited into Play Console under Users and permissions.
if (Test-Path $playKeyPath) {
    $variables.PLAY_SERVICE_ACCOUNT_JSON =
        Get-Content $playKeyPath -Raw | ConvertFrom-Json | ConvertTo-Json -Compress -Depth 10
    Write-Host "Using a separate Play service account from $playKeyPath"
}

# Lambda counts the whole map — every key and every value — against the 4 KB limit, so
# the check has to as well.
$sizeBytes = 0
foreach ($entry in $variables.GetEnumerator()) {
    $sizeBytes += [System.Text.Encoding]::UTF8.GetByteCount($entry.Key)
    $sizeBytes += [System.Text.Encoding]::UTF8.GetByteCount($entry.Value)
}

Write-Host "Environment payload: $sizeBytes bytes (limit 4096)"
if ($sizeBytes -gt 4096) {
    throw "Environment variables exceed Lambda's 4 KB limit by $($sizeBytes - 4096) bytes. Move a service account key into Secrets Manager or SSM rather than trimming values."
}

$payload = @{ Variables = $variables } | ConvertTo-Json -Depth 10

# The payload holds the private key, so it goes to the user's temp folder, never the repo,
# and is deleted in the finally block. WriteAllText emits UTF-8 without a BOM; Set-Content
# -Encoding utf8 on Windows PowerShell 5.1 adds one, which makes the AWS CLI reject the
# file as invalid JSON.
[System.IO.File]::WriteAllText($envFile, $payload)

try {
    aws lambda update-function-configuration `
        --function-name $functionName `
        --environment "file://$envFile" `
        --no-cli-pager `
        --query "LastModified"
    if ($LASTEXITCODE -ne 0) { throw "aws lambda update-function-configuration failed." }

    aws lambda wait function-updated-v2 --function-name $functionName
    Write-Host "Configuration updated. Variables set:"
    # Names only. Never print the values: one of them is a private key.
    aws lambda get-function-configuration --function-name $functionName `
        --query "Environment.Variables.keys(@)" --output text
}
finally {
    Remove-Item $envFile -ErrorAction SilentlyContinue
}
