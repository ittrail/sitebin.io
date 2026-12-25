# Sitebin Enterprise -- container sites E2E against the real enterprise image
# and the host's real Docker Engine.
#   powershell -File e2e\containers.ps1 [-Image sitebin:dev-ee]
#
# Needs Docker with internet access: it pulls the two catalogue images and the
# fixture app runs npm install (its service has egress). The first run takes a
# few minutes for the pulls.
param([string]$Image = "sitebin:dev-ee", [int]$Port = 8097)

$ErrorActionPreference = "Continue"
$base = "sitebin.localtest.me"; $origin = "http://${base}:$Port"
$name = "sitebin-containers-e2e"; $vol = "sitebin-containers-e2e-data"; $other = "sitebin-containers-e2e-other"
$work = Join-Path $PSScriptRoot ".work"; New-Item -ItemType Directory -Force $work | Out-Null
$fx = Join-Path $PSScriptRoot "fixtures\containers"

$script:pass = 0; $script:fail = 0
function Assert([string]$n, [bool]$c, [string]$d = "") {
    if ($c) { $script:pass++; Write-Host "  ok   $n" -ForegroundColor Green }
    else { $script:fail++; Write-Host "  FAIL $n  $d" -ForegroundColor Red }
}
function Req([string]$m, [string]$u, [string[]]$x = @()) {
    $bf = Join-Path $work "ct-b.tmp"
    Remove-Item $bf -ErrorAction SilentlyContinue
    $code = & curl.exe @(@("-s", "-X", $m, "-o", $bf, "-w", "%{http_code}", "--max-time", "60") + $x + @($u))
    $body = ""; if (Test-Path $bf) { $body = [IO.File]::ReadAllText($bf) }
    return @{ code = [int]$code; body = $body }
}
function JsonBodyT([string]$json) {
    $p = Join-Path $work ("ct" + (Get-Random) + ".json"); [IO.File]::WriteAllText($p, $json); return "@$p"
}
function Cleanup {
    docker rm -f $name $other 2>$null | Out-Null
    docker network rm $other 2>$null | Out-Null
    $ids = docker ps -aq --filter "label=io.sitebin.managed=true"
    if ($ids) { docker rm -f $ids 2>$null | Out-Null }
    $nets = docker network ls -q --filter "label=io.sitebin.managed=true"
    if ($nets) { docker network rm $nets 2>$null | Out-Null }
    docker volume rm $vol 2>$null | Out-Null
}
# Wait until $cond (a scriptblock over the site payload) holds, or time out.
function WaitSite([string]$edit, [string]$pw, [scriptblock]$cond, [int]$seconds) {
    $deadline = (Get-Date).AddSeconds($seconds)
    while ((Get-Date) -lt $deadline) {
        $r = Req "GET" "$origin/api/sites/$edit" @("-H", "X-Edit-Password: $pw")
        if ($r.code -eq 200) {
            $s = $r.body | ConvertFrom-Json
            if (& $cond $s) { return $s }
        }
        Start-Sleep -Seconds 3
    }
    return $null
}
# Status and Location of a request, without following a redirect.
function Head([string]$u) {
    $out = "$(& curl.exe -s -o NUL -w '%{http_code} %{redirect_url}' --max-time 30 $u)"
    $parts = $out.Split(" ", 2)
    $loc = ""; if ($parts.Count -gt 1) { $loc = $parts[1].Trim() }
    return @{ code = [int]$parts[0]; location = $loc }
}
# The headers the site's trust state decides, as one text.
function TrustHeaders([string]$u) {
    $out = & curl.exe -s -D - -o NUL --max-time 30 $u
    return (@($out | Where-Object { $_ -match "^(Content-Security-Policy|Referrer-Policy|X-Robots-Tag):" } | Sort-Object) -join "`n")
}
function Api([string]$m, [string]$path, [string]$json) {
    $x = @("-H", "X-Edit-Password: $pw")
    if ($json) { $x += @("-H", "Content-Type: application/json", "--data", (JsonBodyT $json)) }
    return Req $m "$origin/api/sites/$edit$path" $x
}
function AddressOf($s, [string]$endpoint) {
    foreach ($a in $s.addresses) { if ($a.endpoint -eq $endpoint) { return $a } }
    return $null
}
function WaitHost([string]$url, [string]$want, [int]$seconds) {
    $deadline = (Get-Date).AddSeconds($seconds)
    $last = $null
    while ((Get-Date) -lt $deadline) {
        $last = Req "GET" $url
        if ($last.code -eq 200 -and $last.body.Contains($want)) { return $last }
        Start-Sleep -Seconds 3
    }
    return $last
}

