# Sitebin -- forms E2E against the real community image and a real SMTP server.
#
#   powershell -File e2e\forms.ps1 [-Image sitebin:dev]
#
# Runs Mailpit as the SMTP server on a private Docker network and checks the
# whole path: a form created over the API, the confirmation mail, confirming
# through its link (GET shows a button, POST acts), a plain HTML post with an
# attachment, the delivered mail (From, Reply-To, text only, submission.json,
# List-Unsubscribe), the JSON answer, the honeypot, a refused executable, the
# recipient's one-click stop, and logs free of submitted content. Of the captcha
# only its script is checked here; solving it and the plan caps are covered by
# the Go suite and tiers.ps1.
#
# The form's webhook is posted to hookreceiver (built here with the host's Go),
# an HTTPS server on a second Docker network. Webhooks reach public addresses
# only, and nothing in the product loosens that for a test, so this network
# uses a globally reachable special-purpose range (192.31.196.0/24, AS112) and
# Sitebin trusts the receiver's CA through SSL_CERT_FILE. The same receiver
# under a name on the ordinary, private network must stay unreachable.
param(
    [string]$Image = "sitebin:dev",
    [int]$Port = 8091,
    [int]$MailPort = 8026,
    [int]$HookPort = 8027
)

$ErrorActionPreference = "Continue"
$base = "sitebin.localtest.me"
$origin = "http://${base}:$Port"
$mailApi = "http://localhost:$MailPort/api/v1"
$name = "sitebin-forms-e2e"
$mailName = "sitebin-forms-e2e-mail"
$hookName = "sitebin-forms-e2e-hook"
$hookApi = "http://localhost:$HookPort"
$net = "sitebin-forms-e2e-net"
$pubNet = "sitebin-forms-e2e-public"
$pubRange = "192.31.196.0/24"
$vol = "sitebin-forms-e2e-data"
$caVol = "sitebin-forms-e2e-ca"
$work = Join-Path $PSScriptRoot ".work"
New-Item -ItemType Directory -Force $work | Out-Null

# Every assertion must run; the total is checked at the end. Update it when
# you add or remove one.
$ExpectedAssertions = 61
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
    $bodyFile = Join-Path $work "fb.tmp"
    Remove-Item $bodyFile -ErrorAction SilentlyContinue
    $a = @("-s", "-X", $method, "-o", $bodyFile, "-w", "%{http_code} %{redirect_url}", "--max-time", "30") + $extra + @($url)
    $out = "$(& curl.exe @a)"
    $parts = $out.Split(" ", 2)
    $body = ""; if (Test-Path $bodyFile) { $body = [IO.File]::ReadAllText($bodyFile) }
    $loc = ""; if ($parts.Count -gt 1) { $loc = $parts[1] }
    return @{ code = [int]$parts[0]; body = $body; location = $loc }
}

function JsonFile([string]$json) {
    $p = Join-Path $work ("fj" + (Get-Random) + ".json"); [IO.File]::WriteAllText($p, $json); return "@$p"
}

function MailsTo([string]$addr) {
    # The unary comma forces the array through the return boundary intact --
    # without it, PowerShell unrolls a single-element (or empty) array to a
    # bare scalar (or $null) on return, and ".Count" silently reads as $null.
    $r = Req "GET" "$mailApi/messages"
    if ($r.code -ne 200) { return , @() }
    return , @(($r.body | ConvertFrom-Json).messages | Where-Object { (@($_.To) | ForEach-Object { $_.Address }) -contains $addr })
}

function WaitMails([string]$addr, [int]$count) {
    for ($i = 0; $i -lt 20; $i++) {
        $m = MailsTo $addr
        if ($m.Count -ge $count) { return , $m }
        Start-Sleep -Milliseconds 500
    }
    return , (MailsTo $addr)
}

function Message([string]$id) { return ((Req "GET" "$mailApi/message/$id").body | ConvertFrom-Json) }

