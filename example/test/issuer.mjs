// A token issuer for run.sh, in place of the CI system's. GET /token?ref=...&sha=... returns a token, and as JSON with &json=1,
// as the CI system does. Ports 8082 and 8083 are proxies to the app that stop waiting after 2 seconds: the first answers 504,
// the second drops the connection.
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

const proxy = (giveUp) => createServer((request, response) => {
  const { method, url: path, headers } = request;
  const timer = setTimeout(() => giveUp(response), 2000);
  request.pipe(forward({ host: "127.0.0.1", port: 8080, method, path, headers }, (answer) => {
    clearTimeout(timer);
    if (!response.headersSent && !response.destroyed) answer.pipe(response.writeHead(answer.statusCode, answer.headers));
  }).on("error", () => response.destroy()));
});
proxy((response) => response.writeHead(504).end("gateway timeout")).listen(8082);
proxy((response) => response.destroy()).listen(8083);