# The one account is also the instance's admin (tier flag + allowlist), so it
# can set container limits in the console.
$tiers = '[{"id":"pro","label":"Pro","max_site_bytes":1073741824,"max_files":5000,"max_sites":10,"webdav":true,"custom_domains":5,"max_expiry_days":0,"max_containers":3,"trusted":true,"admin":true}]'
[IO.File]::WriteAllText((Join-Path $work "ct-tiers.json"), $tiers)
$workDocker = ($work -replace '\\', '/')

Write-Host "== starting enterprise image with SITEBIN_CONTAINERS=docker on $Port" -ForegroundColor Cyan
Cleanup
docker run -d --name $name -p "${Port}:80" -v "${vol}:/data" -v "${workDocker}:/cfg:ro" `
    -v "/var/run/docker.sock:/var/run/docker.sock" --group-add 0 `
    -e "SITEBIN_BASE_DOMAIN=${base}:$Port" -e "SITEBIN_HTTP_ONLY=true" `
    -e "SITEBIN_ACCOUNT_MODE=tiers" -e "SITEBIN_DEFAULT_UI=classic" -e "SITEBIN_TIERS_FILE=/cfg/ct-tiers.json" -e "SITEBIN_DEFAULT_TIER=pro" `
    -e "SITEBIN_DOMAIN_VERIFICATION=off" -e "SITEBIN_RATE_AUTH_PER_5MIN=500" `
    -e "SITEBIN_ADMIN_ACCOUNTS=ct@example.com" `
    -e "SITEBIN_CONTAINERS=docker" $Image | Out-Null
if ($LASTEXITCODE -ne 0) { Write-Host "docker run failed" -ForegroundColor Red; exit 1 }

$up = $false
for ($i = 0; $i -lt 40; $i++) { Start-Sleep -Milliseconds 700; if ((Req "GET" "$origin/").code -eq 200) { $up = $true; break } }
Assert "container up" $up
if (-not $up) { docker logs $name; Cleanup; exit 1 }
$ready = $false
for ($i = 0; $i -lt 20; $i++) { if ((docker logs $name 2>&1 | Out-String).Contains("containers: runtime ready")) { $ready = $true; break }; Start-Sleep -Seconds 1 }
Assert "runtime found its own container and data volume" $ready
if (-not $ready) { docker logs $name 2>&1 | Select-String "containers" }

$jar = Join-Path $work "ct-cookies.txt"; Remove-Item $jar -ErrorAction SilentlyContinue
Req "POST" "$origin/account/signup" @("-c", $jar, "--data-urlencode", "email=ct@example.com", "--data-urlencode", "password=password12345") | Out-Null

# ---- a file site, for the header-spoofing check ----
$idx = Join-Path $work "ct-index.html"; [IO.File]::WriteAllText($idx, "static page")
$r = Req "POST" "$origin/api/sites" @("-b", $jar, "-F", "files=@$idx;filename=index.html")
$web = $r.body | ConvertFrom-Json
$r = Req "GET" "http://$($web.id).${base}:$Port/" @("-H", "X-Sitebin-Upstream: 127.0.0.1:9000")
Assert "a client-sent upstream header is ignored on a file site" ($r.code -eq 200 -and $r.body -eq "static page") "got $($r.code): $($r.body)"

# ---- the project ----
$r = Req "POST" "$origin/api/sites" @("-b", $jar, "-F", "mode=container",
    "-F", "files=@$fx\sitebin-container-compose.yaml;filename=sitebin-container-compose.yaml",
    "-F", "files=@$fx\app\package.json;filename=app/package.json",
    "-F", "files=@$fx\app\server.js;filename=app/server.js")
Assert "container site created" ($r.code -eq 201) "got $($r.code): $($r.body)"
if ($r.code -ne 201) { docker logs $name; Cleanup; exit 1 }
$site = $r.body | ConvertFrom-Json
$edit = ($site.edit_url -split "/e/")[1]; $pw = $site.edit_password
$view = "http://$($site.id).${base}:$Port/"
Assert "mode is container" ($site.mode -eq "container") "got $($site.mode)"

