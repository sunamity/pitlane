// Follows a job's log through logs.get: raw bytes from a byte offset, long-polled while the job
// runs. Bytes are decoded as a stream (a UTF-8 sequence may span two reads) and split into lines;
// the last, unfinished line is held back until its newline arrives (or the job ends).
import * as React from "react"
import * as api from "@/lib/api/client"
import { isFinal } from "@/lib/api/types"

/** At most this much of a long log is loaded at first; the download has all of it. */
export const LOG_TAIL = 4 << 20
const BEYOND = 2 ** 62

export interface JobLog {
  lines: string[]
  version: number // changes whenever lines grew
  state: string
  attempt: number
  skipped: number // bytes before the loaded tail
  loading: boolean
  error: unknown
}

export function useJobLog(id: string, enabled: boolean): JobLog {
  const [snap, setSnap] = React.useState<JobLog>({ lines: [], version: 0, state: "", attempt: 0, skipped: 0, loading: true, error: null })
  React.useEffect(() => {
    if (!enabled) return
    const ctl = new AbortController()
    const lines: string[] = []
    const decoder = new TextDecoder("utf-8")
    let partial = ""
    let dropFirst = false
    let version = 0
    let frame = 0
    let state = ""
    let attempt = 0
    let skipped = 0
    const publish = (loading: boolean, error: unknown = null) => {
      cancelAnimationFrame(frame)
      frame = requestAnimationFrame(() => setSnap({ lines, version: ++version, state, attempt, skipped, loading, error }))
    }
    const append = (bytes: Uint8Array, end: boolean) => {
      const text = partial + decoder.decode(bytes, { stream: !end })
      const parts = text.split("\n")
      partial = parts.pop() ?? ""
      if (dropFirst && parts.length) {
        parts.shift() // the tail starts mid-line
        dropFirst = false
      }
      for (const p of parts) lines.push(p.endsWith("\r") ? p.slice(0, -1) : p)
      if (end && partial) {
        lines.push(partial)
        partial = ""
      }
    }
    const run = async () => {
      const probe = await api.logsGet(id, BEYOND, { signal: ctl.signal })
      state = probe.state
      attempt = probe.attempt
      let size = probe.size
      let offset = Math.max(0, size - LOG_TAIL)
      skipped = offset
      dropFirst = offset > 0
      while (offset < size) {
        const c = await api.logsGet(id, offset, { signal: ctl.signal })
        if (!c.bytes.length) break
        offset += c.bytes.length
        size = Math.max(size, c.size)
        state = c.state
        append(c.bytes, false)
      }
      publish(!isFinal(state))
      while (!isFinal(state)) {
        const c = await api.logsGet(id, offset, { waitMs: 25_000, state, signal: ctl.signal })
        offset += c.bytes.length
        state = c.state || state
        attempt = c.attempt || attempt
        append(c.bytes, false)
        publish(!isFinal(state))
      }
      // Final: read whatever the last poll did not return, then flush the unfinished line.
      for (;;) {
        const c = await api.logsGet(id, offset, { signal: ctl.signal })
        if (!c.bytes.length) break
        offset += c.bytes.length
        append(c.bytes, false)
      }
      append(new Uint8Array(), true)
      publish(false)
    }
    const loop = async () => {
      for (let tries = 0; !ctl.signal.aborted; tries++) {
        try {
          await run()
          return
        } catch (e) {
          if (ctl.signal.aborted) return
          publish(true, e)
          lines.length = 0
          partial = ""
          await new Promise((r) => setTimeout(r, Math.min(10_000, 1000 * 2 ** tries)))
        }
      }
    }
    void loop()
    return () => {
      ctl.abort()
      cancelAnimationFrame(frame)
    }
  }, [id, enabled])
  return snap
}

/** The whole log as a file: every chunk from offset 0. */
export async function downloadLog(id: string, filename: string) {
  const parts: Uint8Array[] = []
  let offset = 0
  for (;;) {
    const c = await api.logsGet(id, offset)
    if (!c.bytes.length) break
    parts.push(c.bytes)
    offset += c.bytes.length
    if (offset >= c.size) break
  }
  saveBlob(new Blob(parts as BlobPart[], { type: "text/plain;charset=utf-8" }), filename)
}

export function saveBlob(blob: Blob, filename: string) {
  const url = URL.createObjectURL(blob)
  const a = document.createElement("a")
  a.href = url
  a.download = filename
  document.body.append(a)
  a.click()
  a.remove()
  setTimeout(() => URL.revokeObjectURL(url), 1000)
}
