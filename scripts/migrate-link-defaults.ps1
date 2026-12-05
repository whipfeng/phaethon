<#
.SYNOPSIS
  Write the legacy effective p2p/udp values back as explicit fields on every
  local proxy, node by node, through the existing admin API.

.DESCRIPTION
  Before this release, an omitted p2p/udp flag meant "on" for compatible proxy
  types. The new build treats an omitted flag as "off", so existing data would
  silently flip off. Run this against the OLD build first, then upgrade.

  The script reads what the old build reports as effective (GET /api/proxies)
  and PATCHes the same value back explicitly (/api/proxies/<name>/options).
  It never invents values, only makes the current behavior explicit.

  Only p2p-compatible types get an explicit p2p; only udp-compatible types get
  an explicit udp. Other fields are untouched.

.EXAMPLE
  ./scripts/migrate-link-defaults.ps1 -Nodes ylaio,mb,qg -Token phk_xxx

.EXAMPLE
  ./scripts/migrate-link-defaults.ps1 -Nodes ylaio -Token phk_xxx -AdminPort 39998 -DryRun
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string[]]$Nodes,

    [Parameter(Mandatory = $true)]
    [string]$Token,

    [int]$AdminPort = 39999,

    # Print what would be patched without writing anything.
    [switch]$DryRun
)

$ErrorActionPreference = 'Stop'

# The admin listener uses a self-signed certificate; this one-off script talks
# to known mesh nodes only.
$isPS7 = $PSVersionTable.PSVersion.Major -ge 6
if (-not $isPS7) {
    [System.Net.ServicePointManager]::ServerCertificateValidationCallback = { $true }
    try {
        [System.Net.ServicePointManager]::SecurityProtocol =
            [System.Net.SecurityProtocolType]::Tls12
    } catch {
        # Older hosts may not expose Tls12 by name; TLS 1.0 fallback is fine for
        # a short-lived local admin call.
    }
}

# Invoke-Admin wraps Invoke-RestMethod so PS 5.1 (cert callback) and PS 7
# (-SkipCertificateCheck) take their respective paths.
function Invoke-Admin {
    param(
        [string]$Uri,
        [string]$Method,
        [hashtable]$Headers,
        [string]$Body,
        [int]$TimeoutSec = 20
    )
    $params = @{
        Uri        = $Uri
        Method     = $Method
        Headers    = $Headers
        TimeoutSec = $TimeoutSec
    }
    if ($Body) {
        $params.ContentType = 'application/json'
        $params.Body = $Body
    }
    if ($isPS7) { $params.SkipCertificateCheck = $true }
    Invoke-RestMethod @params
}

$p2pTypes = @('socks5', 'trojan', 'h_tunnel')
$udpTypes = @('socks5', 'trojan', 'h_tunnel', 'hysteria2', 'vless')

function Get-AdminBase([string]$node) {
    if ($node -match '^https?://') {
        return $node.TrimEnd('/')
    }
    return ("https://{0}.phn:{1}" -f $node, $AdminPort)
}

$headers = @{ 'X-Admin-Token' = $Token }

$failures = 0
$patched = 0

foreach ($node in $Nodes) {
    $base = Get-AdminBase $node
    Write-Host ("== {0} ({1})" -f $node, $base)

    try {
        $proxies = Invoke-Admin -Uri ("{0}/api/proxies" -f $base) -Headers $headers -Method Get
    } catch {
        Write-Warning ("{0}: list failed: {1}" -f $node, $_.Exception.Message)
        $failures++
        continue
    }

    if (-not $proxies) {
        Write-Host "  (no proxies)"
        continue
    }

    foreach ($p in $proxies) {
        if ($null -eq $p -or -not $p.name) { continue }
        $type = ([string]$p.type).ToLowerInvariant()
        $body = @{}
        if ($p2pTypes -contains $type) {
            $body['p2p'] = [bool]$p.p2p
        }
        if ($udpTypes -contains $type) {
            $body['udp'] = [bool]$p.udp
        }
        if ($body.Count -eq 0) {
            Write-Host ("  {0}: type {1} has no link switches, skipped" -f $p.name, $p.type)
            continue
        }

        $json = $body | ConvertTo-Json -Compress
        if ($DryRun) {
            Write-Host ("  {0}: would PATCH {1}" -f $p.name, $json)
            continue
        }
        try {
            $null = Invoke-Admin -Uri ("{0}/api/proxies/{1}/options" -f $base, [uri]::EscapeDataString($p.name)) `
                -Headers $headers -Method Patch -Body $json
            Write-Host ("  {0}: {1}" -f $p.name, $json)
            $patched++
        } catch {
            Write-Warning ("{0}/{1}: patch failed: {2}" -f $node, $p.name, $_.Exception.Message)
            $failures++
        }
    }
}

if ($DryRun) {
    Write-Host "dry run: no changes written"
} else {
    Write-Host ("done: {0} proxy record(s) written, {1} failure(s)" -f $patched, $failures)
}
if ($failures -gt 0) { exit 1 }