Write-Host "   (pulling images, installing the app, initialising MySQL -- this takes a while)"
$s = WaitSite $edit $pw { param($s) $s.container.status -eq "running" -or $s.container.status -eq "error" } 600
Assert "project running" ($s -and $s.container.status -eq "running") "status: $($s.container.status) $($s.container.message)"
if (-not $s -or $s.container.status -ne "running") { docker logs $name 2>&1 | Select-String "containers"; Cleanup; exit 1 }
Assert "three services reported" ($s.container.services.Count -eq 3)
$r = WaitHost $view "mysql=8.4.11" 300
Assert "the site's own address reaches the app, which reaches MySQL by service name" ($r.code -eq 200 -and $r.body.Contains("mysql=8.4.11")) "got $($r.code): $($r.body)"
Assert "the app runs as Sitebin's uid, not root" ($r.body.Contains("uid=1000")) "got $($r.body)"
Assert "the environment is passed verbatim" ($r.body.Contains("greeting=hello"))

# ---- addresses: one per HTTP port, domains serve the port they are pointed at ----
$own = AddressOf $s "app:3000"; $second = AddressOf $s "app:3001"; $probe = AddressOf $s "probe:3000"
Assert "every http: port has a generated address, the first one the site's own" ($own -and $own.own -and $second -and $probe -and -not $second.own -and @($s.addresses).Count -eq 3) "addresses: $($s.addresses | ConvertTo-Json -Compress)"
$r = WaitHost $second.url "second port" 60
Assert "a second port's generated address reaches it" ($r.code -eq 200 -and $r.body.Contains("second port")) "got $($r.code): $($r.body)"
$first = TrustHeaders $own.url; $further = TrustHeaders $second.url
Assert "a trusted app's own address has a trusted app's headers" ($first -match "Referrer-Policy: strict-origin" -and $first -notmatch "form-action|noindex") "got $first"
Assert "its second port's address has the same ones" ($further -eq $first) "got $further, want $first"
$r = Req "GET" ($second.url.TrimEnd('/') + "/app-404")
Assert "an app's own 404 reaches the visitor untouched" ($r.code -eq 404 -and $r.body.Contains("app-own-404") -and $r.body -notmatch "Page not found") "got $($r.code): $($r.body)"
$r = WaitHost $probe.url "egress" 60
Assert "a service without egress cannot reach the internet" ($r.body -eq "egress blocked") "got $($r.code): $($r.body)"

$r = Api "POST" "/domains" '{"domain":"second.localtest.me","target":"app:3001"}'
Assert "a custom domain is added to a container site, pointed at a port" ($r.code -eq 200) "got $($r.code): $($r.body)"
$r = Req "GET" "http://second.localtest.me:$Port/"
Assert "the domain serves the port it is pointed at" ($r.code -eq 200 -and $r.body.Contains("second port")) "got $($r.code): $($r.body)"
$r = Api "POST" "/domains" '{"domain":"alias.localtest.me"}'
$alias = ($r.body | ConvertFrom-Json).domain_targets."alias.localtest.me".endpoint
Assert "a domain added without a target serves the site's own port" ($r.code -eq 200 -and $alias -eq "app:3000") "got $($r.code): $alias"
$r = Api "PUT" "/domains/alias.localtest.me/redirect" '{"to":"second.localtest.me","code":308}'
Assert "a container site's domain redirects" ($r.code -eq 200) "got $($r.code): $($r.body)"
$h = Head "http://alias.localtest.me:$Port/x?y=1"
Assert "the redirect keeps path and query" ($h.code -eq 308 -and $h.location -eq "http://second.localtest.me:$Port/x?y=1") "got $($h.code) $($h.location)"
$r = Api "POST" "/domains" '{"domain":"probe.localtest.me","target":"probe:3000"}'
$r = Api "PUT" "/view-address" '{"mode":"off","endpoint":"probe:3000"}'
Assert "a port's generated address goes off once a domain serves that port" ($r.code -eq 200) "got $($r.code): $($r.body)"
$h = Head $probe.url
Assert "an address that is off answers 404" ($h.code -eq 404) "got $($h.code)"
$r = Req "GET" "http://probe.localtest.me:$Port/"
Assert "the domain still serves the port" ($r.body -eq "egress blocked") "got $($r.code): $($r.body)"

$r = Req "GET" "$origin/api/sites/$edit/containers/app/logs?tail=50" @("-H", "X-Edit-Password: $pw")
Assert "service logs are readable" ($r.code -eq 200) "got $($r.code)"

