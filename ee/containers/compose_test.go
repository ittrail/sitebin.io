//go:build ee

package containers

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The operator's own example, verbatim.
const example = `services:
  app:
    image: alpine-node-22
    environment:
      NODE_ENV: development
      DB_HOST: db
      DB_PORT: 3306
      DB_USER: appuser
      DB_PASSWORD: apppassword
      DB_NAME: appdb
    volumes:
      - sitebin-rootfolder-1:/usr/src/app
    http:
      - 3000
      - "3001"
    egres: allowed

  db:
    image: mysql-8.4
    environment:
      MYSQL_ROOT_PASSWORD: rootpassword
      MYSQL_DATABASE: appdb
      MYSQL_USER: appuser
      MYSQL_PASSWORD: apppassword
    volumes:
      - sitebin-rootfolder-2:/var/lib/mysql
`

func TestParseTheExample(t *testing.T) {
	spec, err := Parse([]byte(example))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(spec.Services) != 2 {
		t.Fatalf("services = %d", len(spec.Services))
	}
	app, db := spec.Services[0], spec.Services[1]
	if app.Name != "app" || app.Image.Name != "alpine-node-22" || !app.Egress {
		t.Errorf("app = %+v", app)
	}
	if db.Egress {
		t.Error("egress defaults to denied")
	}
	if got := strings.Join(app.Env[:3], ","); got != "NODE_ENV=development,DB_HOST=db,DB_PORT=3306" {
		t.Errorf("env keeps order and raw values: %v", app.Env)
	}
	if len(app.Volumes) != 1 || app.Volumes[0] != (Volume{Folder: "sitebin-rootfolder-1", Target: "/usr/src/app"}) {
		t.Errorf("volumes = %+v", app.Volumes)
	}
	if len(app.Ports) != 2 || app.Ports[0] != 3000 || app.Ports[1] != 3001 || len(db.Ports) != 0 {
		t.Errorf("ports = %v, %v", app.Ports, db.Ports)
	}
	if got := strings.Join(spec.Endpoints(), ","); got != "app:3000,app:3001" {
		t.Errorf("endpoints = %s", got)
	}
}

// Endpoints keep the file's order, not the start order: the first one gets
// the site's own address, and that must not depend on depends_on.
func TestEndpointsInFileOrder(t *testing.T) {
	in := "services:\n  web:\n    image: alpine-node-22\n    http: 80\n    depends_on: [api]\n" +
		"  api:\n    image: alpine-node-22\n    http: [8080, 9090]\n  db:\n    image: mysql-8.4\n"
	spec, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if spec.Services[0].Name != "api" {
		t.Fatalf("start order: %s first", spec.Services[0].Name)
	}
	if got := strings.Join(spec.Endpoints(), ","); got != "web:80,api:8080,api:9090" {
		t.Errorf("endpoints = %s", got)
	}
}

func TestParseNoInterpolation(t *testing.T) {
	in := "services:\n  a:\n    image: alpine-node-22\n    environment:\n      - HOME_COPY=$HOME\n      - EMPTY=\n      - BARE\n" +
		"    command: node -e 'console.log(\"${X}\")'\n"
	spec, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	env := spec.Services[0].Env
	if env[0] != "HOME_COPY=$HOME" || env[1] != "EMPTY=" || env[2] != "BARE=" {
		t.Errorf("env = %v", env)
	}
	cmd := spec.Services[0].Command
	if len(cmd) != 3 || cmd[2] != `console.log("${X}")` {
		t.Errorf("command = %q", cmd)
	}
}

func TestParseDependsOnOrdersStart(t *testing.T) {
	spec, err := Parse([]byte(`services:
  web:
    image: alpine-node-22
    depends_on: [api]
  api:
    image: alpine-node-22
    depends_on:
      db: {condition: service_healthy}
  db:
    image: mysql-8.4
`))
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, s := range spec.Services {
		order = append(order, s.Name)
	}
	if strings.Join(order, ",") != "db,api,web" {
		t.Errorf("start order = %v", order)
	}
}

