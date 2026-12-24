// A small app with what makes a deploy hard: a database on the volume, a secret from the environment and open streams.
import { createServer } from "node:http";
import { DatabaseSync } from "node:sqlite";

const db = new DatabaseSync(`${process.env.DATA ?? "/data"}/example.db`);
db.exec("CREATE TABLE IF NOT EXISTS visits (at TEXT NOT NULL, release TEXT NOT NULL)");
const visit = db.prepare("INSERT INTO visits VALUES (datetime(), ?)");
const count = db.prepare("SELECT count(*) AS n, count(DISTINCT release) AS releases FROM visits");
const release = process.env.SOURCE_VERSION ?? "dev";

const server = createServer((request, response) => {
  const { pathname } = new URL(request.url, "http://app");
  if (pathname === "/healthz") return response.end(`ok ${release}`);
  if (pathname === "/stream") {
    response.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-store" });
    const timer = setInterval(() => response.write(`data: ${release} ${new Date().toISOString()}\n\n`), 1000);
    return response.on("close", () => clearInterval(timer));
  }
  if (pathname !== "/") return response.writeHead(404).end();
  visit.run(release);
  const { n, releases } = count.get();
  response.writeHead(200, { "Content-Type": "application/json", "Cache-Control": "no-store" });
  // Only the secret's length: enough to see that it was read again.
  response.end(JSON.stringify({ release, visits: n, releases, secret: (process.env.EXAMPLE_SECRET ?? "").length }) + "\n");
});

server.listen(Number(process.env.PORT), "127.0.0.1");
process.on("SIGTERM", () => {
  server.close(() => { db.close(); process.exit(0); });
  setTimeout(() => server.closeAllConnections(), 5000); // Open streams.
});
