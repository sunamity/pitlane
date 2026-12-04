// A small YAML emitter for read-only display of JSON values (the frozen job spec, project specs).
// Keys keep their JSON names, like the server's toYAML.

const plain = /^[A-Za-z0-9_./:@+-][A-Za-z0-9_ ./:@+=-]*$/

function scalar(v: unknown): string {
  if (v === null || v === undefined) return "null"
  if (typeof v === "number" || typeof v === "boolean") return String(v)
  const s = String(v)
  if (s === "" || !plain.test(s) || /^(true|false|null|yes|no|on|off|\d.*)$/i.test(s) || s.endsWith(" ")) return JSON.stringify(s)
  return s
}

function emit(v: unknown, indent: number, out: string[]) {
  const pad = "  ".repeat(indent)
  if (Array.isArray(v)) {
    for (const item of v) {
      if (item && typeof item === "object") {
        const sub: string[] = []
        emit(item, indent + 1, sub)
        out.push(`${pad}- ${sub[0]!.trimStart()}`, ...sub.slice(1))
      } else out.push(`${pad}- ${scalar(item)}`)
    }
    return
  }
  if (v && typeof v === "object") {
    for (const [k, val] of Object.entries(v)) {
      if (val === undefined) continue
      const isObj = val && typeof val === "object"
      const empty = isObj && Object.keys(val).length === 0
      if (isObj && !empty) {
        out.push(`${pad}${k}:`)
        emit(val, indent + 1, out)
      } else out.push(`${pad}${k}: ${empty ? (Array.isArray(val) ? "[]" : "{}") : scalar(val)}`)
    }
    return
  }
  out.push(pad + scalar(v))
}

export function toYAML(v: unknown): string {
  const out: string[] = []
  emit(v, 0, out)
  return out.join("\n")
}
