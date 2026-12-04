// The one place that talks HTTP. The browser is authenticated by the HttpOnly session cookie;
// state-changing requests add the session's CSRF token (from GET /v1/session) as X-Pitlane-CSRF.
import type { ApiErrorBody } from "./types"

export class ApiError extends Error {
  code: string
  next?: string
  status: number
  constructor(status: number, body: ApiErrorBody) {
    super(body.message || `request failed (${status})`)
    this.code = body.code || "error"
    this.next = body.next || undefined
    this.status = status
  }
}

let csrf = ""
export function setCsrf(token: string) {
  csrf = token
}

type Listener = () => void
const unauthorized = new Set<Listener>()
/** Called when a request comes back 401: the session ended (logout elsewhere, token revoked). */
export function onUnauthorized(fn: Listener) {
  unauthorized.add(fn)
  return () => {
    unauthorized.delete(fn)
  }
}

export type Query = Record<string, string | number | boolean | string[] | undefined | null>

export function url(path: string, query?: Query): string {
  const q = new URLSearchParams()
  for (const [k, v] of Object.entries(query ?? {})) {
    if (v === undefined || v === null || v === "") continue
    if (Array.isArray(v)) {
      if (v.length) q.set(k, v.join(","))
    } else q.set(k, String(v))
  }
  const s = q.toString()
  return s ? `${path}?${s}` : path
}

export interface RequestOptions {
  query?: Query
  body?: unknown
  signal?: AbortSignal
  /** Don't report a 401 to the session listeners (the login and session probes). */
  quiet401?: boolean
}

const write = (method: string) => method !== "GET" && method !== "HEAD"

/** Re-reads the CSRF token (GET /v1/session): a proxy login's token changes when the server restarts. */
async function refreshCsrf(): Promise<boolean> {
  const res = await fetch("/v1/session", { headers: { Accept: "application/json" }, credentials: "same-origin" })
  if (!res.ok) return false
  const fresh = ((await res.json()) as { csrf?: string }).csrf ?? ""
  if (!fresh || fresh === csrf) return false
  csrf = fresh
  return true
}

async function csrfRefused(res: Response): Promise<boolean> {
  try {
    const body = (await res.clone().json()) as Partial<ApiErrorBody>
    return (body.message ?? "").includes("X-Pitlane-CSRF")
  } catch {
    return false
  }
}

export async function raw(method: string, path: string, o: RequestOptions = {}, retried = false): Promise<Response> {
  const headers: Record<string, string> = { Accept: "application/json" }
  if (o.body !== undefined) headers["Content-Type"] = "application/json"
  if (write(method) && csrf) headers["X-Pitlane-CSRF"] = csrf
  const res = await fetch(url(path, o.query), {
    method,
    headers,
    body: o.body === undefined ? undefined : JSON.stringify(o.body),
    credentials: "same-origin",
    signal: o.signal,
  })
  if (res.status === 403 && write(method) && !retried && (await csrfRefused(res)) && (await refreshCsrf())) {
    return raw(method, path, o, true)
  }
  if (!res.ok) {
    let body: ApiErrorBody = { code: "error", message: `${method} ${path}: ${res.status} ${res.statusText}` }
    try {
      const j = (await res.json()) as Partial<ApiErrorBody>
      if (j && typeof j.message === "string") body = { code: j.code ?? "error", message: j.message, next: j.next }
    } catch {
      /* not JSON */
    }
    if (res.status === 401 && !o.quiet401) unauthorized.forEach((fn) => fn())
    throw new ApiError(res.status, body)
  }
  return res
}

export async function json<T>(method: string, path: string, o: RequestOptions = {}): Promise<T> {
  const res = await raw(method, path, o)
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}