func TestParseErrors(t *testing.T) {
	svc := func(body string) string { return "services:\n  app:\n    image: alpine-node-22\n" + body }
	two := func(a, b string) string {
		return "services:\n  a:\n    image: mysql-8.4\n" + a + "  b:\n    image: mysql-8.4\n" + b
	}
	cases := map[string]struct{ in, want string }{
		"not yaml":         {"services: [", "not valid YAML"},
		"empty":            {"", "empty"},
		"no services":      {"version: '3'\n", "at least one service"},
		"unknown top":      {"services:\n  a:\n    image: mysql-8.4\nnetworks: {}\n", "networks: not supported"},
		"unknown key":      {svc("    ports: ['80:80']\n"), "services.app.ports: not supported"},
		"foreign image":    {"services:\n  a:\n    image: nginx:latest\n", `"nginx:latest" is not one of Sitebin's images`},
		"no image":         {"services:\n  a:\n    environment: {A: b}\n", "image: is required"},
		"bad name":         {"services:\n  App_1:\n    image: mysql-8.4\n", "a service name is"},
		"bad env key":      {svc("    environment: {'1X': y}\n"), "not a variable name"},
		"dup env":          {svc("    environment: [A=1, A=2]\n"), "A is set twice"},
		"nested env":       {svc("    environment: {A: {b: c}}\n"), "plain value"},
		"volume no target": {svc("    volumes: [data]\n"), "folder:/path"},
		"volume nested":    {svc("    volumes: ['a/b:/x']\n"), "is not a folder name"},
		"volume slash":     {svc("    volumes: ['a/:/x']\n"), "is not a folder name"},
		"volume dot":       {svc("    volumes: ['./a:/x']\n"), "is not a folder name"},
		"volume dot after": {svc("    volumes: ['a/.:/x']\n"), "is not a folder name"},
		"volume around":    {svc("    volumes: ['a/../b:/x']\n"), "is not a folder name"},
		"volume here":      {svc("    volumes: ['.:/x']\n"), "is not a folder name"},
		"volume dots":      {svc("    volumes: ['..a:/x']\n"), "is not a folder name"},
		"volume absolute":  {svc("    volumes: ['/a:/x']\n"), "is not a folder name"},
		"volume variable":  {svc("    volumes: ['a${X}/b:/x']\n"), "is not a folder name"},
		"volume hidden":    {svc("    volumes: ['.git:/x']\n"), "is not a folder name"},
		"volume dotdot":    {svc("    volumes: ['..:/x']\n"), "is not a folder name"},
		"volume raw":       {svc("    volumes: ['_raw:/x']\n"), "is not a folder name"},
		"volume relative":  {svc("    volumes: ['a:x']\n"), "absolute path"},
		"volume root":      {svc("    volumes: ['a:/']\n"), "absolute path"},
		"volume proc":      {svc("    volumes: ['a:/proc/x']\n"), "absolute path"},
		"volume unclean":   {svc("    volumes: ['a:/x/../y']\n"), "absolute path"},
		"volume option":    {svc("    volumes: ['a:/x:z']\n"), "ro and rw"},
		"volume twice":     {svc("    volumes: ['a:/x', 'b:/x']\n"), "mounted twice"},
		"domains gone":     {svc("    domains: ['*:3000']\n"), "list the service's HTTP ports under http:"},
		"http mapping":     {svc("    http: {a: 1}\n"), "a list of ports"},
		"http bad port":    {svc("    http: [99999]\n"), "not a port"},
		"http zero":        {svc("    http: [0]\n"), "not a port"},
		"http word":        {svc("    http: [web]\n"), "not a port"},
		"http host:port":   {svc("    http: ['80:80']\n"), "not a port"},
		"http nested":      {svc("    http: [[80]]\n"), "not a port"},
		"http twice":       {svc("    http: [80, 80]\n"), "80 is listed twice"},
		"http too many":    {svc("    http: [1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11]\n"), "at most 10 ports"},
		"egress bad":       {svc("    egress: sometimes\n"), "allowed or denied"},
		"egress twice":     {svc("    egress: allowed\n    egres: allowed\n"), "declared twice"},
		"workdir relative": {svc("    working_dir: app\n"), "absolute path"},
		"command quote":    {svc("    command: \"node 'x\"\n"), "unterminated quote"},
		"depends unknown":  {svc("    depends_on: [db]\n"), `no service named "db"`},
		"depends cycle":    {two("    depends_on: [b]\n", "    depends_on: [a]\n"), "cycle"},
	}
	for name, c := range cases {
		_, err := Parse([]byte(c.in))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to mention %q", name, err, c.want)
		}
	}
}

func TestParseCapsServices(t *testing.T) {
	var b strings.Builder
	b.WriteString("services:\n")
	for i := 0; i <= maxServices; i++ {
		fmt.Fprintf(&b, "  s%d:\n    image: mysql-8.4\n", i)
	}
	if _, err := Parse([]byte(b.String())); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Errorf("too many services: %v", err)
	}
}

