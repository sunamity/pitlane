// A stand-in for the GitHub REST API, for web/e2e: the endpoints the server's VCS sync reads
// for one repository, with ETags (a matching If-None-Match gets 304). The spec sets its state
// with POST /_fake/state (JSON, see `state` below); run.sh starts it before the server, whose
// serve.yaml points github_api_url here.
//
//   node fake-github.mjs <port> <owner/name> <token>
import { createHash } from "node:crypto"
import { createServer } from "node:http"

const [port, repo, token] = process.argv.slice(2)
if (!port || !repo || !token) {
  console.error("usage: node fake-github.mjs <port> <owner/name> <token>")
  process.exit(2)
}

/** What the repository holds. PRs: {number, title, author, head_ref, head_sha, base_ref, state:
 * "open"|"closed", draft, labels, reviewers, created_at, updated_at, closed_at, merged_at,
 * merge_sha}; reviews by PR number: [{user, state}]; check_runs and statuses by commit:
 * [{name, status, conclusion}], [{context, state}]; tags newest first; compares by
 * "base...head": {status, commits: [{sha, message, author}], total}; commits by branch, newest
 * first. A different token makes every request answer 401. */
let state = { token, prs: [], reviews: {}, check_runs: {}, statuses: {}, tags: [], compares: {}, commits: {} }

const prJSON = (p) => ({
  number: p.number,
  title: p.title,
  html_url: `https://github.com/${repo}/pull/${p.number}`,
  state: p.state,
  draft: !!p.draft,
  user: { login: p.author },
  head: { ref: p.head_ref, sha: p.head_sha },
  base: { ref: p.base_ref ?? "main" },
  labels: (p.labels ?? []).map((name) => ({ name })),
  requested_reviewers: (p.reviewers ?? []).map((login) => ({ login })),
  requested_teams: [],
  created_at: p.created_at ?? p.updated_at,
  updated_at: p.updated_at,
  closed_at: p.closed_at ?? null,
  merged_at: p.merged_at ?? null,
  merge_commit_sha: p.merge_sha ?? null,
})

const commitJSON = (c) => ({
  sha: c.sha,
  html_url: `https://github.com/${repo}/commit/${c.sha}`,
  author: c.author ? { login: c.author } : null,
  commit: { message: c.message, author: { name: c.author ?? "someone" } },
})

function answer(path, query) {
  if (path === "") return [200, { full_name: repo, default_branch: "main" }]
  if (path === "/pulls") {
    const prs = state.prs.filter((p) => query.get("state") === "all" || p.state === query.get("state"))
    prs.sort((a, b) => Date.parse(b.updated_at) - Date.parse(a.updated_at))
    return [200, prs.map(prJSON)]
  }
  let m
  if ((m = /^\/pulls\/(\d+)$/.exec(path))) {
    const p = state.prs.find((p) => p.number === Number(m[1]))
    return p ? [200, prJSON(p)] : [404, { message: "Not Found" }]
  }
  if ((m = /^\/pulls\/(\d+)\/reviews$/.exec(path))) return [200, (state.reviews[m[1]] ?? []).map((r) => ({ user: { login: r.user }, state: r.state }))]
  if ((m = /^\/commits\/([^/]+)\/check-runs$/.exec(path))) {
    const runs = state.check_runs[m[1]] ?? []
    return [200, { total_count: runs.length, check_runs: runs }]
  }
  if ((m = /^\/commits\/([^/]+)\/status$/.exec(path))) return [200, { statuses: state.statuses[m[1]] ?? [] }]
  if (path === "/tags") return [200, state.tags.map((name, i) => ({ name, commit: { sha: String(i).padStart(40, "a") } }))]
  if ((m = /^\/compare\/(.+)$/.exec(path))) {
    const c = state.compares[decodeURIComponent(m[1])]
    return c ? [200, { status: c.status, total_commits: c.total ?? (c.commits ?? []).length, commits: (c.commits ?? []).map(commitJSON) }] : [404, { message: "Not Found" }]
  }
  if (path === "/commits") {
    const cs = state.commits[query.get("sha")]
    return cs ? [200, cs.map(commitJSON)] : [404, { message: "Not Found" }]
  }
  return [404, { message: "Not Found" }]
}

createServer((req, res) => {
  const url = new URL(req.url ?? "/", "http://localhost")
  const send = (status, body, headers = {}) => {
    res.writeHead(status, { "Content-Type": "application/json", "X-RateLimit-Remaining": "4999", "X-RateLimit-Reset": String(Math.floor(Date.now() / 1000) + 3600), ...headers })
    res.end(body)
  }
  if (req.method === "POST" && url.pathname === "/_fake/state") {
    let body = ""
    req.on("data", (d) => (body += d))
    req.on("end", () => {
      state = { token, prs: [], reviews: {}, check_runs: {}, statuses: {}, tags: [], compares: {}, commits: {}, ...JSON.parse(body) }
      send(204, "")
    })
    return
  }
  if (req.headers.authorization !== `Bearer ${state.token}`) return send(401, JSON.stringify({ message: "Bad credentials" }))
  const prefix = `/repos/${repo}`
  if (req.method !== "GET" || !url.pathname.startsWith(prefix)) return send(404, JSON.stringify({ message: "Not Found" }))
  const [status, value] = answer(url.pathname.slice(prefix.length), url.searchParams)
  const body = JSON.stringify(value)
  const etag = `"${createHash("sha256").update(body).digest("hex").slice(0, 16)}"`
  if (status === 200 && req.headers["if-none-match"] === etag) return send(304, "", { ETag: etag })
  send(status, body, status === 200 ? { ETag: etag, "github-authentication-token-expiration": "2027-06-30 12:00:00 UTC" } : {})
}).listen(Number(port), "127.0.0.1", () => console.log(`fake GitHub for ${repo} on 127.0.0.1:${port}`))
