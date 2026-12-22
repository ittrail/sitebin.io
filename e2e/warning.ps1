# Sitebin -- the warning page and the login-page hold E2E against a real
# image: what a visitor of an untrusted site gets through the real Caddy.
#
#   powershell -File e2e\warning.ps1 [-Image sitebin:dev] [-Port 8197] [-SkipBuild] [-KeepUp]
#
# Community image (core). Build it with `docker build -t sitebin:dev .`, or
# omit -SkipBuild.
#
# What it proves:
#
#   an untrusted page with a password field answers a navigation with the
#   warning page (403), which no site header and no frame can touch
#   the button sets the visitor's cookie and leads to the page; a post from
#   another site does not
#   images, styles and tools are served without it; a trusted site never has it
#   a page that is a login and little else is locked as it arrives
#   X-Robots-Tag is on untrusted generated addresses and nowhere else
param(
    [string]$Image = "sitebin:dev",
    [int]$Port = 8197,
    [switch]$SkipBuild,
    [switch]$KeepUp
)

$ErrorActionPreference = "Continue"
$repo = Split-Path -Parent $PSScriptRoot
$base = "sitebin.localtest.me"
$origin = "http://${base}:$Port"
$name = "sitebin-warning-e2e"
$vol = "sitebin-warning-e2e"
$work = Join-Path $PSScriptRoot ".work"
New-Item -ItemType Directory -Force $work | Out-Null

# Every assertion must run; the count is checked at the end.
$ExpectedAssertions = 22

$script:pass = 0; $script:fail = 0
function Assert([string]$n, $c, [string]$d = "") {
    $ok = $false
    if ($null -ne $c) {
        if ($c -is [bool]) { $ok = $c }
        elseif ($c -is [array]) { $ok = ($c.Count -gt 0) }
        else { $ok = [bool]$c }
    }
    if ($ok) { $script:pass++; Write-Host "  ok   $n" -ForegroundColor Green }
    else { $script:fail++; Write-Host "  FAIL $n  $d" -ForegroundColor Red }
}

function Req([string]$method, [string]$url, [string[]]$extra = @()) {
    $bodyFile = Join-Path $work "warn.tmp"
    $headFile = Join-Path $work "warn.head"
    Remove-Item $bodyFile, $headFile -ErrorAction SilentlyContinue
    $args = @("-s", "-X", $method, "-o", $bodyFile, "-D", $headFile, "-w", "%{http_code}", "--max-time", "30") + $extra + @($url)
    $code = & curl.exe @args
    $body = ""; if (Test-Path $bodyFile) { $body = [IO.File]::ReadAllText($bodyFile) }
    $head = ""; if (Test-Path $headFile) { $head = [IO.File]::ReadAllText($headFile) }
    return @{ code = [int]$code; body = $body; head = $head }
}

function Header($r, [string]$h) {
    foreach ($line in ($r.head -split "`r?`n")) {
        if ($line -match ("^" + [regex]::Escape($h) + ":\s*(.*)$")) { return $Matches[1].Trim() }
    }
    return ""
}

# Twice names the headers an answer carries more than once, "" for none.
function Twice($r) {
    $seen = @{}
    foreach ($line in ($r.head -split "`r?`n")) {
        if ($line -match "^([A-Za-z0-9-]+):") { $seen[$Matches[1].ToLower()] += 1 }
    }
    return (($seen.Keys | Where-Object { $seen[$_] -gt 1 } | Sort-Object) -join ",")
}

