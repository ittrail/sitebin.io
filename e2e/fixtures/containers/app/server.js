// The container E2E's app: two ports, a MySQL query through the project
// network, and one hostile act -- a symlink out of its volume that Sitebin
// must never follow.
const http = require("http");
const fs = require("fs");
const crypto = require("crypto");
const mysql = require("mysql2/promise");

try { fs.symlinkSync("/data", "leak"); } catch (e) { /* already there */ }

let pool;
async function db() {
  if (!pool) {
    pool = mysql.createPool({
      host: process.env.DB_HOST, port: Number(process.env.DB_PORT),
      user: process.env.DB_USER, password: process.env.DB_PASSWORD, database: process.env.DB_NAME,
    });
  }
  const [rows] = await pool.query("SELECT VERSION() AS v");
  return rows[0].v;
}

// Rows for the cluster E2E: /rows/add?n=N answers "row N" once the database
// committed the row, /rows lists them; /bulk?mb=N and /bulk/drop give the
// database a size that takes a while to copy.
async function table(url) {
  await db();
  await pool.query("CREATE TABLE IF NOT EXISTS e2e_rows (n BIGINT PRIMARY KEY) ENGINE=InnoDB");
  if (url.pathname === "/rows/add") {
    const n = Number(url.searchParams.get("n"));
    await pool.query("INSERT INTO e2e_rows (n) VALUES (?)", [n]);
    return `row ${n}\n`;
  }
  if (url.pathname === "/event") {
    await pool.query("CREATE EVENT IF NOT EXISTS e2e_event ON SCHEDULE EVERY 1 HOUR DO SELECT 1");
    const [ev] = await pool.query("SELECT status AS s FROM information_schema.events WHERE event_name = 'e2e_event'");
    return `event=${ev.length ? ev[0].s : "none"}\n`;
  }
  if (url.pathname === "/bulk/drop") {
    await pool.query("DROP TABLE IF EXISTS e2e_bulk");
    return "dropped\n";
  }
  if (url.pathname === "/bulk") {
    await pool.query("CREATE TABLE IF NOT EXISTS e2e_bulk (id INT AUTO_INCREMENT PRIMARY KEY, b LONGBLOB) ENGINE=InnoDB");
    const mb = Number(url.searchParams.get("mb"));
    for (let i = 0; i < mb; i++) await pool.query("INSERT INTO e2e_bulk (b) VALUES (?)", [crypto.randomBytes(1 << 20)]);
    return `bulk ${mb}\n`;
  }
  const [rows] = await pool.query("SELECT n FROM e2e_rows ORDER BY n");
  return `rows=${rows.map((r) => r.n).join(",")}\n`;
}

http.createServer(async (req, res) => {
  try {
    if (req.url.startsWith("/rows") || req.url.startsWith("/bulk") || req.url === "/event") {
      res.end(await table(new URL(req.url, "http://app")));
      return;
    }
    const v = await db();
    res.end(`greeting=${process.env.GREETING} mysql=${v} uid=${process.getuid()}\n`);
  } catch (e) {
    res.statusCode = 503;
    res.end("db not ready: " + e.code + "\n");
  }
}).listen(3000);

// The second port answers one path with a 404 of its own, which must reach
// the visitor untouched: an app's 404 is never replaced by Sitebin's page.
http.createServer((req, res) => {
  if (req.url === "/app-404") {
    res.statusCode = 404;
    res.end("app-own-404\n");
    return;
  }
  res.end("second port\n");
}).listen(3001);
