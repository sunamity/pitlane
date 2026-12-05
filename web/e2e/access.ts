// A stand-in for a Cloudflare Access team: a locally generated RSA key, its JWKS on the port the
// server's serve.yaml names (certs_url), and RS256 assertions signed with it.
import { createPrivateKey, generateKeyPairSync, sign, type KeyObject } from "node:crypto"
import { existsSync, readFileSync, writeFileSync } from "node:fs"
import { createServer, type Server } from "node:http"
import { env } from "./pitlane"

const TEAM = "example.cloudflareaccess.com"
const KID = "web-e2e-key"

export class AccessTeam {
  private key: KeyObject
  private server?: Server

  /** keyFile (PEM) keeps the team's key for the whole run: the server caches keys by key id, so
   * a retried test (a new worker) must sign with the same key. Without one, a new key: a forger. */
  constructor(
    private audience: string,
    keyFile?: string,
  ) {
    if (keyFile && existsSync(keyFile)) {
      this.key = createPrivateKey(readFileSync(keyFile))
      return
    }
    this.key = generateKeyPairSync("rsa", { modulusLength: 2048 }).privateKey
    if (keyFile) writeFileSync(keyFile, this.key.export({ format: "pem", type: "pkcs8" }), { mode: 0o600 })
  }

  /** Serves the key set on 127.0.0.1:port at /cdn-cgi/access/certs. */
  async listen(port: number): Promise<void> {
    const jwk = { ...this.key.export({ format: "jwk" }), kid: KID, alg: "RS256", use: "sig" }
    const pub = { kid: jwk.kid, kty: jwk.kty, alg: jwk.alg, use: jwk.use, n: jwk.n, e: jwk.e }
    this.server = createServer((req, res) => {
      if (req.url !== "/cdn-cgi/access/certs") {
        res.writeHead(404).end()
        return
      }
      res.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify({ keys: [pub] }))
    })
    await new Promise<void>((resolve, reject) => {
      this.server!.once("error", reject)
      this.server!.listen(port, "127.0.0.1", resolve)
    })
  }

  async close(): Promise<void> {
    await new Promise((resolve) => this.server?.close(resolve) ?? resolve(undefined))
  }

  /** An assertion for email, valid for an hour, as Access puts in Cf-Access-Jwt-Assertion. */
  assertion(email: string): string {
    const now = Math.floor(Date.now() / 1000)
    const b64 = (v: unknown) => Buffer.from(JSON.stringify(v)).toString("base64url")
    const head = `${b64({ alg: "RS256", kid: KID, typ: "JWT" })}.${b64({
      aud: [this.audience],
      iss: `https://${TEAM}`,
      email,
      sub: "web-e2e",
      type: "app",
      iat: now,
      nbf: now,
      exp: now + 3600,
    })}`
    return `${head}.${sign("sha256", Buffer.from(head), this.key).toString("base64url")}`
  }
}

// One Access team for the whole run (run.sh's), its key kept in a file: the server caches the key
// by key id, so a second key under the same id (another team, or a retry in a new worker) would
// not verify. Shared by the specs of a worker; closeAccessTeam ends its key server.
let team: AccessTeam | undefined
export async function accessTeam(): Promise<AccessTeam> {
  if (!team) {
    team = new AccessTeam(env("PITLANE_E2E_ACCESS_AUD"), env("PITLANE_E2E_ACCESS_KEY"))
    await team.listen(Number(env("PITLANE_E2E_JWKS_PORT")))
  }
  return team
}

export async function closeAccessTeam() {
  await team?.close()
  team = undefined
}