# NewSite creates a site from @{ path = content } and form fields, and returns
# the create response with .edit and .view filled in.
$script:fileSeq = 0
function NewSite([hashtable]$files, [hashtable]$fields = @{}) {
    $formArgs = @("-H", "Sec-Fetch-Site: same-origin")
    foreach ($k in $fields.Keys) { $formArgs += @("-F", "$k=$($fields[$k])") }
    foreach ($k in $files.Keys) {
        $script:fileSeq++
        $p = Join-Path $work "warn-$($script:fileSeq).bin"
        [IO.File]::WriteAllText($p, $files[$k])
        $formArgs += @("-F", "files=@${p};filename=$k")
    }
    $r = Req "POST" "$origin/api/sites" $formArgs
    if ($r.code -ne 201) { Write-Host "  create failed: $($r.code) $($r.body)" -ForegroundColor Red; return $null }
    $s = $r.body | ConvertFrom-Json
    $s | Add-Member -NotePropertyName edit -NotePropertyValue (($s.edit_url -split "/e/")[1])
    $s | Add-Member -NotePropertyName view -NotePropertyValue "http://$($s.id).${base}:$Port"
    return $s
}

if (-not $SkipBuild) {
    docker build -t $Image $repo
    if ($LASTEXITCODE -ne 0) { Write-Host "build failed" -ForegroundColor Red; exit 1 }
}

docker rm -f $name 2>$null | Out-Null
docker volume rm $vol 2>$null | Out-Null
docker run -d --name $name -p "${Port}:80" -v "${vol}:/data" `
    -e "SITEBIN_BASE_DOMAIN=${base}:$Port" -e "SITEBIN_HTTP_ONLY=true" -e "SITEBIN_VIEW_ACCESS=both" `
    -e "SITEBIN_RATE_AUTH_PER_5MIN=200" -e "SITEBIN_RATE_CREATE_PER_HOUR=200" $Image | Out-Null
$up = $false
for ($i = 0; $i -lt 40; $i++) {
    Start-Sleep -Milliseconds 700
    if ((Req "GET" "$origin/").code -eq 200) { $up = $true; break }
}
Assert "container up" $up
if (-not $up) { docker logs $name; docker rm -f $name | Out-Null; exit 1 }

$asks = "<h1>Members</h1><input type=""password"">"
$login = "<form><input type=""text""><input type=""password""><button>Go</button></form>"
$html = @("-H", "Accept: text/html", "-H", "Sec-Fetch-Dest: document")

# Upload puts one file into a site through the API.
function Upload($site, [string]$path, [string]$content) {
    $script:fileSeq++
    $p = Join-Path $work "warn-$($script:fileSeq).bin"
    [IO.File]::WriteAllText($p, $content)
    return Req "POST" "$origin/api/sites/$($site.edit)/files" @("-H", "X-Edit-Password: $($site.edit_password)", "-F", "files=@${p};filename=$path")
}

# Community sites are trusted; U and L are made untrusted, as a free
# account's sites are, before the page arrives.
$T = NewSite @{ "index.html" = $asks }
$U = NewSite @{ "a.css" = "body{}" }
$L = NewSite @{ "a.css" = "body{}" }
foreach ($s in @($U, $L)) { docker exec $name rm -f "/data/sites/$($s.id)/files/.sitebin-trusted" | Out-Null }
$up1 = Upload $U "index.html" $asks
$up2 = Upload $L "index.html" $login

Write-Host "== the warning page" -ForegroundColor Cyan
Assert "a page with a password field is accepted" ($up1.code -eq 200) "got $($up1.code): $($up1.body)"
$r = Req "GET" "$($U.view)/?next=1" $html
Assert "opening it shows the warning instead" ($r.code -eq 403 -and $r.body -match "asks for a password" -and $r.body -notmatch "Members") "got $($r.code): $($r.body.Substring(0, [Math]::Min(200, $r.body.Length)))"
Assert "the warning may post its form" ((Header $r "Content-Security-Policy") -notmatch "form-action") "got '$(Header $r 'Content-Security-Policy')'"
Assert "no other page may frame it" ((Header $r "X-Frame-Options") -eq "DENY") "got '$(Header $r 'X-Frame-Options')'"
Assert "it is never cached" ((Header $r "Cache-Control") -eq "no-store") "got '$(Header $r 'Cache-Control')'"
Assert "it carries each header once" ((Twice $r) -eq "") "twice: $(Twice $r)"
Assert "a style is served" ((Req "GET" "$($U.view)/a.css" @("-H", "Sec-Fetch-Dest: style")).code -eq 200)
Assert "a tool gets the file" ((Req "GET" "$($U.view)/").code -eq 200)

