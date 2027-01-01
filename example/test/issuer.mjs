// A token issuer for run.sh, in place of the CI system's. GET /token?ref=...&sha=... returns a token, and as JSON with &json=1,
// as the CI system does. Port 8082 is a proxy to the app that stops waiting after 2 seconds.
import { createServer, request as forward } from "node:http";
import { generateKeyPairSync, sign } from "node:crypto";

const issuer = "http://localhost:9000";
const { publicKey, privateKey } = generateKeyPairSync("rsa", { modulusLength: 2048 });
const encode = (value) => Buffer.from(JSON.stringify(value)).toString("base64url");

createServer((request, response) => {
  const { pathname, searchParams } = new URL(request.url, issuer);
  if (pathname === "/keys") {
    return response.end(JSON.stringify({ keys: [{ ...publicKey.export({ format: "jwk" }), kid: "1", alg: "RS256", use: "sig" }] }));
  }
  if (pathname === "/token") {
    const now = Math.floor(Date.now() / 1000);
    const text = encode({ alg: "RS256", kid: "1" }) + "." + encode({ iss: issuer, aud: "http://app:8080", sub: "test",
      iat: now, exp: now + 300, repository: "example/app", ...Object.fromEntries(searchParams) });
    const token = text + "." + sign("RSA-SHA256", Buffer.from(text), privateKey).toString("base64url");
    return response.end(searchParams.has("json") ? JSON.stringify({ value: token }) : token);
  }
  response.end(JSON.stringify({ issuer, jwks_uri: issuer + "/keys", id_token_signing_alg_values_supported: ["RS256"] }));
}).listen(9000);

createServer((request, response) => {
  const { method, url: path, headers } = request;
  const timer = setTimeout(() => response.writeHead(504).end("gateway timeout"), 2000);
  request.pipe(forward({ host: "127.0.0.1", port: 8080, method, path, headers }, (answer) => {
    clearTimeout(timer);
    if (!response.headersSent) answer.pipe(response.writeHead(answer.statusCode, answer.headers));
  }).on("error", () => response.destroy()));
}).listen(8082);
