# Sitebin -- A/B tests between two sites of one owner, E2E against the real
# image: everything below is asked of the real Caddy.
#
#   powershell -File e2e\abtest.ps1 [-Image sitebin:dev] [-EnterpriseImage sitebin:dev-ee] [-Port 8116] [-KeepUp]
#
# A visitor's version follows from the test and their network address, so this
# script needs many visitors. It is the instance's proxy (SITEBIN_PROXY_FROM)
# and names each visitor in the PROXY header of the connection (curl
# --haproxy-clientip, curl 8.2 or later). It works out for itself which version
# each address must get (Bucket) and compares.
#
# What it proves:
#   1. before a test the site is served as ever, and a start is refused without
#      the other site's edit password and without statistics
#   2. a test at 20 %: a hundred addresses each get the version worked out for
#      them, IPv6 addresses by their /64; one visitor keeps one version for the
#      page, the stylesheet and the image over 60 requests; no header, cookie or
#      query a client sends changes it; Cache-Control, entity tags, canonical,
#      robots.txt, not-found pages and files only one site has; the opt-out and
#      the path view get the site itself; who is counted; a pause; the end with A
#   3. a test at 50 %: exact counts from 220 visitors, the result worked out
#      again here, and the take-over of version B
#   4. a take-over that breaks off half way: the test keeps in mind that it is
#      ending, also over a restart, everybody gets version B whole from its own
#      site and nobody is counted, version A cannot be kept, and ending it again
#      finishes it
#   5. a version B behind a view password is only taken over by a request that
#      says its files may be public
#   6. sites without a test (a plain one, a single-page app and one that is not
#      trusted) answer the same before, during and after all of this
#   7. with -EnterpriseImage: a signed-in owner's test on a custom domain and on
#      a domain with a path
param(
    [string]$Image = "sitebin:dev",
    [string]$EnterpriseImage = "",
    [int]$Port = 8116,
    [switch]$KeepUp
)

$ErrorActionPreference = "Continue"
$base = "sitebin.localtest.me"
$origin = "http://${base}:$Port"
$name = "sitebin-abtest-e2e"
$vol = "sitebin-abtest-e2e-data"
$work = Join-Path $PSScriptRoot ".work\abtest"
$browser = @(
    "User-Agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36",
    "Accept: text/html", "Sec-Fetch-Dest: document", "Sec-Fetch-Mode: navigate", "Sec-Fetch-Site: none")

# Every assertion must run; the total is checked at the end. Update it when
# you add or remove one.
$ExpectedAssertions = 84
if ($EnterpriseImage -ne "") { $ExpectedAssertions += 19 }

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

# ---------- requests ----------