Write-Host "== going on" -ForegroundColor Cyan
$go = Req "POST" "$($U.view)/_sitebin/continue" @("-H", "Sec-Fetch-Site: cross-site", "--data", "redirect=/")
Assert "another site cannot answer for the visitor" ($go.code -eq 403 -and (Header $go "Set-Cookie") -eq "") "got $($go.code) '$(Header $go 'Set-Cookie')'"
$go = Req "POST" "$($U.view)/_sitebin/continue" @("-H", "Sec-Fetch-Site: same-origin", "--data", "redirect=/?next=1")
$cookie = ((Header $go "Set-Cookie") -split ";")[0]
Assert "the button leads to the page" ($go.code -eq 303 -and (Header $go "Location") -eq "/?next=1" -and $cookie -ne "") "got $($go.code) '$(Header $go 'Location')' '$cookie'"
$r = Req "GET" "$($U.view)/?next=1" ($html + @("-H", "Cookie: $cookie"))
Assert "then the page is served" ($r.code -eq 200 -and $r.body -match "Members") "got $($r.code)"
Assert "with the untrusted policy" ((Header $r "Content-Security-Policy") -match "form-action 'none'") "got '$(Header $r 'Content-Security-Policy')'"
$r = Req "GET" "$origin/v/$($U.id)/" $html
Assert "a path view warns too" ($r.code -eq 403 -and $r.body -match "asks for a password") "got $($r.code)"

Write-Host "== a trusted site" -ForegroundColor Cyan
$r = Req "GET" "$($T.view)/" $html
Assert "its page is served at once" ($r.code -eq 200 -and $r.body -match "Members") "got $($r.code)"

Write-Host "== a page that is only a login" -ForegroundColor Cyan
Assert "is refused as held for review" ($up2.code -eq 403 -and $up2.body -match "held for review") "got $($up2.code): $($up2.body)"
Assert "and not served" ((Req "GET" "$($L.view)/" $html).code -eq 410)

Write-Host "== search engines" -ForegroundColor Cyan
$plain = NewSite @{ "index.html" = "<h1>plain</h1>" }
docker exec $name rm -f "/data/sites/$($plain.id)/files/.sitebin-trusted" | Out-Null
$robots = "noindex, nofollow"
Assert "an untrusted page is kept out" ((Header (Req "GET" "$($plain.view)/") "X-Robots-Tag") -eq $robots)
Assert "so is its path view" ((Header (Req "GET" "$origin/v/$($plain.id)/") "X-Robots-Tag") -eq $robots)
Assert "and its 404 page" ((Header (Req "GET" "$($plain.view)/missing") "X-Robots-Tag") -eq $robots)
Assert "a trusted page is not" ((Header (Req "GET" "$($T.view)/") "X-Robots-Tag") -eq "")
Assert "nor is Sitebin's own" ((Header (Req "GET" "$origin/") "X-Robots-Tag") -eq "")

# ---------- cleanup ----------

if (-not $KeepUp) {
    docker rm -f $name 2>$null | Out-Null
    docker volume rm $vol 2>$null | Out-Null
}

Write-Host ""
$total = $script:pass + $script:fail
if ($total -ne $ExpectedAssertions) {
    Write-Host ("  FAIL assertion count: ran {0}, expected {1} - an assertion was skipped or threw" -f $total, $ExpectedAssertions) -ForegroundColor Red
    $script:fail++
}
Write-Host ("== warning page E2E: {0} passed, {1} failed" -f $script:pass, $script:fail) -ForegroundColor $(if ($script:fail -eq 0) { "Green" } else { "Red" })
exit $(if ($script:fail -eq 0) { 0 } else { 1 })