# Hooks is what the receiver was sent so far, optionally of one kind.
function Hooks([string]$kind = "") {
    $r = Req "GET" "$hookApi/requests"
    if ($r.code -ne 200) { return , @() }
    return , @(($r.body | ConvertFrom-Json).requests | Where-Object { $_ -and ($kind -eq "" -or $_.headers.'x-sitebin-event' -eq $kind) })
}

function WaitHooks([string]$kind, [int]$count) {
    for ($i = 0; $i -lt 20; $i++) {
        $h = Hooks $kind
        if ($h.Count -ge $count) { return , $h }
        Start-Sleep -Milliseconds 500
    }
    return , (Hooks $kind)
}

# Signed says whether a request carries a valid Standard Webhooks signature
# made with $secret.
function Signed($req, [string]$secret) {
    $mac = New-Object System.Security.Cryptography.HMACSHA256
    $mac.Key = [Convert]::FromBase64String($secret.Substring("whsec_".Length))
    $text = $req.headers.'webhook-id' + "." + $req.headers.'webhook-timestamp' + "." + $req.body
    $want = "v1," + [Convert]::ToBase64String($mac.ComputeHash([Text.Encoding]::UTF8.GetBytes($text)))
    return $req.headers.'webhook-signature'.Split(" ") -ccontains $want
}

function Cleanup {
    docker rm -f $name $mailName $hookName 2>$null | Out-Null
    docker network rm $net $pubNet 2>$null | Out-Null
    docker volume rm $vol $caVol 2>$null | Out-Null
}