# ---- a request stays in its own project, whatever another network answers ----
# A container on a further network of Sitebin's has the app's own name there.
$appHost = "sb-$($site.id)-app"
$nodeImage = "$(docker inspect -f '{{.Config.Image}}' $appHost 2>&1)".Trim()
# With a subnet of its own (from the range for benchmarks, RFC 2544): Docker's
# default pools can be used up on a machine with many projects, and without
# this network the checks below would prove nothing.
docker network create --subnet 198.18.77.0/24 $other | Out-Null
Assert "the other network is there" ($LASTEXITCODE -eq 0) "docker network create failed"
docker run -d --name $other --network $other --network-alias $appHost $nodeImage node -e "require('http').createServer((q,s)=>s.end('other-network')).listen(3000)" | Out-Null
docker network connect $other $name
$bare = ""; $deadline = (Get-Date).AddSeconds(30)
while ((Get-Date) -lt $deadline) { $bare = "$(docker exec $name wget -T 5 -qO- "http://${appHost}:3000/" 2>&1)"; if ($bare -match "other-network") { break }; Start-Sleep -Seconds 1 }
Assert "the test's own premise: the bare name is answered by the other network" ($bare -match "other-network") "got $bare"
$r = WaitHost $view "mysql=8.4.11" 30
Assert "the site's address still reaches its own app" ($r.code -eq 200 -and $r.body.Contains("mysql=8.4.11")) "got $($r.code): $($r.body)"
docker stop -t 5 $appHost | Out-Null
$r = Req "GET" $view
Assert "with its app down it answers an error, never another container" ($r.code -ge 500 -and -not $r.body.Contains("other-network")) "got $($r.code): $($r.body)"
docker start $appHost | Out-Null
$r = WaitHost $view "mysql=8.4.11" 180
Assert "and reaches it again once it is back" ($r.code -eq 200 -and $r.body.Contains("mysql=8.4.11")) "got $($r.code): $($r.body)"
docker rm -f $other | Out-Null
docker network disconnect -f $other $name 2>$null | Out-Null
docker network rm $other | Out-Null

# ---- the admin changes container limits; running containers follow in place ----
function Inspect([string]$c, [string]$f) { return "$(docker inspect -f $f $c 2>&1)".Trim() }
function WaitInspect([string]$c, [string]$f, [string]$want, [int]$seconds) {
    $deadline = (Get-Date).AddSeconds($seconds); $got = ""
    while ((Get-Date) -lt $deadline) { $got = Inspect $c $f; if ($got -eq $want) { break }; Start-Sleep -Seconds 1 }
    return $got
}
$appC = "sb-$($site.id)-app"; $dbC = "sb-$($site.id)-db"
$started = Inspect $appC "{{.State.StartedAt}}"
Assert "containers start with the environment's limits" ((Inspect $appC "{{.HostConfig.Memory}} {{.HostConfig.NanoCpus}} {{.HostConfig.PidsLimit}}") -eq "536870912 500000000 256")
$r = Req "GET" "$origin/account/admin/containers" @("-b", $jar)
$csrf = ""; if ($r.body -match 'name="csrf" value="([^"]+)"') { $csrf = $Matches[1] }
Assert "the admin sees the Containers tab with every service" ($r.code -eq 200 -and $csrf -and $r.body.Contains($site.id) -and $r.body.Contains(">probe<")) "got $($r.code)"
$r = Req "POST" "$origin/account/admin/containers/sites/$($site.id)/limits" @("-b", $jar, "--data-urlencode", "csrf=$csrf", "--data-urlencode", "service=app", "--data-urlencode", "memory_mb=768", "--data-urlencode", "cpus=0,75")
Assert "the admin sets one service's own limits" ($r.code -eq 303) "got $($r.code): $($r.body)"
$got = WaitInspect $appC "{{.HostConfig.Memory}} {{.HostConfig.MemorySwap}} {{.HostConfig.NanoCpus}}" "805306368 805306368 750000000" 30
Assert "the running container has them within seconds" ($got -eq "805306368 805306368 750000000") "got $got"
Assert "it was not restarted for it" ((Inspect $appC "{{.State.StartedAt}}") -eq $started)
Assert "the other services keep the defaults" ((Inspect $dbC "{{.HostConfig.Memory}}") -eq "536870912")
$r = Req "POST" "$origin/account/admin/containers/defaults" @("-b", $jar, "--data-urlencode", "csrf=$csrf", "--data-urlencode", "pids=300")
Assert "the admin changes the instance defaults" ($r.code -eq 303) "got $($r.code): $($r.body)"
$got = WaitInspect $dbC "{{.HostConfig.PidsLimit}}" "300" 30
Assert "every container without its own value follows" ($got -eq "300" -and (WaitInspect $appC "{{.HostConfig.PidsLimit}}" "300" 10) -eq "300") "db pids $got"
$r = Req "POST" "$origin/account/admin/containers/defaults" @("-b", $jar, "--data-urlencode", "csrf=$csrf", "--data-urlencode", "cpus=999")
Assert "a limit beyond the host is refused" ($r.code -eq 400 -and $r.body.Contains("host")) "got $($r.code): $($r.body)"
Req "POST" "$origin/account/admin/containers/sites/$($site.id)/limits" @("-b", $jar, "--data-urlencode", "csrf=$csrf", "--data-urlencode", "service=app", "--data-urlencode", "clear=1") | Out-Null
Req "POST" "$origin/account/admin/containers/defaults" @("-b", $jar, "--data-urlencode", "csrf=$csrf", "--data-urlencode", "reset=1") | Out-Null
$got = WaitInspect $appC "{{.HostConfig.Memory}} {{.HostConfig.NanoCpus}} {{.HostConfig.PidsLimit}}" "536870912 500000000 256" 30
Assert "clearing and resetting returns to the environment's limits" ($got -eq "536870912 500000000 256") "got $got"
$r = WaitHost $view "mysql=8.4.11" 30
Assert "the app kept serving throughout" ($r.code -eq 200 -and (Inspect $appC "{{.State.StartedAt}}") -eq $started) "got $($r.code)"

# ---- usage: memory, CPU, processes and public traffic per service ----
function Stats() {
    $r = Req "GET" "$origin/api/sites/$edit/containers/stats" @("-H", "X-Edit-Password: $pw")
    if ($r.code -ne 200) { return $null }
    return $r.body | ConvertFrom-Json
}
function Svc($st, [string]$n) { foreach ($x in $st.services) { if ($x.name -eq $n) { return $x } }; return $null }
$names = "$(docker exec $appC ls /sys/class/net 2>&1)"
Assert "a service's egress interface is named egress0" ($names -match "egress0") "got $names"
$st = $null; $deadline = (Get-Date).AddSeconds(45)
while ((Get-Date) -lt $deadline) {
    Req "GET" $view | Out-Null
    $st = Stats
    $a = Svc $st "app"
    if ($a -and $null -ne $a.cpu -and $null -ne $a.in_bps -and $st.web -and $st.web.out_bps -gt 0) { break }
    Start-Sleep -Seconds 2
}
$a = Svc $st "app"; $d = Svc $st "db"
Assert "stats answer every running service" ($st -and @($st.services).Count -eq 3) "got $($st | ConvertTo-Json -Compress -Depth 4)"
Assert "memory in use against its limit" ($a.memory_bytes -gt 0 -and $a.memory_limit_bytes -eq 536870912 -and $a.memory_bytes -lt $a.memory_limit_bytes) "app: $($a | ConvertTo-Json -Compress)"
Assert "CPU and processes against their limits" ($null -ne $a.cpu -and $a.cpu_limit -eq 0.5 -and $a.pids -gt 0 -and $a.pids_limit -eq 256) "app: $($a | ConvertTo-Json -Compress)"
Assert "two services serve HTTP, so the visitors' traffic is the project's" ($st.web -and $st.web.out_bps -gt 0 -and $st.web.in_bps -gt 0) "web: $($st.web | ConvertTo-Json -Compress)"
Assert "the database's traffic with the app is not public" ($d -and $d.in_bps -eq 0 -and $d.out_bps -eq 0) "db: $($d | ConvertTo-Json -Compress)"
$r = Req "GET" "$origin/api/sites/$edit" @("-H", "X-Edit-Password: $pw")
Assert "the site document carries no usage" (-not $r.body.Contains("memory_bytes")) "got $($r.code)"
$r = Req "GET" "$origin/account/admin/containers" @("-b", $jar)
Assert "the console shows the usage" ($r.code -eq 200 -and $r.body.Contains("Memory in use") -and $r.body.Contains("Usage as of") -and $r.body.Contains("RAM ")) "got $($r.code)"

# ---- the site's files ARE the volumes ----
$r = Req "GET" "$origin/api/sites/$edit" @("-H", "X-Edit-Password: $pw")
$s = $r.body | ConvertFrom-Json
$paths = @($s.files | ForEach-Object { $_.path })
Assert "MySQL's data lands in the site's db folder" (@($paths | Where-Object { $_ -like "db/*" }).Count -gt 5)
Assert "npm's install lands in the site's app folder" (@($paths | Where-Object { $_ -like "app/node_modules/*" }).Count -gt 5)
$planted = (docker exec "sb-$($site.id)-app" readlink /usr/src/app/leak 2>&1 | Out-String).Trim()
Assert "the app really planted a link out of its volume (/data)" ($planted -eq "/data") "readlink: $planted"
Assert "the link the app planted is not listed" (-not ($paths -contains "app/leak"))
$r = Req "GET" "$origin/api/sites/$edit/content/app/leak/sites/$($site.id)/meta.json" @("-H", "X-Edit-Password: $pw")
Assert "the API does not follow a container's link out of the site" ($r.code -ne 200) "got $($r.code): $($r.body)"

# ---- a named pipe the app makes keeps nobody waiting ----
# Every request here has a time limit (Req): one that opened a pipe would run into it.
docker exec $appC sh -c "mkdir -p /usr/src/app/wait && mkfifo /usr/src/app/pipe /usr/src/app/wait/index.html" | Out-Null
$pipes = (docker exec $appC sh -c "test -p /usr/src/app/pipe && test -p /usr/src/app/wait/index.html && echo made" 2>&1 | Out-String).Trim()
Assert "the app really made two pipes" ($pipes -eq "made") "got $pipes"
$r = Req "GET" "$origin/api/sites/$edit" @("-H", "X-Edit-Password: $pw")
$paths = @(($r.body | ConvertFrom-Json).files | ForEach-Object { $_.path })
Assert "the site answers, and its list leaves the pipes out" ($r.code -eq 200 -and $paths.Count -gt 10 -and -not ($paths -contains "app/pipe")) "got $($r.code), $($paths.Count) files"
$r = Req "GET" "$origin/api/sites/$edit/content/app/pipe" @("-H", "X-Edit-Password: $pw")
Assert "the API answers a pipe like a missing file" ($r.code -eq 404) "got $($r.code): $($r.body)"
# WebDAV is off until the site turns it on, and answers 404 to everything then.
$r = Api "PUT" "" '{"webdav_enabled":true}'
Assert "WebDAV is turned on for the site" ($r.code -eq 200) "got $($r.code): $($r.body)"
$r = Req "GET" "$origin/dav/$edit/app/server.js" @("-u", "x:$pw")
Assert "WebDAV serves the app's own file" ($r.code -eq 200 -and $r.body.Contains("createServer")) "got $($r.code)"
$r = Req "GET" "$origin/dav/$edit/app/pipe" @("-u", "x:$pw")
Assert "so does WebDAV" ($r.code -eq 404) "got $($r.code): $($r.body)"
$r = Req "PROPFIND" "$origin/dav/$edit/app/" @("-u", "x:$pw", "-H", "Depth: 1")
Assert "a WebDAV listing leaves it out" ($r.code -eq 207 -and $r.body.Contains("server.js") -and -not $r.body.Contains("/pipe")) "got $($r.code)"
$r = Req "GET" "$origin/api/sites/$edit/download" @("-H", "X-Edit-Password: $pw")
Assert "the site downloads with the pipes left out" ($r.code -eq 200) "got $($r.code)"
# ---- a change to the compose file restarts the project ----
$compose = [IO.File]::ReadAllText("$fx\sitebin-container-compose.yaml").Replace("GREETING: hello", "GREETING: changed").Replace("http: [3000, 3001]", "http: [3000]")
$c2 = Join-Path $work "ct-compose.yaml"; [IO.File]::WriteAllText($c2, $compose)
$r = Req "POST" "$origin/api/sites/$edit/files" @("-H", "X-Edit-Password: $pw", "-F", "files=@$c2;filename=sitebin-container-compose.yaml")
Assert "compose file replaced" ($r.code -eq 200) "got $($r.code)"
$r = WaitHost $view "greeting=changed" 180
Assert "the project restarted with the new environment" ($r.body.Contains("greeting=changed")) "got $($r.code): $($r.body)"
$r = Req "GET" "http://second.localtest.me:$Port/"
Assert "a domain whose port left the file serves nothing (404)" ($r.code -eq 404) "got $($r.code): $($r.body)"
$r = Api "GET" "" ""
$s = $r.body | ConvertFrom-Json
$t = $s.domain_targets."second.localtest.me"
Assert "it stays attached, its target marked as gone" ($s.custom_domains -contains "second.localtest.me" -and $t.endpoint -eq "app:3001" -and -not $t.declared) "got $($t | ConvertTo-Json -Compress)"
$h = Head $second.url
Assert "the dropped port's generated address is gone" ($h.code -eq 404) "got $($h.code)"
$bad = Join-Path $work "ct-bad.yaml"; [IO.File]::WriteAllText($bad, "services:`n  web:`n    image: alpine-node-22`n    domains: ['*:3000']`n")
$r = Req "POST" "$origin/api/sites" @("-b", $jar, "-F", "mode=container", "-F", "files=@$bad;filename=sitebin-container-compose.yaml")
$old = $r.body | ConvertFrom-Json
$sOld = WaitSite (($old.edit_url -split "/e/")[1]) $old.edit_password { param($s) $s.container.status -eq "error" } 60
Assert "a compose file with domains: is refused, saying what replaced it" ($sOld -and $sOld.container.message.Contains("http:")) "got $($sOld.container.message)"
$r = Req "DELETE" "$origin/api/sites/$(($old.edit_url -split '/e/')[1])" @("-H", "X-Edit-Password: $($old.edit_password)")

foreach ($svc in @("sb-web", $name)) {
    $bad = Join-Path $work "ct-name.yaml"; [IO.File]::WriteAllText($bad, "services:`n  ${svc}:`n    image: alpine-node-22`n")
    $r = Req "POST" "$origin/api/sites" @("-b", $jar, "-F", "mode=container", "-F", "files=@$bad;filename=sitebin-container-compose.yaml")
    $n = $r.body | ConvertFrom-Json; $en = ($n.edit_url -split "/e/")[1]
    $sn = WaitSite $en $n.edit_password { param($s) $s.container.status -eq "error" } 60
    Assert "a service named $svc is refused, saying to rename it" ($sn -and $sn.container.message.Contains("services.${svc}:") -and $sn.container.message.Contains("rename the service")) "got $($sn.container.message)"
    Req "DELETE" "$origin/api/sites/$en" @("-H", "X-Edit-Password: $($n.edit_password)") | Out-Null
}

# ---- the plan's cap spans every project ----
$one = Join-Path $work "ct-one.yaml"; [IO.File]::WriteAllText($one, "services:`n  web:`n    image: alpine-node-22`n")
$r = Req "POST" "$origin/api/sites" @("-b", $jar, "-F", "mode=container", "-F", "files=@$one;filename=sitebin-container-compose.yaml")
$second = $r.body | ConvertFrom-Json
$e2 = ($second.edit_url -split "/e/")[1]
$s2 = WaitSite $e2 $second.edit_password { param($s) $s.container.status -eq "error" -or $s.container.status -eq "running" } 60
Assert "a fourth container is refused across projects" ($s2 -and $s2.container.status -eq "error" -and $s2.container.message.Contains("allows 3")) "got $($s2.container.status): $($s2.container.message)"

# ---- stop, start ----
$r = Req "POST" "$origin/api/sites/$edit/containers/stop" @("-H", "X-Edit-Password: $pw")
Assert "stop accepted" ($r.code -eq 202) "got $($r.code)"
$r = Req "GET" $view
Assert "a stopped project answers 503, never its files" ($r.code -eq 503) "got $($r.code)"
$r = Req "POST" "$origin/api/sites/$edit/containers/start" @("-H", "X-Edit-Password: $pw")
Assert "start accepted" ($r.code -eq 202) "got $($r.code)"
$r = WaitHost $view "mysql=8.4.11" 240
Assert "started again, with its data" ($r.code -eq 200) "got $($r.code): $($r.body)"

# ---- leaving container mode ----
$r = Req "PUT" "$origin/api/sites/$edit" @("-H", "X-Edit-Password: $pw", "-H", "Content-Type: application/json", "--data", (JsonBodyT '{"mode":"webserver"}'))
Assert "switch back to web server" ($r.code -eq 200) "got $($r.code): $($r.body)"
$left = docker ps -aq --filter "label=io.sitebin.site=$($site.id)"
Assert "the purge removed the planted link" ((docker logs $name 2>&1 | Out-String) -match "removed links, pipes and sockets left by containers")
Assert "its containers are gone" (-not $left)
$r = Req "GET" "${view}app/leak/"
Assert "the container's link was purged before files were served" ($r.code -eq 404) "got $($r.code)"
foreach ($p in @("app/pipe", "app/wait/")) {
    $r = Req "GET" "${view}$p"
    Assert "nor does a request for its pipe wait ($p)" ($r.code -eq 404) "got $($r.code)"
}
# A site that left container mode before pipes were purged may still hold one:
# the web server must not be asked for it.
docker exec $name sh -c "mkfifo /data/sites/$($site.id)/files/app/pipe /data/sites/$($site.id)/files/app/wait/index.html" | Out-Null
$pipes = (docker exec $name sh -c "test -p /data/sites/$($site.id)/files/app/pipe && echo made" 2>&1 | Out-String).Trim()
Assert "the pipes are there again" ($pipes -eq "made") "got $pipes"
foreach ($p in @("app/pipe", "app/wait/", "app/wait/index.html")) {
    $r = Req "GET" "${view}$p"
    Assert "a pipe left in a file site is not found ($p)" ($r.code -eq 404) "got $($r.code)"
}
$r = Req "GET" "${view}app/server.js"
Assert "the files are served as a web site again" ($r.code -eq 200 -and $r.body.Contains("createServer"))

# ---- deleting a container site ----
$r = Req "PUT" "$origin/api/sites/$e2" @("-H", "X-Edit-Password: $($second.edit_password)", "-H", "Content-Type: application/json", "--data", (JsonBodyT '{"mode":"webserver"}'))

# Docker makes a mount point that is missing as root, and Sitebin could not
# remove it: it makes them itself. Folders of root's from before that, a helper
# container gives back.
$nest = Join-Path $work "ct-nest.yaml"
[IO.File]::WriteAllText($nest, "services:`n  web:`n    image: alpine-node-22`n    command: ['node', '-e', 'setInterval(() => {}, 1000)']`n    volumes: ['app:/srv', 'data:/srv/var/data']`n")
$r = Req "POST" "$origin/api/sites" @("-b", $jar, "-F", "mode=container", "-F", "files=@$nest;filename=sitebin-container-compose.yaml")
$n = $r.body | ConvertFrom-Json; $en = ($n.edit_url -split "/e/")[1]; $files = "/data/sites/$($n.id)/files"
$sn = WaitSite $en $n.edit_password { param($s) $s.container.status -eq "running" -or $s.container.status -eq "error" } 60
Assert "a project with a volume inside another runs" ($sn -and $sn.container.status -eq "running") "got $($sn.container.status): $($sn.container.message)"
$owner = "$(docker exec $name stat -c '%u' "$files/app/var" 2>&1)".Trim()
Assert "the folder it is mounted at is Sitebin's own" ($owner -eq "1000") "it belongs to $owner"
docker exec -u 0 $name sh -c "mkdir -p $files/app/roots/in && touch $files/app/roots/in/f" | Out-Null
$denied = "$(docker exec $name rm -rf "$files/app/roots" 2>&1)"
Assert "the test's own premise: Sitebin's user cannot remove a folder of root's" ($denied -match "denied") "got $denied"
$r = Req "DELETE" "$origin/api/sites/$en" @("-H", "X-Edit-Password: $($n.edit_password)")
Assert "a site with a folder of root's in it is deleted" ($r.code -eq 200) "got $($r.code): $($r.body)"
$left = "$(docker exec $name sh -c "ls -A /data/sites | grep $($n.id)" 2>&1)$(docker ps -aq --filter "label=io.sitebin.site=$($n.id)")"
Assert "nothing is left of it, no helper either" (-not $left) "got $left"

$r = Req "DELETE" "$origin/api/sites/$edit" @("-H", "X-Edit-Password: $pw")
Assert "site deleted" ($r.code -eq 200) "got $($r.code)"
$nets = docker network ls -q --filter "label=io.sitebin.site=$($site.id)"
Assert "its networks are gone" (-not $nets)

Cleanup
Write-Host ""
Write-Host ("== containers E2E: {0} passed, {1} failed" -f $script:pass, $script:fail) -ForegroundColor $(if ($script:fail -eq 0) { "Green" } else { "Red" })
exit $(if ($script:fail -eq 0) { 0 } else { 1 })