function Quote([string]$s) { return '"' + $s.Replace('\', '\\').Replace('"', '\"') + '"' }

# Ask describes one request: from is the visitor's IPv4 address ("" for none).
function Ask([string]$url, [string]$from = "", [string[]]$headers = @()) {
    return @{ url = $url; from = $from; headers = $headers }
}

# FetchAll sends the requests one after the other and returns the answers in
# the same order. They go through one curl process and its config file: that is
# fast, and it keeps the quotes that Windows PowerShell drops from an argument.
# Each closes its connection, because curl names the visitor once per
# connection. No name is looked up and no redirect followed.
function FetchAll($requests) {
    $dir = Join-Path $work "requests"
    Remove-Item $dir -Recurse -Force -ErrorAction SilentlyContinue
    New-Item -ItemType Directory -Force $dir | Out-Null
    $at = $dir.Replace('\', '/')
    $config = New-Object System.Collections.Generic.List[string]
    $n = 0
    foreach ($q in $requests) {
        if ($n -gt 0) { $config.Add("next") }
        $config.Add("silent")
        $config.Add("globoff")
        $config.Add("max-time = 90")
        $config.Add("connect-to = `"::127.0.0.1:$Port`"")
        $config.Add("url = " + (Quote $q.url))
        $config.Add("output = " + (Quote "$at/body$n"))
        $config.Add("dump-header = " + (Quote "$at/head$n"))
        $config.Add('write-out = "%{http_code}\n"')
        $config.Add('header = "Connection: close"')
        foreach ($h in $q.headers) { $config.Add("header = " + (Quote $h)) }
        if ($q.from) {
            $config.Add("haproxy-protocol")
            $config.Add("haproxy-clientip = " + (Quote $q.from))
        }
        if ($q.method) { $config.Add("request = " + (Quote $q.method)) }
        if ($null -ne $q.data) {
            [IO.File]::WriteAllText("$dir\data$n", $q.data)
            $config.Add("data-binary = " + (Quote "@$at/data$n"))
        }
        foreach ($f in $q.form) { if ($f) { $config.Add("form = " + (Quote $f)) } }
        foreach ($f in $q.fields) { if ($f) { $config.Add("data-urlencode = " + (Quote $f)) } }
        if ($q.cookies) { $config.Add("cookie = " + (Quote $q.cookies)) }
        if ($q.saveCookies) { $config.Add("cookie-jar = " + (Quote $q.saveCookies)) }
        $n++
    }
    [IO.File]::WriteAllLines("$dir\config", $config.ToArray())
    $codes = @(& curl.exe -K "$dir\config")
    $out = @()
    for ($i = 0; $i -lt $n; $i++) {
        $r = @{ code = 0; body = ""; head = "" }
        if ($i -lt $codes.Count) { $r.code = [int]$codes[$i] }
        if (Test-Path "$dir\body$i") { $r.body = [IO.File]::ReadAllText("$dir\body$i") }
        if (Test-Path "$dir\head$i") { $r.head = [IO.File]::ReadAllText("$dir\head$i") }
        $out += $r
    }
    return , $out
}

function Fetch($request) { return (FetchAll @($request))[0] }

# FetchIPv6 is a request of an IPv6 visitor. Over an IPv4 connection curl can
# only name an IPv4 one, so this one is written by hand.
function FetchIPv6([string]$from, [string]$hostName, [string]$path) {
    $c = New-Object System.Net.Sockets.TcpClient
    try {
        $c.Connect("127.0.0.1", $Port)
        $s = $c.GetStream()
        $s.ReadTimeout = 30000
        $ask = [Text.Encoding]::ASCII.GetBytes("PROXY TCP6 $from 2001:db8::1 40000 80`r`nGET $path HTTP/1.1`r`nHost: $hostName`r`nConnection: close`r`n`r`n")
        $s.Write($ask, 0, $ask.Length)
        $all = (New-Object System.IO.StreamReader($s)).ReadToEnd()
        $head, $body = $all -split "`r`n`r`n", 2
        return @{ code = [int]($head -split " ")[1]; body = "$body"; head = $head }
    } catch {
        return @{ code = 0; body = "$_"; head = "" }
    } finally { $c.Close() }
}

function Header($r, [string]$h) {
    foreach ($line in ($r.head -split "`r?`n")) {
        if ($line -match ("^" + [regex]::Escape($h) + ":\s*(.*)$")) { return $Matches[1].Trim() }
    }
    return ""
}

function Json($r) { try { return ($r.body | ConvertFrom-Json) } catch { return $null } }

# ---------- the instance and its sites ----------

function PortFree([int]$p) {
    $l = New-Object System.Net.Sockets.TcpListener([System.Net.IPAddress]::Any, $p)
    try { $l.Start(); $l.Stop(); return $true } catch { return $false }
}

function RemoveContainer { docker rm -f $name 2>$null | Out-Null }
function Cleanup { RemoveContainer; docker volume rm $vol 2>$null | Out-Null }

# StartInstance runs the image on the volume, which may hold data already. The
# published port's peer is one of Docker's own private addresses, which differs
# from engine to engine, so all of them may name the visitor. No sweep runs
# meanwhile: it would trust the site again that this script takes the trust of.
function StartInstance([string]$img, [string[]]$more = @()) {
    $a = @("run", "-d", "--name", $name, "-p", "127.0.0.1:${Port}:80", "-v", "${vol}:/data",
        "-e", "SITEBIN_BASE_DOMAIN=${base}:$Port", "-e", "SITEBIN_HTTP_ONLY=true",
        "-e", "SITEBIN_PROXY_FROM=10.0.0.0/8,172.16.0.0/12,192.168.0.0/16",
        "-e", "SITEBIN_RATE_AUTH_PER_5MIN=500", "-e", "SITEBIN_RATE_CREATE_BURST=50",
        "-e", "SITEBIN_CLEANUP_INTERVAL=24h") + $more + @($img)
    & docker @a | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "docker run $img failed" }
    for ($i = 0; $i -lt 60; $i++) {
        Start-Sleep -Milliseconds 700
        if ((Fetch (Ask "$origin/")).code -eq 200) { return }
    }
    docker logs --tail 40 $name
    throw "$img did not answer"
}

$script:sites = 0
# NewSite publishes files (name = text). fields are further form fields, and
# owner the cookie file of a signed-in account.
function NewSite($files, [string[]]$fields = @(), [string]$owner = "") {
    $script:sites++
    $dir = Join-Path $work "site$($script:sites)"
    New-Item -ItemType Directory -Force $dir | Out-Null
    $form = @($fields)
    $n = 0
    foreach ($k in $files.Keys) {
        [IO.File]::WriteAllText("$dir\$n", $files[$k])
        $form += "files=@$($dir.Replace('\', '/'))/$n;filename=$k"
        $n++
    }
    $r = Fetch @{ url = "$origin/api/sites"; headers = @("Sec-Fetch-Site: same-origin"); form = $form; cookies = $owner }
    $s = Json $r
    if ($r.code -ne 201 -or -not $s) { throw "no site: $($r.code) $($r.body)" }
    return @{ id = $s.id; edit = ($s.edit_url -split "/e/")[1]; pw = $s.edit_password; url = $s.view_url.TrimEnd("/"); owner = $owner }
}

# Api calls a route of the site: with its owner's session, or else with its
# edit password, as the edit page does. Where accounts sign in, a site without
# one has no API for anything but the instance's own pages.
function Api($site, [string]$method, [string]$path, [string]$json = "") {
    $h = @("X-Edit-Password: $($site.pw)", "Sec-Fetch-Site: same-origin")
    if ($site.owner) { $h = @("X-Sitebin-Session: 1", "Sec-Fetch-Site: same-origin", "Origin: $origin") }
    $q = @{ url = "$origin/api/sites/$($site.edit)$path"; method = $method; headers = $h; cookies = $site.owner }
    if ($json -ne "") { $q.headers += "Content-Type: application/json"; $q.data = $json }
    return Fetch $q
}

# TestBody asks for a test of B at share percent. more is further JSON.
function TestBody($b, [int]$share, [string]$goal, [string]$more = "") {
    $pw = ""; if (-not $b.owner) { $pw = ',"password":"' + $b.pw + '"' }
    return '{"site":"' + $b.edit + '"' + $pw + ',"goal":' + $goal + ',"share":' + $share + $more + '}'
}

# Counted reads the test until versions a and b have the visitors and the
# converted ones given, and once more a moment later: nothing may be added.
# The statistics are written a second after a visit.
function Counted($site, [string]$want) {
    $say = { param($t) (@($t.versions) | ForEach-Object { "$($_.visits)/$($_.visitors)/$($_.converted)" }) -join " " }
    for ($i = 0; $i -lt 15; $i++) {
        Start-Sleep -Seconds 1
        $t = (Json (Api $site "GET" "/test")).test
        if ((& $say $t) -eq $want) { break }
    }
    Start-Sleep -Seconds 2
    $t = (Json (Api $site "GET" "/test")).test
    return @{ test = $t; is = (& $say $t) }
}

# ---------- which version an address gets ----------

$sha = [System.Security.Cryptography.SHA256]::Create()
# Bucket is a visitor's place in a test, 0 to 99: the first 8 bytes of
# SHA-256(test id, line feed, network) as a big-endian number, modulo 100. The
# network is the IPv4 address, or an IPv6 address's /64.
function Bucket([string]$testID, [string]$network) {
    $h = $sha.ComputeHash([Text.Encoding]::ASCII.GetBytes("$testID`n$network"))
    $r = 0
    for ($i = 0; $i -lt 8; $i++) { $r = ($r * 256 + $h[$i]) % 100 }
    return $r
}
function VersionFor([string]$testID, [int]$share, [string]$network) {
    if ((Bucket $testID $network) -lt $share) { return "b" }
    return "a"
}

# The visitors: every address of the three networks kept for documentation.
$addresses = foreach ($net in "192.0.2", "198.51.100", "203.0.113") { foreach ($i in 1..254) { "$net.$i" } }

# Deal sorts the addresses by the version they must get.
function Deal([string]$testID, [int]$share) {
    $d = @{ a = @(); b = @() }
    foreach ($ip in $addresses) { $d[(VersionFor $testID $share $ip)] += $ip }
    return $d
}

# Marks are the versions the answers came from, one letter each: "-" is
# neither, "+" both. A capital letter is that version's not-found page.
function Marks($answers) {
    $s = ""
    foreach ($r in $answers) {
        $a = $r.body.Contains("version-a"); $b = $r.body.Contains("version-b")
        $m = if ($a -and $b) { "+" } elseif ($a) { "a" } elseif ($b) { "b" } else { "-" }
        if ($r.code -eq 404) { $m = $m.ToUpperInvariant() }
        $s += $m
    }
    return $s
}

# Snapshot is what a visitor gets for the paths, as text to compare.
function Snapshot($site, [string[]]$paths, [string]$from) {
    $requests = foreach ($p in $paths) { Ask ($site.url + $p) $from }
    $i = 0
    $out = foreach ($r in (FetchAll @($requests))) {
        "$($paths[$i]) $($r.code)"
        foreach ($h in "Cache-Control", "Content-Type", "Content-Security-Policy", "Referrer-Policy", "X-Robots-Tag", "Link", "ETag", "Last-Modified") { "  ${h}: $(Header $r $h)" }
        "  $($r.body)"
        $i++
    }
    return ($out -join "`n")
}

# Files of a version. The two sites' files have the same names and the same
# sizes, so only their times and their text tell them apart.
function VersionFiles([string]$v) {
    return [ordered]@{
        "index.html"                = "<!doctype html><title>e2e</title><link rel=`"stylesheet`" href=`"style.css`"><h1>version-$v</h1>"
        "style.css"                 = "/* version-$v */ body { margin: 0 }"
        "logo.svg"                  = "<svg xmlns=`"http://www.w3.org/2000/svg`"><!-- version-$v --></svg>"
        "index-BqCz7v8e.js"         = "console.log('the same build file')"
        "about.html"                = "<h1>about version-$v</h1>"
        "404.html"                  = "<h1>nothing here, says version-$v</h1>"
        "robots.txt"                = "# version-$v`nUser-agent: *`n"
        "sitemap.xml"               = "<!-- version-$v --><urlset/>"
        ".well-known/security.txt"  = "# version-$v`n"
        "only-$v.html"              = "<h1>version-$v alone has this page</h1>"
    }
}

$short = "private, max-age=0, must-revalidate"      # everything while a test runs
$page = "public, max-age=0, must-revalidate"        # a page, and every file by default
$forever = "public, max-age=31536000, immutable"    # a build file with a hash in its name

function Community {
    Write-Host "== starting $Image on $Port" -ForegroundColor Cyan
    $views = @("-e", "SITEBIN_VIEW_ACCESS=both")
    StartInstance $Image $views
    $r = Fetch @{ url = "$origin/api/sites/nosuchsite"; from = "192.0.2.77"; headers = @() }
    Assert "the instance takes the visitor's address from the PROXY header" ((docker logs $name 2>&1 | Out-String) -match "192\.0\.2\.77") "is Docker's peer address in SITEBIN_PROXY_FROM? ($($r.code))"

    $a = NewSite (VersionFiles "a") @("cache=day")
    $a["host"] = ([uri]$a.url).Authority
    $b = NewSite (VersionFiles "b")
    $plain = NewSite ([ordered]@{ "index.html" = "<h1>plain-page</h1>"; "style.css" = "body{}"; "404.html" = "<h1>plain-404</h1>" })
    $app = NewSite ([ordered]@{ "index.html" = "<h1>app-page</h1>"; "app.css" = "body{}" }) @("spa=true")
    $hard = NewSite ([ordered]@{ "index.html" = "<h1>hard-page</h1>"; "404.html" = "<h1>hard-404</h1>" })
    docker exec $name rm -f "/data/sites/$($hard.id)/files/.sitebin-trusted" | Out-Null

    Write-Host "== before a test" -ForegroundColor Cyan
    $some = $addresses[0..19]
    $m = Marks (FetchAll @(foreach ($ip in $some) { Ask "$($a.url)/" $ip }))
    Assert "every visitor gets the site itself" ($m -ceq ("a" * 20)) $m
    $own = "/", "/style.css", "/index-BqCz7v8e.js", "/about.html", "/only-a.html", "/only-b.html", "/robots.txt", "/nowhere"
    $before = Snapshot $a $own $some[0]
    $r = FetchAll @((Ask "$($a.url)/style.css"), (Ask "$($a.url)/"), (Ask "$($b.url)/about.html"))
    Assert "the site's own cache policy holds" ((Header $r[0] "Cache-Control") -ceq "public, max-age=86400" -and (Header $r[1] "Cache-Control") -ceq $page) "'$(Header $r[0] 'Cache-Control')' '$(Header $r[1] 'Cache-Control')'"
    Assert "no page names another address as its own" ($r[2].code -eq 200 -and (Header $r[2] "Link") -eq "") "$($r[2].code) '$(Header $r[2] 'Link')'"
    $r = FetchAll @((Ask "$($plain.url)/" $some[0]), (Ask "$($plain.url)/nowhere" $some[0]), (Ask "$($app.url)/some/route" $some[0]), (Ask "$($hard.url)/" $some[0]))
    Assert "a plain site: its page and its not-found page" ($r[0].code -eq 200 -and $r[0].body -match "plain-page" -and (Header $r[0] "Cache-Control") -ceq $page -and $r[1].code -eq 404 -and $r[1].body -match "plain-404" -and (Header $r[1] "Cache-Control") -ceq "no-store") "$($r[0].code) $($r[1].code)"
    Assert "a single-page app answers a route with its page" ($r[2].code -eq 200 -and $r[2].body -match "app-page") "$($r[2].code)"
    Assert "a site that is not trusted keeps its strict headers" ($r[3].code -eq 200 -and (Header $r[3] "X-Robots-Tag") -match "noindex" -and (Header $r[3] "Content-Security-Policy") -match "form-action 'none'") "$($r[3].head)"
    $quiet = @(
        @{ kind = "plain"; site = $plain; paths = @("/", "/style.css", "/nowhere") },
        @{ kind = "single-page app"; site = $app; paths = @("/", "/app.css", "/some/route") },
        @{ kind = "not trusted"; site = $hard; paths = @("/", "/nowhere") })
    foreach ($q in $quiet) { $q.before = Snapshot $q.site $q.paths $some[0] }
    function QuietUnchanged([string]$when) {
        foreach ($q in $quiet) {
            $now = Snapshot $q.site $q.paths $some[0]
            Assert "$when, a site without a test answers as before ($($q.kind))" ($now -ceq $q.before) "`n$now`n--- before:`n$($q.before)"
        }
    }

    Write-Host "== what a start asks for" -ForegroundColor Cyan
    $thanks = '{"type":"path","value":"/only-a.html","name":"Thanks"}'
    $r = Api $a "POST" "/test" (TestBody $b 20 $thanks)
    Assert "no test without statistics" ($r.code -eq 409 -and @((Json $r).refusals | Where-Object { $_.code -eq "analytics" }).Count -eq 1) "$($r.code) $($r.body)"
    $r = Api $a "PUT" "/analytics" '{"enabled":true}'
    Assert "statistics turned on" ($r.code -eq 200) "$($r.code) $($r.body)"
    $r = Api $a "POST" "/test" ('{"site":"' + $b.edit + '","goal":' + $thanks + ',"share":20}')
    Assert "no test without the other site's edit password" ($r.code -eq 403) "$($r.code) $($r.body)"
    $r = Api $a "POST" "/test" (TestBody @{ edit = $b.edit; pw = $a.pw } 20 $thanks)
    Assert "nor with a wrong one" ($r.code -eq 403) "$($r.code) $($r.body)"
    $r = Api $a "POST" "/test" (TestBody $b 20 $thanks ',"check":true')
    $c = Json $r
    $codes = (@($c.warnings) | ForEach-Object { $_.code }) -join " "
    Assert "the check finds the page only one site has, and the files browsers keep" ($r.code -eq 200 -and $c.ok -eq $true -and $codes -eq "goal_page_missing cache") "$($r.code) $($r.body)"
    $t = Json (Api $a "GET" "/test")
    Assert "a check starts nothing" ($t.available -eq $true -and $null -eq $t.test) "$($t | ConvertTo-Json -Depth 6 -Compress)"

    Write-Host "== a test: 20 % get version B" -ForegroundColor Cyan
    $r = Api $a "POST" "/test" (TestBody $b 20 $thanks)
    $t = (Json $r).test
    Assert "the test runs" ($r.code -eq 200 -and $t.state -eq "running" -and $t.id -match "^[a-z0-9]{6}$" -and $t.versions[0].share -eq 80 -and $t.versions[1].share -eq 20) "$($r.code) $($r.body)"
    $id = $t.id
    $r = Api $a "POST" "/test" (TestBody $b 50 $thanks)
    Assert "one test at a time" ($r.code -eq 409 -and $r.body -match '"running"') "$($r.code) $($r.body)"
    $r = @((Json (Api $a "GET" "")), (Json (Api $b "GET" "")), (Json (Api $plain "GET" "")))
    Assert "each of the two sites knows its part, and a third has none" ($r[0].ab_test.role -eq "a" -and $r[0].ab_test.state -eq "running" -and $r[1].ab_test.role -eq "b" -and $null -ne $r[2].id -and $null -eq $r[2].ab_test) "$($r[0].ab_test) / $($r[1].ab_test) / $($r[2].ab_test)"

    $hundred = $addresses[0..99]
    $want = (@(foreach ($ip in $hundred) { VersionFor $id 20 $ip })) -join ""
    $got = Marks (FetchAll @(foreach ($ip in $hundred) { Ask "$($a.url)/" $ip }))
    $gotA = ($got.ToCharArray() | Where-Object { $_ -ceq "a" }).Count
    $gotB = ($got.ToCharArray() | Where-Object { $_ -ceq "b" }).Count
    Write-Host "       of 100 addresses, $gotA got version A and $gotB version B"
    Assert "both versions are served" ($gotA -gt 0 -and $gotB -gt 0) $got
    Assert "each address gets the version worked out for it" ($got -ceq $want) "`n  got  $got`n  want $want"

    # Two /64 networks, one for each version, and two addresses in each.
    $net = @{}
    foreach ($i in 1..250) {
        $h = "{0:x}" -f $i
        $v = VersionFor $id 20 "2001:db8:1:${h}::/64"
        if (-not $net[$v]) { $net[$v] = "2001:db8:1:$h" }
    }
    foreach ($v in "a", "b") {
        $got = Marks @((FetchIPv6 "$($net[$v])::7" $a.host "/"), (FetchIPv6 "$($net[$v]):fe:dc:ba:98" $a.host "/"))
        Assert "two IPv6 addresses of one /64 both get version $v" ($got -ceq "$v$v") "$($net[$v])::/64: $got"
    }

    $deal = Deal $id 20
    $visitor = @{ a = $deal.a[150]; b = $deal.b[30] }
    foreach ($v in "a", "b") {
        $requests = foreach ($i in 1..20) {
            $h = @("User-Agent: Mozilla/5.0 (client $i)", "Accept-Language: x-$i", "Cookie: visit=$i; sitebin_ab=$(if ($v -eq 'a') { 'b' } else { 'a' })")
            foreach ($p in "/", "/style.css", "/logo.svg") { Ask "$($a.url)${p}?visit=$i" $visitor[$v] $h }
        }
        $got = Marks (FetchAll @($requests))
        Assert "a visitor of version $v keeps it for page, stylesheet and image, 20 times each" ($got -ceq ($v * 60)) $got
    }

    Write-Host "== what a client sends changes nothing" -ForegroundColor Cyan
    foreach ($v in "a", "b") {
        $o = if ($v -eq "a") { "b" } else { "a" }
        $theirs = if ($v -eq "a") { $b } else { $a }
        $forged = @("X-Sitebin-Site: $($theirs.id)"), @("X-Sitebin-Site: $($plain.id)"), @("X-Sitebin-View: $($theirs.id)"), @("X-Sitebin-Canonical: http://forged.example/"),
            @("X-Forwarded-For: $($visitor[$o])"), @("X-Forwarded-Host: $(([uri]$theirs.url).Authority)"), @("X-Real-IP: $($visitor[$o])", "Forwarded: for=$($visitor[$o])")
        $answers = FetchAll @(foreach ($h in $forged) { Ask "$($a.url)/" $visitor[$v] $h })
        $links = (@(foreach ($x in $answers) { Header $x "Link" })) -join ""
        Assert "forged headers do not move a visitor of version $v" ((Marks $answers) -ceq ($v * 7) -and $links -eq "") "$(Marks $answers) $links"
    }

    Write-Host "== headers" -ForegroundColor Cyan
    $r = @{}
    foreach ($v in "a", "b") {
        $r[$v] = FetchAll @(foreach ($p in "/", "/about.html", "/style.css", "/logo.svg", "/index-BqCz7v8e.js", "/nowhere") { Ask "$($a.url)$p" $visitor[$v] })
        $got = (@(foreach ($i in 0..3) { Header $r[$v][$i] "Cache-Control" }) | Sort-Object -Unique) -join " | "
        Assert "version ${v}: pages, stylesheet and image are asked for again each time, and by this visitor only" ($got -ceq $short) $got
        Assert "version ${v}: a missing page is its own site's 404, and is not kept" ($r[$v][5].code -eq 404 -and (Marks @($r[$v][5])) -ceq $v.ToUpperInvariant() -and (Header $r[$v][5] "Cache-Control") -ceq "no-store") "$($r[$v][5].code) $($r[$v][5].body) '$(Header $r[$v][5] 'Cache-Control')'"
    }
    Assert "a build file keeps the lifetime its own site gives it" ((Header $r.a[4] "Cache-Control") -ceq "public, max-age=86400" -and (Header $r.b[4] "Cache-Control") -ceq $forever) "a '$(Header $r.a[4] 'Cache-Control')', b '$(Header $r.b[4] 'Cache-Control')'"
    $tag = Header $r.b[0] "ETag"
    $x = FetchAll @((Ask "$($a.url)/" $visitor.b @("If-None-Match: $tag")), (Ask "$($a.url)/" $visitor.a @("If-None-Match: $tag")))
    Assert "version B's visitor asks again and may keep the copy (304)" ($tag -ne "" -and $x[0].code -eq 304 -and (Header $x[0] "Cache-Control") -ceq $short) "$tag $($x[0].code) '$(Header $x[0] 'Cache-Control')'"
    Assert "with version B's entity tag, version A's visitor still gets version A" ($x[1].code -eq 200 -and (Marks @($x[1])) -ceq "a") "$($x[1].code) $($x[1].body)"

    $x = FetchAll @((Ask "$($b.url)/about.html?from=search" $visitor.a), (Ask "$($b.url)/" $visitor.b), (Ask "$($b.url)/nowhere" $visitor.a), (Ask "$($a.url)/about.html" $visitor.a), (Ask "$($a.url)/about.html" $visitor.b))
    Assert "version B's own address serves version B to everybody" ((Marks $x[0..2]) -ceq "bbB") (Marks $x)
    Assert "and names the tested site's page as the one to list" ((Header $x[0] "Link") -ceq "<$($a.url)/about.html>; rel=`"canonical`"" -and (Header $x[1] "Link") -ceq "<$($a.url)/>; rel=`"canonical`"") "'$(Header $x[0] 'Link')' '$(Header $x[1] 'Link')'"
    Assert "a missing page there names none, nor does the tested address" ("$(Header $x[2] 'Link')$(Header $x[3] 'Link')$(Header $x[4] 'Link')" -eq "") "'$(Header $x[2] 'Link')' '$(Header $x[3] 'Link')' '$(Header $x[4] 'Link')'"

    Write-Host "== what belongs to the address, and files only one site has" -ForegroundColor Cyan
    $about = "/robots.txt", "/sitemap.xml", "/.well-known/security.txt"
    $x = FetchAll @(foreach ($p in $about) { Ask "$($a.url)$p" $visitor.b; Ask "$($b.url)$p" $visitor.b })
    Assert "robots.txt, the sitemap and .well-known are the address's own" ((Marks $x) -ceq "ababab") (Marks $x)
    $x = FetchAll @((Ask "$($a.url)/only-a.html" $visitor.b), (Ask "$($a.url)/only-b.html" $visitor.a))
    Assert "a file that only the other version has is served all the same" ($x[0].code -eq 200 -and $x[1].code -eq 200 -and (Marks $x) -ceq "ab") "$($x[0].code) $($x[1].code) $(Marks $x)"
    $x = FetchAll @((Ask "$($a.url)/" $visitor.b @("Cookie: sitebin_analytics_optout=1")), (Ask "$origin/v/$($a.id)/" $visitor.b), (Ask "$($a.url)/" $visitor.b))
    Assert "a visitor who opted out of the statistics gets version A" ($x[0].code -eq 200 -and (Marks @($x[0])) -ceq "a") "$($x[0].code) $(Marks @($x[0]))"
    Assert "the path view shows the site itself" ($x[1].code -eq 200 -and (Marks @($x[1])) -ceq "a") "$($x[1].code) $(Marks @($x[1]))"
    Assert "the same visitor without either gets version B" ((Marks @($x[2])) -ceq "b") (Marks @($x[2]))
    QuietUnchanged "while another site is tested"

    Write-Host "== who is counted" -ForegroundColor Cyan
    # One visitor of version B reaches the goal's page, which only A has. Of
    # version A come one who opted out, a robot, and one through the path view.
    # The hundreds of requests above were no browser's.
    $x = FetchAll @((Ask "$($a.url)/" $visitor.b $browser), (Ask "$($a.url)/only-a.html" $visitor.b $browser),
        (Ask "$($a.url)/" $visitor.a ($browser + "Cookie: sitebin_analytics_optout=1")),
        (Ask "$($a.url)/" $visitor.a (@("User-Agent: Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)") + $browser[1..4])),
        (Ask "$origin/v/$($a.id)/" $visitor.a $browser))
    Assert "all five are answered" ((@(foreach ($y in $x) { $y.code }) -join " ") -eq "200 200 200 200 200" -and (Marks $x) -ceq "baaaa") (Marks $x)
    $n = Counted $a "0/0/0 1/1/1"
    Assert "one visitor counts, for version B, and reached the goal on a page only A has" ($n.is -eq "0/0/0 1/1/1") "visits/visitors/converted of a and b: $($n.is)"
    Assert "too few to compare: no difference is named" ($n.test.result.verdict -eq "too_few" -and $null -eq $n.test.result.difference) "$($n.test.result)"

    Write-Host "== a pause" -ForegroundColor Cyan
    $r = Api $b "PUT" "" '{"view_password":"sesame"}'
    $t = (Json (Api $a "GET" "/test")).test
    Assert "a view password on version B pauses the test" ($r.code -eq 200 -and $t.state -eq "paused" -and $t.paused_by -eq "password") "$($r.code) $($t.state) $($t.paused_by)"
    $x = FetchAll @((Ask "$($a.url)/" $visitor.b), (Ask "$($a.url)/style.css" $visitor.b), (Ask "$($b.url)/" $visitor.b))
    Assert "everybody gets version A, and nobody version B behind its password" ((Marks $x) -ceq "aa-" -and $x[2].code -eq 401) "$(Marks $x) $($x[2].code)"
    Assert "nothing is kept for longer meanwhile" ((Header $x[1] "Cache-Control") -ceq $short) (Header $x[1] "Cache-Control")
    $r = Api $b "PUT" "" '{"view_password":""}'
    $t = (Json (Api $a "GET" "/test")).test
    $m = Marks (FetchAll @((Ask "$($a.url)/" $visitor.a), (Ask "$($a.url)/" $visitor.b)))
    Assert "without the password the test goes on, with the same versions" ($t.state -eq "running" -and $t.id -ceq $id -and $m -ceq "ab") "$($r.code) $($t.state) $m"

    Write-Host "== the end with version A" -ForegroundColor Cyan
    $r = Api $a "POST" "/test/end" '{"use":"a"}'
    $t = (Json $r).test
    Assert "the test has ended with A" ($r.code -eq 200 -and $t.state -eq "ended" -and $t.outcome -eq "a") "$($r.code) $($r.body)"
    $now = Snapshot $a $own $visitor.b
    Assert "a visitor of version B gets exactly what everybody got before the test" ($now -ceq $before) "`n$now`n--- before:`n$before"
    $r = Json (Api $b "GET" "")
    $x = Fetch (Ask "$($b.url)/about.html" $visitor.b)
    Assert "version B is a site of its own again" ($null -ne $r.id -and $null -eq $r.ab_test -and (Marks @($x)) -ceq "b" -and (Header $x "Link") -eq "") "$($r.ab_test) $(Marks @($x)) '$(Header $x 'Link')'"

    Write-Host "== a second test, 50 %: exact numbers" -ForegroundColor Cyan
    # Visitors are counted per day (UTC here), so the day must not end while
    # they come.
    $left = (New-TimeSpan ([DateTime]::UtcNow) ([DateTime]::UtcNow.Date.AddDays(1))).TotalSeconds
    if ($left -lt 180) { Write-Host "       waiting for the next day: $([int]$left) s"; Start-Sleep -Seconds ([int]$left + 2) }
    Api $b "PUT" "" '{"cache":"hour"}' | Out-Null
    $r = Api $a "POST" "/test" (TestBody $b 50 '{"type":"event","value":"signup","name":"Signed up"}')
    $t = (Json $r).test
    Assert "a new test has a new id and starts at zero" ($r.code -eq 200 -and $t.id -match "^[a-z0-9]{6}$" -and $t.id -cne $id -and $t.versions[0].visitors -eq 0 -and $t.versions[1].visitors -eq 0) "$($r.code) $($r.body)"
    $id = $t.id
    $deal = Deal $id 50
    $visitor = @{ a = $deal.a[200]; b = $deal.b[200] }
    $come = @{ a = $deal.a[0..109]; b = $deal.b[0..109] }
    $sign = @{ a = $deal.a[0..10]; b = $deal.b[0..76] }
    $got = Marks (FetchAll @(foreach ($v in "a", "b") { foreach ($ip in $come[$v]) { Ask "$($a.url)/" $ip $browser } }))
    Assert "110 visitors get version A and 110 version B" ($got -ceq (("a" * 110) + ("b" * 110))) $got
    # What a page's script sends: it takes another way through Caddy.
    $payload = '{"type":"event","payload":{"url":"http://' + $a.host + '/","name":"signup"}}'
    $h = @($browser[0], "Content-Type: text/plain", "Sec-Fetch-Site: same-origin")
    $x = FetchAll @(foreach ($v in "a", "b") { foreach ($ip in $sign[$v]) { @{ url = "$($a.url)/_sitebin/analytics/send"; from = $ip; headers = $h; data = $payload } } })
    Assert "88 of them sign up" (@($x | Where-Object { $_.code -eq 204 }).Count -eq 88) "$(@($x | Where-Object { $_.code -eq 204 }).Count)"
    $n = Counted $a "110/110/11 110/110/77"
    Assert "visits, visitors and sign-ups are counted for the right version" ($n.is -eq "110/110/11 110/110/77") "visits/visitors/converted of a and b: $($n.is)"
    $v = $n.test.versions; $res = $n.test.result
    Assert "each version's rate is its sign-ups by its visitors" ([Math]::Abs([double]$v[0].rate - 11 / 110) -lt 1e-9 -and [Math]::Abs([double]$v[1].rate - 77 / 110) -lt 1e-9) "$($v[0].rate) $($v[1].rate)"
    # The range the server gives, worked out again: a 95 % confidence sequence
    # around the difference of the two rates.
    $pA = (11 + 1) / (110 + 2); $pB = (77 + 1) / (110 + 2); $eff = 110 * 110 / 220
    $half = [Math]::Sqrt($pA * (1 - $pA) / 112 + $pB * (1 - $pB) / 112) * [Math]::Sqrt((1 + 50 / $eff) * (2 * [Math]::Log(1 / 0.05) + [Math]::Log(1 + $eff / 50)))
    $far = [Math]::Abs([double]$res.difference - ($pB - $pA)) + [Math]::Abs([double]$res.low - ($pB - $pA - $half)) + [Math]::Abs([double]$res.high - ($pB - $pA + $half))
    Assert "the difference and its range are right, and B is higher" ($null -ne $res.difference -and $far -lt 1e-9 -and $res.verdict -eq "higher") "$($res.verdict) $($res.low) $($res.difference) $($res.high), here $($pB - $pA - $half) $($pB - $pA) $($pB - $pA + $half)"

    Write-Host "== taking over version B" -ForegroundColor Cyan
    $r = Api $a "POST" "/test/end" '{"use":"b"}'
    $m = Marks (FetchAll @((Ask "$($a.url)/" $visitor.a), (Ask "$($a.url)/" $visitor.b)))
    Assert "not without version B's edit password, and the test goes on" ($r.code -eq 403 -and $m -ceq "ab") "$($r.code) $m"
    $r = Api $a "POST" "/test/end" ('{"use":"b","password":"' + $b.pw + '"}')
    $t = (Json $r).test
    Assert "the test has ended with B" ($r.code -eq 200 -and $t.state -eq "ended" -and $t.outcome -eq "b" -and "$($t.ending)" -eq "") "$($r.code) $($r.body)"
    $x = FetchAll @(foreach ($v in "a", "b") { foreach ($p in "/", "/style.css", "/only-b.html", "/robots.txt", "/only-a.html") { Ask "$($a.url)$p" $visitor[$v] } })
    $codes = (@(foreach ($y in $x) { $y.code })) -join " "
    Assert "everybody gets version B's files at the site's address, and none of the old ones" ((Marks $x) -ceq "bbbbBbbbbB" -and $codes -eq "200 200 200 200 404 200 200 200 200 404") "$(Marks $x) $codes"
    Assert "version B's cache policy came with them" ((Header $x[0] "Cache-Control") -ceq $page -and (Header $x[1] "Cache-Control") -ceq "public, max-age=3600") "'$(Header $x[0] 'Cache-Control')' '$(Header $x[1] 'Cache-Control')'"
    $s = Json (Api $a "GET" "/analytics"); $n = Counted $a "110/110/11 110/110/77"
    Assert "the site keeps its password, its statistics and the result" ($s.settings.enabled -eq $true -and $n.test.id -ceq $id -and $n.is -eq "110/110/11 110/110/77") "$($s.settings.enabled) $($n.is)"
    $x = Fetch (Ask "$($b.url)/" $visitor.a)
    Assert "version B's own site stays" ($x.code -eq 200 -and (Marks @($x)) -ceq "b" -and (Header $x "Link") -eq "") "$($x.code) $(Marks @($x)) '$(Header $x 'Link')'"

    Write-Host "== a take-over that breaks off" -ForegroundColor Cyan
    # A folder with something mounted at it cannot be removed. The old files go
    # in the order of their names, so the take-over breaks off at held/:
    # also-gone.html is gone by then, index.html is not.
    $files = VersionFiles "a"
    $files["held/kept.html"] = "<h1>held version-a</h1>"
    $files["also-gone.html"] = "<h1>version-a alone has this page too</h1>"
    $d = NewSite $files
    Api $d "PUT" "/analytics" '{"enabled":true}' | Out-Null
    $r = Api $d "POST" "/test" (TestBody $b 50 $thanks)
    $t = (Json $r).test
    Assert "a third test runs" ($r.code -eq 200 -and $t.state -eq "running") "$($r.code) $($r.body)"
    $deal = Deal $t.id 50
    $visitor = @{ a = $deal.a[0]; b = $deal.b[0] }
    docker stop -t 20 $name | Out-Null
    RemoveContainer
    StartInstance $Image ($views + @("--tmpfs", "/data/sites/$($d.id)/files/held:uid=1000,gid=1000,mode=0755"))
    $x = FetchAll @((Ask "$($d.url)/" $visitor.a), (Ask "$($d.url)/" $visitor.b), (Ask "$($d.url)/also-gone.html" $visitor.a))
    Assert "after a restart of the server every visitor has the version they had" ((Marks $x) -ceq "aba") (Marks $x)
    $useB = '{"use":"b","password":"' + $b.pw + '"}'
    $r = Api $d "POST" "/test/end" $useB
    Assert "the take-over breaks off, and the owner is told to end it again" ($r.code -eq 500 -and $r.body -match "End it with version B again to finish") "$($r.code) $($r.body)"
    $t = (Json (Api $d "GET" "/test")).test
    Assert "the test still runs and says that it is ending with B" ($t.state -eq "running" -and $t.ending -eq "b") "$($t.state) '$($t.ending)'"
    # The path view is never part of a test, so it shows what is on the site.
    $x = FetchAll @((Ask "$origin/v/$($d.id)/" $visitor.b), (Ask "$origin/v/$($d.id)/also-gone.html" $visitor.b))
    Assert "the site itself has lost some of its files" ($x[0].code -eq 200 -and (Marks @($x[0])) -ceq "a" -and $x[1].code -eq 404) "$($x[0].code) $($x[1].code) $(Marks $x)"
    $x = FetchAll @(foreach ($v in "a", "b") { foreach ($p in "/", "/style.css", "/only-b.html", "/only-a.html", "/robots.txt") { Ask "$($d.url)$p" $visitor[$v] $browser } })
    $codes = (@(foreach ($y in $x) { $y.code })) -join " "
    Assert "until it is finished every visitor gets version B whole, from its own site" ((Marks $x) -ceq "bbbBabbbBa" -and $codes -eq "200 200 200 404 200 200 200 200 404 200") "$(Marks $x) $codes"
    $n = Counted $d "0/0/0 0/0/0"
    Assert "and nobody is counted meanwhile" ($n.is -eq "0/0/0 0/0/0") "visits/visitors/converted of a and b: $($n.is)"
    $r = Api $d "POST" "/test/end" '{"use":"a"}'
    Assert "version A cannot be kept any more" ($r.code -eq 409 -and $r.body -match "version A cannot be kept") "$($r.code) $($r.body)"
    docker stop -t 20 $name | Out-Null
    RemoveContainer
    StartInstance $Image $views
    $t = (Json (Api $d "GET" "/test")).test
    Assert "a restart does not make it forget" ($t.state -eq "running" -and $t.ending -eq "b") "$($t.state) '$($t.ending)'"
    $r = Api $d "POST" "/test/end" $useB
    $t = (Json $r).test
    Assert "ending it with B again finishes it" ($r.code -eq 200 -and $t.state -eq "ended" -and $t.outcome -eq "b" -and "$($t.ending)" -eq "") "$($r.code) $($r.body)"
    $x = FetchAll @(foreach ($v in "a", "b") { foreach ($p in "/", "/style.css", "/only-b.html", "/held/kept.html", "/also-gone.html", "/only-a.html") { Ask "$($d.url)$p" $visitor[$v] } })
    $codes = (@(foreach ($y in $x) { $y.code })) -join " "
    Assert "the site has all of version B's files and none of the old ones" ((Marks $x) -ceq "bbbBBBbbbBBB" -and $codes -eq "200 200 200 404 404 404 200 200 200 404 404 404") "$(Marks $x) $codes"

    Write-Host "== taking over a version B behind a view password" -ForegroundColor Cyan
    $e = NewSite (VersionFiles "a")
    Api $e "PUT" "/analytics" '{"enabled":true}' | Out-Null
    $r = Api $e "POST" "/test" (TestBody $b 50 $thanks)
    Api $b "PUT" "" '{"view_password":"sesame"}' | Out-Null
    $t = (Json (Api $e "GET" "/test")).test
    Assert "a fourth test, paused by the password" ($r.code -eq 200 -and $t.state -eq "paused" -and $t.paused_by -eq "password") "$($r.code) $($t.state) $($t.paused_by)"
    $r = Api $e "POST" "/test/end" $useB
    $said = @((Json $r).refusals | ForEach-Object { $_.code }) -join " "
    Assert "it is refused, because version B's files would become public" ($r.code -eq 409 -and $said -eq "make_public" -and (Header $r "Retry-After") -eq "") "$($r.code) $($r.body)"
    $t = (Json (Api $e "GET" "/test")).test
    $x = FetchAll @((Ask "$($e.url)/" "192.0.2.10"), (Ask "$($e.url)/only-a.html" "192.0.2.10"), (Ask "$($e.url)/only-b.html" "192.0.2.10"))
    Assert "and changes nothing" ($t.state -eq "paused" -and "$($t.ending)" -eq "" -and (Marks $x) -ceq "aaA") "$($t.state) '$($t.ending)' $(Marks $x)"
    $r = Api $e "POST" "/test/end" $useB.Replace('"use":"b"', '"use":"b","make_public":true')
    $t = (Json $r).test
    Assert "a request that says so ends the test with B, and is told that the files are public" ($r.code -eq 200 -and $t.outcome -eq "b" -and @((Json $r).warnings | Where-Object { $_.code -eq "password" }).Count -eq 1) "$($r.code) $($r.body)"
    $x = FetchAll @((Ask "$($e.url)/" "192.0.2.10"), (Ask "$($e.url)/only-b.html" "192.0.2.10"), (Ask "$($b.url)/" "192.0.2.10"))
    Assert "they are at the site's address, and version B's own site keeps its password" ((Marks $x) -ceq "bb-" -and $x[2].code -eq 401) "$(Marks $x) $($x[2].code)"

    Write-Host "== sites without a test, at the end" -ForegroundColor Cyan
    QuietUnchanged "after four tests"
}

function Enterprise {
    Write-Host "== $EnterpriseImage on ${Port}: a signed-in owner, a domain and a domain with a path" -ForegroundColor Cyan
    $cfg = Join-Path $work "cfg"
    New-Item -ItemType Directory -Force $cfg | Out-Null
    [IO.File]::WriteAllText("$cfg\tiers.json", '[{"id":"pro","label":"Pro","max_site_bytes":1073741824,"max_files":5000,"max_sites":20,"webdav":true,"custom_domains":10,"max_expiry_days":0,"trusted":true,"analytics":true,"ab_tests":true},' +
        '{"id":"plain","label":"Plain","max_site_bytes":1073741824,"max_files":5000,"max_sites":20,"webdav":true,"custom_domains":10,"max_expiry_days":0,"trusted":true,"analytics":true}]')
    $tiers = @("-v", "$($cfg.Replace('\', '/')):/cfg:ro", "-e", "SITEBIN_ACCOUNT_MODE=tiers", "-e", "SITEBIN_DEFAULT_UI=classic",
        "-e", "SITEBIN_TIERS_FILE=/cfg/tiers.json", "-e", "SITEBIN_DOMAIN_VERIFICATION=off", "-e", "SITEBIN_DEFAULT_TIER=pro", "-e", "SITEBIN_ANON_TIER=plain")
    StartInstance $EnterpriseImage $tiers
    $jar = (Join-Path $work "owner.jar").Replace('\', '/')
    Remove-Item $jar -ErrorAction SilentlyContinue
    Fetch @{ url = "$origin/account/signup"; fields = @("email=abtest@example.com", "password=password12345"); saveCookies = $jar } | Out-Null
    $a = NewSite (VersionFiles "a") @() $jar
    $b = NewSite (VersionFiles "b") @() $jar
    $stray = NewSite (VersionFiles "b")
    $goal = '{"type":"path","value":"/about.html","name":"About"}'
    $domain = "ab.e2e.test"; $mount = "shop.e2e.test/try"; $other = "b.e2e.test"
    $codes = "$((Api $a 'PUT' '/analytics' '{"enabled":true}').code) $((Api $a 'POST' '/domains' ('{"domain":"' + $domain + '"}')).code) $((Api $a 'POST' '/domains' ('{"domain":"' + $mount + '"}')).code) $((Api $b 'POST' '/domains' ('{"domain":"' + $other + '"}')).code)"
    $codes += " $((Api $stray 'POST' '/domains' '{"domain":"quiet.e2e.test"}').code) $((Api $stray 'POST' '/domains' '{"domain":"quiet.e2e.test/sub"}').code)"
    Assert "enterprise: statistics on, a domain and a path for A, a domain for B, both for a third site" ($codes -eq "200 200 200 200 200 200") $codes
    $at = @{ "the generated address" = $a.url; "the domain" = "http://${domain}:$Port"; "the domain with a path" = "http://shop.e2e.test:$Port/try" }
    $quiet = @{ url = "http://quiet.e2e.test:$Port" }
    $paths = "/", "/style.css", "/nowhere", "/sub/", "/sub/style.css", "/sub/nowhere"
    $before = Snapshot $quiet $paths $addresses[0]
    $r = Json (Api $stray "GET" "/test")
    Assert "enterprise: a plan without tests has none" ($r.available -eq $false -and $r.reason -eq "plan") "$($r | ConvertTo-Json -Compress -Depth 5)"
    $r = Json (Api $a "GET" "/test/candidates")
    Assert "enterprise: the owner is offered their other site, and nobody else's" (@($r.sites).Count -eq 1 -and $r.sites[0].edit_id -ceq $b.edit -and $r.sites[0].ok -eq $true) "$($r | ConvertTo-Json -Compress -Depth 5)"
    $r = Api $a "POST" "/test" (TestBody @{ edit = $stray.edit; owner = $jar } 50 $goal)
    Assert "enterprise: a site of somebody else cannot be version B" ($r.code -eq 403) "$($r.code) $($r.body)"
    $r = Api $a "POST" "/test" (TestBody $b 50 $goal)
    $t = (Json $r).test
    Assert "enterprise: the owner needs no edit password" ($r.code -eq 200 -and $t.state -eq "running" -and $t.versions[1].edit_id -ceq $b.edit) "$($r.code) $($r.body)"

    $forty = $addresses[0..39]
    $want = (@(foreach ($ip in $forty) { VersionFor $t.id 50 $ip })) -join ""
    Assert "enterprise: both versions are among the 40 visitors" ($want.Contains("a") -and $want.Contains("b")) $want
    $deal = Deal $t.id 50
    $visitor = @{ a = $deal.a[0]; b = $deal.b[0] }
    foreach ($k in "the generated address", "the domain", "the domain with a path") {
        $got = Marks (FetchAll @(foreach ($ip in $forty) { Ask "$($at[$k])/" $ip }))
        Assert "enterprise: on $k each address gets the version worked out for it" ($got -ceq $want) "`n  got  $got`n  want $want"
    }
    foreach ($k in "the domain", "the domain with a path") {
        $x = FetchAll @(foreach ($v in "a", "b") {
                $o = if ($v -eq "a") { $b } else { $a }
                Ask "$($at[$k])/style.css" $visitor[$v] @("X-Sitebin-Site: $($o.id)")
                Ask "$($at[$k])/logo.svg" $visitor[$v] @("X-Sitebin-View: $($o.id)")
                Ask "$($at[$k])/nowhere" $visitor[$v] @("X-Sitebin-Strip: /x", "X-Sitebin-Mount: /x")
            })
        $keep = (@(foreach ($i in 0, 1, 3, 4) { Header $x[$i] "Cache-Control" }) | Sort-Object -Unique) -join " | "
        Assert "enterprise: on $k a visitor keeps the version whatever they send" ((Marks $x) -ceq "aaAbbB" -and $x[2].code -eq 404 -and $x[5].code -eq 404) "$(Marks $x) $($x[2].code) $($x[5].code)"
        Assert "enterprise: on $k nothing is kept without asking again" ($keep -ceq $short) $keep
    }
    $x = FetchAll @((Ask "$($b.url)/about.html" $visitor.a), (Ask "http://${other}:$Port/about.html" $visitor.a))
    Assert "enterprise: version B's generated address names the tested site's domain" ((Header $x[0] "Link") -ceq "<http://${domain}:$Port/about.html>; rel=`"canonical`"") "'$(Header $x[0] 'Link')'"
    Assert "enterprise: version B's own domain stays an address of its own" ($x[1].code -eq 200 -and (Marks @($x[1])) -ceq "b" -and (Header $x[1] "Link") -eq "") "$($x[1].code) '$(Header $x[1] 'Link')'"

    $now = Snapshot $quiet $paths $addresses[0]
    Assert "enterprise: a site without a test answers as before on its domain and its path" ($now -ceq $before -and ($now -split "version-b").Count -eq 7) "`n$now`n--- before:`n$before"

    $r = Api $a "POST" "/test/end" '{"use":"b"}'
    $t = (Json $r).test
    Assert "enterprise: the owner takes over version B without a password" ($r.code -eq 200 -and $t.outcome -eq "b") "$($r.code) $($r.body)"
    $x = FetchAll @(foreach ($k in "the generated address", "the domain", "the domain with a path") { foreach ($v in "a", "b") { Ask "$($at[$k])/" $visitor[$v] } })
    Assert "enterprise: every address of the site serves version B to everybody" ((Marks $x) -ceq "bbbbbb") (Marks $x)
    $now = Snapshot $quiet $paths $addresses[0]
    Assert "enterprise: and the site without a test answers as before" ($now -ceq $before) "`n$now`n--- before:`n$before"
}

# ---------- the run ----------

try {
    # Without this check a mistake in Bucket would look like one in the server.
    $known = "k3x9ab 203.0.113.7 0", "k3x9ab 203.0.113.8 46", "k3x9ab 198.51.100.23 34", "k3x9ab 2001:db8:1:2::/64 5", "k3x9ab 2001:db8:1:3::/64 3", "q7m2zd 203.0.113.7 97", "q7m2zd 203.0.113.8 59"
    $wrong = foreach ($k in $known) { $i, $w, $n = $k -split " "; if ((Bucket $i $w) -ne [int]$n) { "$k, here $(Bucket $i $w)" } }
    Assert "this script works out a visitor's version as the server does" ($null -eq $wrong) "$wrong"

    # haproxy-clientip, which gives a request its visitor's address, came with 8.2.
    $curl = "$(@(& curl.exe --version)[0])"
    if ($curl -notmatch "^curl (\d+\.\d+)" -or [version]$Matches[1] -lt [version]"8.2") { throw "this needs curl 8.2 or newer for the visitors' addresses, and curl.exe is: $curl" }

    Cleanup
    if (-not (PortFree $Port)) { throw "port $Port is in use; choose another with -Port" }
    Remove-Item $work -Recurse -Force -ErrorAction SilentlyContinue
    New-Item -ItemType Directory -Force $work | Out-Null
    Community
    if ($EnterpriseImage -ne "") { Cleanup; Enterprise }
} catch {
    $script:fail++
    Write-Host "  FAIL the run broke off at line $($_.InvocationInfo.ScriptLineNumber): $_" -ForegroundColor Red
    docker logs --tail 30 $name 2>&1 | Out-String | Write-Host
} finally {
    if (-not $KeepUp) {
        Cleanup
        Remove-Item $work -Recurse -Force -ErrorAction SilentlyContinue
    }
}

Write-Host ""
$total = $script:pass + $script:fail
if ($total -ne $ExpectedAssertions) {
    Write-Host ("  FAIL assertion count: ran {0}, expected {1} - an assertion was skipped or threw" -f $total, $ExpectedAssertions) -ForegroundColor Red
    $script:fail++
}
Write-Host ("== A/B test E2E: {0} passed, {1} failed" -f $script:pass, $script:fail) -ForegroundColor $(if ($script:fail -eq 0) { "Green" } else { "Red" })
exit $(if ($script:fail -eq 0) { 0 } else { 1 })