function StartSitebin([string[]]$extra = @()) {
    docker create --name $name --network $net -p "${Port}:80" -v "${vol}:/data" -v "${caVol}:/ca:ro" `
        -e "SITEBIN_BASE_DOMAIN=${base}:$Port" -e "SITEBIN_HTTP_ONLY=true" `
        -e "SITEBIN_FORMS_SMTP_HOST=$mailName" -e "SITEBIN_FORMS_SMTP_PORT=1025" `
        -e "SITEBIN_FORMS_SMTP_FROM=forms@localtest.me" `
        -e "SSL_CERT_FILE=/ca/ca.pem" @extra `
        $Image | Out-Null
    if ($LASTEXITCODE -ne 0) { return $false }
    docker network connect $pubNet $name | Out-Null
    docker start $name | Out-Null
    for ($i = 0; $i -lt 40; $i++) {
        Start-Sleep -Milliseconds 700
        if ((Req "GET" "$origin/").code -eq 200) { return $true }
    }
    return $false
}

Write-Host "== starting Mailpit, the webhook receiver and $Image on $Port" -ForegroundColor Cyan
Cleanup
$tool = Join-Path $work "hookreceiver"
$env:GOOS = "linux"; $env:GOARCH = (docker version --format "{{.Server.Arch}}"); $env:CGO_ENABLED = "0"
Push-Location (Split-Path $PSScriptRoot)
& go build -o $tool ./e2e/hookreceiver
$built = ($LASTEXITCODE -eq 0)
Pop-Location
Remove-Item Env:\GOOS, Env:\GOARCH, Env:\CGO_ENABLED
if (-not $built) { Write-Host "go build ./e2e/hookreceiver failed" -ForegroundColor Red; exit 1 }
docker network create $net | Out-Null
docker network create --subnet $pubRange $pubNet | Out-Null
docker run -d --name $mailName --network $net -p "${MailPort}:8025" axllent/mailpit | Out-Null
# The receiver runs in the image under test only because that one is there
# already. It writes its CA before Sitebin starts and reads it.
docker create --name $hookName --user 0 --network $net --network-alias inner.example.com -p "${HookPort}:8080" `
    -v "${caVol}:/ca" --entrypoint /hookreceiver $Image -hosts "hooks.example.com,inner.example.com" -ca /ca/ca.pem | Out-Null
docker cp $tool "${hookName}:/hookreceiver" | Out-Null
docker network connect --alias hooks.example.com $pubNet $hookName | Out-Null
docker start $hookName | Out-Null
if ($LASTEXITCODE -ne 0) { Write-Host "docker run failed" -ForegroundColor Red; Cleanup; exit 1 }
$up = $false
for ($i = 0; $i -lt 40; $i++) {
    if ((Req "GET" "$hookApi/requests").code -eq 200 -and (Req "GET" "$mailApi/messages").code -eq 200) { $up = $true; break }
    Start-Sleep -Milliseconds 700
}
if ($up) { $up = StartSitebin }
Assert "containers up" $up
if (-not $up) { docker logs $name; Cleanup; exit 1 }

Write-Host "== a site and a form" -ForegroundColor Cyan
$page = Join-Path $work "forms-index.html"; [IO.File]::WriteAllText($page, "<h1>forms e2e</h1>")
$r = Req "POST" "$origin/api/sites" @("-H", "Sec-Fetch-Site: same-origin", "-F", "files=@$page;filename=index.html")
Assert "site created" ($r.code -eq 201) "$($r.code) $($r.body)"
$site = $r.body | ConvertFrom-Json
$edit = ($site.edit_url -split "/e/")[1]
$pw = @("-H", "X-Edit-Password: $($site.edit_password)")
$siteOrigin = $site.view_url.TrimEnd("/")
$post = "$siteOrigin/_sitebin/forms"

$r = Req "POST" "$origin/api/sites/$edit/forms" ($pw + @("-H", "Content-Type: application/json", "--data", (JsonFile '{"name":"Contact","recipient":"owner@example.test","files":true}')))
Assert "form created (201)" ($r.code -eq 201) "$($r.code) $($r.body)"
$forms = $r.body | ConvertFrom-Json
$key = $forms.forms[0].key
Assert "form is pending" ($forms.forms[0].status -eq "pending") "$($forms.forms[0].status)"
Assert "snippet posts to the site's own origin" ($forms.forms[0].snippet.Contains('action="/_sitebin/forms/' + $key + '"'))

Write-Host "== the recipient confirms" -ForegroundColor Cyan
$m = WaitMails "owner@example.test" 1
Assert "confirmation mail delivered" ($m.Count -eq 1) "$($m.Count)"
$conf = Message $m[0].ID
Assert "confirmation comes from Sitebin" ($conf.From.Name -eq "Sitebin") "$($conf.From.Name)"
$link = [regex]::Match($conf.Text, "http://\S+/forms/confirm\?t=\S+").Value
Assert "confirmation carries its link" ($link -ne "")

$r = Req "POST" "$post/$key" @("--data", "message=too+early")
Assert "a pending form refuses (403)" ($r.code -eq 403) "$($r.code)"
$r = Req "GET" $link
Assert "the link shows a button" ($r.code -eq 200 -and $r.body.Contains('action="/forms/confirm"')) "$($r.code)"
$r = Req "POST" "$post/$key" @("--data", "message=still+early")
Assert "opening the link did not confirm" ($r.code -eq 403) "$($r.code)"
$tok = [uri]::UnescapeDataString(($link -split "t=", 2)[1])
$r = Req "POST" "$origin/forms/confirm" @("--data-urlencode", "t=$tok")
Assert "the button confirms" ($r.code -eq 200 -and $r.body.Contains("Confirmed")) "$($r.code)"

Write-Host "== a plain HTML post with an attachment" -ForegroundColor Cyan
$att = Join-Path $work "hello.txt"; [IO.File]::WriteAllText($att, "hello attachment")
$r = Req "POST" "$post/$key" @("-F", "name=Anna", "-F", "email=anna@sender.test", "-F", "message=Hallo aus dem E2E", "-F", "cv=@$att;filename=hello.txt")
Assert "submission answers 303" ($r.code -eq 303) "$($r.code) $($r.body)"
Assert "303 goes to the thank-you page" ($r.location.EndsWith("/_sitebin/forms/$key/thanks")) "$($r.location)"
$m = WaitMails "owner@example.test" 2
Assert "submission mail delivered" ($m.Count -eq 2) "$($m.Count)"
$subId = ($m | Where-Object { $_.Subject -like "New message*" } | Select-Object -First 1).ID
$sub = Message $subId
Assert "From carries the form's name" ($sub.From.Name -eq "Contact" -and $sub.From.Address -eq "forms@localtest.me") "$($sub.From.Name) $($sub.From.Address)"
Assert "Reply-To is the submitter" ((@($sub.ReplyTo) | ForEach-Object { $_.Address }) -contains "anna@sender.test")
Assert "text part has the message" ($sub.Text.Contains("message: Hallo aus dem E2E"))
Assert "no HTML part: the mail is plain text" ($sub.HTML.Length -eq 0) "$($sub.HTML.Length)"
$files = @($sub.Attachments | ForEach-Object { $_.FileName })
Assert "attachment delivered" ($files -contains "hello.txt") "$($files -join ',')"
Assert "submission.json attached" ($files -contains "submission.json") "$($files -join ',')"
$jp = $sub.Attachments | Where-Object { $_.FileName -eq "submission.json" } | Select-Object -First 1
$j = (Req "GET" "$mailApi/message/$subId/part/$($jp.PartID)").body | ConvertFrom-Json
$order = (@($j.fields) | ForEach-Object { $_.name }) -join ","
Assert "submission.json keeps the form's order" ($order -eq "name,email,message") "$order"
Assert "submission.json names the form" ($j.form.key -eq $key -and $j.version -eq 1)
$h = (Req "GET" "$mailApi/message/$subId/headers").body | ConvertFrom-Json
$unsub = ([string]@($h.'List-Unsubscribe')[0]).Trim("<", ">")
Assert "List-Unsubscribe points at the stop page" ($unsub -match "/forms/stop\?t=") "$unsub"

Write-Host "== answers, honeypot, refusals" -ForegroundColor Cyan
$r = Req "POST" "$post/$key" @("-H", "Accept: application/json", "--data", "message=json")
Assert "JSON answer" ($r.code -eq 200 -and $r.body.Trim() -eq '{"ok":true}') "$($r.code) $($r.body)"
$before = (WaitMails "owner@example.test" 3).Count
$r = Req "POST" "$post/$key" @("--data", "message=spam&_gotcha=http%3A%2F%2Fspam.example")
Assert "honeypot looks like a success" ($r.code -eq 303) "$($r.code)"
Start-Sleep -Seconds 1
Assert "honeypot sends nothing" ((MailsTo "owner@example.test").Count -eq $before)
$exe = Join-Path $work "evil.exe"; [IO.File]::WriteAllText($exe, "MZ")
$r = Req "POST" "$post/$key" @("-F", "message=x", "-F", "cv=@$exe;filename=evil.exe")
Assert "an executable is refused (400)" ($r.code -eq 400) "$($r.code)"

Write-Host "== the captcha script" -ForegroundColor Cyan
$r = Req "GET" "$siteOrigin/_sitebin/altcha.js"
Assert "the site serves the widget with its translations" ($r.code -eq 200 -and $r.body.Contains("altcha-widget") -and $r.body.Contains("Ich bin kein Roboter")) "$($r.code)"

Write-Host "== a webhook: only public addresses, only after its code" -ForegroundColor Cyan
$json = @("-H", "Content-Type: application/json")
$formUrl = "$origin/api/sites/$edit/forms/$key"
$r = Req "PUT" $formUrl ($pw + $json + @("--data", (JsonFile '{"webhook_url":"http://hooks.example.com/in"}')))
Assert "a webhook without TLS is refused (400)" ($r.code -eq 400) "$($r.code) $($r.body)"
$r = Req "PUT" $formUrl ($pw + $json + @("--data", (JsonFile '{"webhook_url":"https://inner.example.com/in"}')))
$w = [string]@(($r.body | ConvertFrom-Json).warnings)[0]
Assert "a name on the private network gets nothing" ($r.code -eq 200 -and $w.Contains("does not lead to a public address")) "$($r.code) $w"
Assert "the receiver there saw no request" ((Hooks).Count -eq 0)
$r = Req "PUT" $formUrl ($pw + $json + @("--data", (JsonFile '{"webhook_url":"https://hooks.example.com/in?k=e2e-url-token"}')))
$hook = ($r.body | ConvertFrom-Json).forms[0].webhook
$secret = [string]$hook.secret
Assert "the webhook waits for its code" ($r.code -eq 200 -and $hook.status -eq "pending") "$($r.code) $($r.body)"
Assert "its secret is shown" ($secret.StartsWith("whsec_"))
$h = WaitHooks "verification" 1
Assert "the endpoint got one verification request" ($h.Count -eq 1 -and $h[0].path -eq "/in?k=e2e-url-token") "$($h.Count)"
Assert "the verification request is signed" (Signed $h[0] $secret)
$code = [string]($h[0].body | ConvertFrom-Json).verification_code
$r = Req "POST" "$formUrl/webhook/verify" ($pw + $json + @("--data", (JsonFile '{"code":"AAAA-AAAA"}')))
Assert "a wrong code is refused (400)" ($r.code -eq 400) "$($r.code)"
$r = Req "POST" "$formUrl/webhook/verify" ($pw + $json + @("--data", (JsonFile ('{"code":"' + $code + '"}'))))
Assert "the code makes it active" ($r.code -eq 200 -and ($r.body | ConvertFrom-Json).forms[0].webhook.status -eq "active") "$($r.code) $($r.body)"

Write-Host "== a submission goes to the recipient and the webhook" -ForegroundColor Cyan
$n = (MailsTo "owner@example.test").Count
$r = Req "POST" "$post/$key" @("-F", "name=Bert", "-F", "message=Hook aus dem E2E", "-F", "cv=@$att;filename=hello.txt")
Assert "submission with a webhook answers 303" ($r.code -eq 303) "$($r.code) $($r.body)"
$h = WaitHooks "submission" 1
Assert "the webhook got one submission" ($h.Count -eq 1) "$($h.Count)"
Assert "the submission is signed" (Signed $h[0] $secret)
$b = $h[0].body | ConvertFrom-Json
Assert "the event id is in header and body" ($b.id -and $b.id -eq $h[0].headers.'webhook-id') "$($b.id)"
Assert "an attachment is named, not sent" (@($b.files)[0].filename -eq "hello.txt" -and -not $h[0].body.Contains("hello attachment")) "$($h[0].body)"
$m = WaitMails "owner@example.test" ($n + 1)
$hm = $m | ForEach-Object { Message $_.ID } | Where-Object { $_.Text.Contains("Hook aus dem E2E") } | Select-Object -First 1
$jp = $hm.Attachments | Where-Object { $_.FileName -eq "submission.json" } | Select-Object -First 1
Assert "the webhook's body is the mail's submission.json" ($h[0].body -ceq (Req "GET" "$mailApi/message/$($hm.ID)/part/$($jp.PartID)").body)

Req "POST" "$hookApi/answer?code=302" | Out-Null
$r = Req "POST" "$formUrl/webhook/test" $pw
$t = $r.body | ConvertFrom-Json
Assert "a redirect is a failure and not followed" ($r.code -eq 200 -and -not $t.delivered -and $t.http_status -eq 302 -and (@(Hooks) | Where-Object { $_.path -eq "/elsewhere" }).Count -eq 0) "$($r.body)"
Req "POST" "$hookApi/answer?code=0" | Out-Null
$sw = [Diagnostics.Stopwatch]::StartNew()
$r = Req "POST" "$post/$key" @("--data", "message=hanging+endpoint")
Assert "an endpoint that never answers delays nobody" ($r.code -eq 303 -and $sw.Elapsed.TotalSeconds -lt 5) "$($r.code) after $($sw.Elapsed.TotalSeconds) s"
Req "POST" "$hookApi/answer?code=410" | Out-Null
$r = Req "POST" "$formUrl/webhook/test" $pw
$r = Req "GET" "$origin/api/sites/$edit/forms" $pw
$hook = ($r.body | ConvertFrom-Json).forms[0].webhook
Assert "410 Gone stops the webhook" ($hook.status -eq "stopped" -and $hook.stopped_by -eq "endpoint") "$($hook.status) $($hook.stopped_by)"
Req "POST" "$hookApi/answer?code=204" | Out-Null
$r = Req "POST" "$formUrl/webhook/code" $pw
Assert "a stopped webhook gets a new code (202)" ($r.code -eq 202) "$($r.code) $($r.body)"
$r = Req "POST" "$formUrl/webhook/verify" ($pw + $json + @("--data", (JsonFile ('{"code":"' + $code + '"}'))))
Assert "the first code does not start it again (400)" ($r.code -eq 400) "$($r.code) $($r.body)"
$r = Req "GET" "$origin/api/sites/$edit/forms" $pw
Assert "the listing has no secret" (-not $r.body.Contains($secret) -and -not $r.body.Contains("whsec_"))

$logs = (docker logs $name 2>&1 | Out-String)
Assert "logs carry no submission of the webhook's" (-not $logs.Contains("Hook aus dem E2E") -and -not $logs.Contains("hello.txt"))
Assert "logs carry no secret, code or webhook URL" (-not $logs.Contains($secret) -and -not $logs.Contains($code) -and -not $logs.Contains("e2e-url-token") -and -not $logs.Contains("hooks.example.com"))

Write-Host "== the operator closes the endpoint's range" -ForegroundColor Cyan
Req "POST" "$hookApi/answer?code=204" | Out-Null
$seen = (Hooks).Count
$firstLogs = $logs # they go with the container
docker rm -f $name | Out-Null
Assert "restarted with SITEBIN_FORMS_WEBHOOK_BLOCK" (StartSitebin @("-e", "SITEBIN_FORMS_WEBHOOK_BLOCK=$pubRange"))
$logs = (docker logs $name 2>&1 | Out-String)
Assert "the log names the closed range at startup" ($logs.Contains("private and reserved ranges, $pubRange"))
$r = Req "POST" "$formUrl/webhook/code" $pw
Assert "the endpoint is out of reach now (502)" ($r.code -eq 502 -and $r.body.Contains("does not lead to a public address")) "$($r.code) $($r.body)"
Assert "nothing arrived there" ((Hooks).Count -eq $seen)

Write-Host "== the recipient stops the form" -ForegroundColor Cyan
$r = Req "POST" $unsub @("--data", "List-Unsubscribe=One-Click")
Assert "one-click stop answers 200" ($r.code -eq 200) "$($r.code)"
$r = Req "POST" "$post/$key" @("--data", "message=after+stop")
Assert "a stopped form refuses (403)" ($r.code -eq 403) "$($r.code)"
$r = Req "GET" "$origin/api/sites/$edit/forms" $pw
Assert "the owner sees it stopped" ((($r.body | ConvertFrom-Json).forms[0].status) -eq "stopped")

$logs = $firstLogs + (docker logs $name 2>&1 | Out-String)
Assert "logs carry no submitted value" (-not $logs.Contains("Hallo aus dem E2E") -and -not $logs.Contains("anna@sender.test"))
Assert "logs carry no recipient" (-not $logs.Contains("owner@example.test"))

Cleanup
Write-Host ""
$total = $script:pass + $script:fail
if ($total -ne $ExpectedAssertions) {
    Write-Host ("  FAIL assertion count: ran {0}, expected {1} - an assertion was skipped or threw" -f $total, $ExpectedAssertions) -ForegroundColor Red
    $script:fail++
}
Write-Host ("== forms E2E: {0} passed, {1} failed" -f $script:pass, $script:fail) -ForegroundColor $(if ($script:fail -eq 0) { "Green" } else { "Red" })
exit $(if ($script:fail -eq 0) { 0 } else { 1 })
