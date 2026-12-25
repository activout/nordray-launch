// A token issuer for run.sh, in place of the CI system's. GET /token?ref=...&sha=... returns a token.
import { createServer } from "node:http";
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
    return response.end(text + "." + sign("RSA-SHA256", Buffer.from(text), privateKey).toString("base64url"));
  }
  response.end(JSON.stringify({ issuer, jwks_uri: issuer + "/keys", id_token_signing_alg_values_supported: ["RS256"] }));
}).listen(9000);