func TestSplitWords(t *testing.T) {
	cases := map[string][]string{
		`npm run start`:            {"npm", "run", "start"},
		`sh -c "echo a b"`:         {"sh", "-c", "echo a b"},
		`echo 'it''s'`:             {"echo", "its"},
		`a\ b c`:                   {"a b", "c"},
		`  lots   of   space  `:    {"lots", "of", "space"},
		`node -e "console.log(1)"`: {"node", "-e", "console.log(1)"},
		`echo "$HOME" '$HOME' \$X`: {"echo", "$HOME", "$HOME", "$X"},
		`printf ""`:                {"printf", ""},
	}
	for in, want := range cases {
		got, err := splitWords(in)
		if err != nil || len(got) != len(want) || strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("splitWords(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// Every catalogue entry is offered by name in the compose file's messages,
// and the .NET image parses like any other.
func TestCatalogueAndImageNamesAgree(t *testing.T) {
	names := ImageNames()
	if len(names) != len(catalog) {
		t.Fatalf("ImageNames lists %d images, the catalogue has %d", len(names), len(catalog))
	}
	for _, n := range names {
		img, ok := Lookup(n)
		if !ok || img.Name != n || img.Repo == "" || !strings.HasPrefix(img.Digest, "sha256:") || len(img.Digest) != 71 {
			t.Errorf("%s: %+v", n, img)
		}
	}
	p, err := Parse([]byte("services:\n  web:\n    image: alpine-dotnet-10\n    http: [8080]\n    volumes: [\"app:/app\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Services[0].Image.Name != "alpine-dotnet-10" || p.Services[0].Image.Env["HOME"] != "/tmp" {
		t.Fatalf("parsed %+v", p.Services[0])
	}
}

// alpine-postgres-18 sorts with ICU unless the service says otherwise, keeps
// its data in /var/lib/postgresql, and starts the server itself.
func TestPostgresImage(t *testing.T) {
	p, err := Parse([]byte("services:\n  db:\n    image: alpine-postgres-18\n    environment:\n      POSTGRES_PASSWORD: pw\n    volumes: [\"db:/var/lib/postgresql\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	img := p.Services[0].Image
	if img.Name != "alpine-postgres-18" || img.Env["POSTGRES_INITDB_ARGS"] != "--locale-provider=icu --icu-locale=und" {
		t.Fatalf("parsed %+v", img)
	}
	if !slices.Equal(img.DataPaths, []string{"/var/lib/postgresql"}) || !slices.Equal(img.Cmd, []string{"postgres"}) {
		t.Fatalf("data paths %v, cmd %v", img.DataPaths, img.Cmd)
	}
	if img.Tmpfs["/var/run/postgresql"] == "" || img.Tmpfs["/tmp"] == "" {
		t.Fatalf("tmpfs %v", img.Tmpfs)
	}
}

// Mounting the folder where Postgres kept its data before 18 is refused with
// the path to use instead, whatever the key order; with PGDATA set the
// service chose its own path, and other images are not concerned.
func TestPostgresRefusesTheOldDataPath(t *testing.T) {
	for _, src := range []string{
		"services:\n  db:\n    image: alpine-postgres-18\n    volumes: [\"db:/var/lib/postgresql/data\"]\n",
		"services:\n  db:\n    volumes: [\"db:/var/lib/postgresql/data:rw\"]\n    image: alpine-postgres-18\n",
	} {
		_, err := Parse([]byte(src))
		if err == nil || !strings.Contains(err.Error(), "services.db.volumes") || !strings.Contains(err.Error(), "(db:/var/lib/postgresql)") {
			t.Errorf("%q: err = %v", src, err)
		}
	}
	for _, src := range []string{
		"services:\n  db:\n    image: alpine-postgres-18\n    environment: [PGDATA=/var/lib/postgresql/data]\n    volumes: [\"db:/var/lib/postgresql/data\"]\n",
		"services:\n  db:\n    image: alpine-postgres-18\n    environment: [PGDATA=/var/lib/postgresql/data/pg]\n    volumes: [\"db:/var/lib/postgresql/data/pg\"]\n",
		"services:\n  db:\n    image: mysql-8.4\n    volumes: [\"db:/var/lib/postgresql/data\"]\n",
	} {
		if _, err := Parse([]byte(src)); err != nil {
			t.Errorf("%q: %v", src, err)
		}
	}
}

// A folder mounted above the place where an image keeps its data does not hold
// that data, so a project with one does not start. It is still read, for its
// databases.
func TestCheckDataPaths(t *testing.T) {
	for vol, want := range map[string]string{
		"mysql-8.4 db:/var/lib":                     `services.db.volumes: "db:/var/lib": mysql-8.4 keeps its data in /var/lib/mysql, which this folder does not hold; mount a new, empty folder there (e.g. db-data:/var/lib/mysql), not db, which is no data folder`,
		"mysql-8.4 db:/var:ro":                      "(e.g. db-data:/var/lib/mysql)",
		"alpine-postgres-18 db:/var/lib":            "(e.g. db-data:/var/lib/postgresql)",
		"alpine-postgres-18 db:/var":                "(e.g. db-data:/var/lib/postgresql)",
		"mysql-8.4 db:/var/lib/mysql":               "",
		"mysql-8.4 db:/var/lib/mysql-files":         "",
		"mysql-8.4 db:/var/lib/mysql/sub":           "",
		"mysql-8.4 db:/var/li":                      "",
		"alpine-postgres-18 db:/var/lib/postgresql": "",
		"alpine-node-22 db:/var/lib":                "",
		"alpine-dotnet-10 db:/var":                  "",
		// A folder above is right where the data really is in it.
		"alpine-postgres-18 db:/var/lib PGDATA=/var/lib/pgdata":                                 "",
		"alpine-postgres-18 db:/var/lib PGDATA=/var/lib/pgdata/":                                "",
		"alpine-postgres-18 db:/data PGDATA=/data/pg":                                           "",
		"alpine-postgres-18 db:/var/lib PGDATA=/var/lib/postgresql/x":                           "(e.g. db-data:/var/lib/postgresql)",
		"alpine-postgres-18 db:/var/lib PGDATA=/var/lib/postgresql":                             "(e.g. db-data:/var/lib/postgresql)",
		"alpine-postgres-18 db:/var/lib PGDATA=":                                                "(e.g. db-data:/var/lib/postgresql)",
		"alpine-postgres-18 db:/var/lib,in:/var/lib/postgresql/18":                              "",
		"alpine-postgres-18 db:/var/lib,in:/var/lib/postgresql/x":                               "(e.g. db-data:/var/lib/postgresql)",
		"alpine-postgres-18 db:/var/lib,in:/var/lib/postgresql/18 PGDATA=/var/lib/postgresql/x": "(e.g. db-data:/var/lib/postgresql)",
		"mysql-8.4 db:/var/lib PGDATA=/var/lib/pgdata":                                          "(e.g. db-data:/var/lib/mysql)",
	} {
		f := strings.Fields(vol)
		volumes, _ := json.Marshal(strings.Split(f[1], ","))
		file := []byte("services:\n  db:\n    image: " + f[0] + "\n    volumes: " + string(volumes) + "\n")
		if len(f) > 2 {
			file = append(file, "    environment: ["+f[2]+"]\n"...)
		}
		spec, err := Parse(file)
		if err != nil {
			t.Errorf("%s: Parse: %v", vol, err)
			continue
		}
		if UsesDatabase(file) != (len(spec.Services[0].Image.DataPaths) > 0) {
			t.Errorf("%s: whether it has a database is not seen", vol)
		}
		err = spec.checkDataPaths()
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", vol, err, want)
		}
	}
}

// Names Sitebin needs itself are refused where a project starts, and say
// which service to rename. A name only near one is anybody's.
func TestCheckNames(t *testing.T) {
	taken := map[string]bool{"mailer": true, "docker-proxy": true}
	for name, want := range map[string]string{
		"sb-web":              `services.sb-web: a service name cannot start with "sb-"`,
		"sb-" + siteA + "-d":  "cannot start with",
		"sb-" + siteA + "-db": "cannot start with",
		"sb-" + siteA:         "cannot start with",
		"mailer":              "services.mailer: this name is reserved on this instance",
		"docker-proxy":        "services.docker-proxy: this name is reserved",
		"sb":                  "",
		"sbx":                 "",
		"my-sb-app":           "",
		"mailer-2":            "",
		"egress":              "",
		"app":                 "",
	} {
		file := []byte("services:\n  first:\n    image: alpine-node-22\n  " + name + ":\n    image: mysql-8.4\n")
		spec, err := Parse(file)
		if err != nil {
			// Reading a file stays as it was: what already runs is still
			// listed, and its databases are still known.
			t.Errorf("%s: Parse: %v", name, err)
			continue
		}
		if !UsesDatabase(file) {
			t.Errorf("%s: its database is not seen", name)
		}
		err = spec.checkNames(taken)
		if want == "" {
			if err != nil {
				t.Errorf("%s refused: %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "rename the service") {
			t.Errorf("%s: %v, want %q", name, err, want)
		}
	}
}

func TestHostOf(t *testing.T) {
	for in, want := range map[string]string{
		"unix:///var/run/docker.sock": "",
		"tcp://docker-proxy:2375":     "docker-proxy",
		"https://Billing:8443/api":    "billing",
		"http://user:pw@mailer/x":     "mailer",
		"mailer":                      "mailer",
		"mailer.":                     "mailer",
		"node-b:8443":                 "node-b",
		"smtp.example.com:587":        "smtp.example.com",
		"[2001:db8::1]:8443":          "2001:db8::1",
		"192.0.2.7":                   "192.0.2.7",
		"":                            "",
		"http://bad host/":            "",
	} {
		if got := hostOf(in); got != want {
			t.Errorf("hostOf(%q) = %q, want %q", in, got, want)
		}
	}
}
