// A small ANSI SGR parser: turns one log line into styled segments. Only SGR (ESC[...m) is kept;
// other escape sequences are dropped. 256-colour and truecolour codes map to the nearest of the
// 16 base colours, so every style is a class and the page needs no inline styles.

export interface Segment {
  text: string
  cls: string
}

interface Style {
  fg?: number
  bg?: number
  bold?: boolean
  dim?: boolean
  italic?: boolean
  underline?: boolean
  inverse?: boolean
}

function classes(s: Style): string {
  const fg = s.inverse ? s.bg : s.fg
  const bg = s.inverse ? (s.fg ?? 7) : s.bg
  const out: string[] = []
  if (fg !== undefined) out.push(`ansi-fg-${fg}`)
  if (bg !== undefined) out.push(`ansi-bg-${bg}`)
  if (s.bold) out.push("ansi-bold")
  if (s.dim) out.push("ansi-dim")
  if (s.italic) out.push("ansi-italic")
  if (s.underline) out.push("ansi-underline")
  return out.join(" ")
}

function from256(n: number): number {
  if (n < 16) return n
  if (n >= 232) return n < 244 ? 8 : 7
  const i = n - 16
  const r = Math.floor(i / 36) > 2 ? 1 : 0
  const g = Math.floor(i / 6) % 6 > 2 ? 1 : 0
  const b = i % 6 > 2 ? 1 : 0
  return r + g * 2 + b * 4
}

function fromRGB(r: number, g: number, b: number): number {
  return (r > 127 ? 1 : 0) + (g > 127 ? 2 : 0) + (b > 127 ? 4 : 0)
}

// eslint-disable-next-line no-control-regex
const ESC = /\x1b\[([0-9;?]*)([A-Za-z])/g

export function parseAnsi(line: string, carry: Style = {}): { segments: Segment[]; style: Style } {
  const segments: Segment[] = []
  let style: Style = { ...carry }
  let last = 0
  const push = (text: string) => {
    if (!text) return
    const cls = classes(style)
    const prev = segments[segments.length - 1]
    if (prev && prev.cls === cls) prev.text += text
    else segments.push({ text, cls })
  }
  for (const m of line.matchAll(ESC)) {
    push(line.slice(last, m.index))
    last = m.index + m[0].length
    if (m[2] !== "m") continue
    const codes = (m[1] || "0").split(";").map((c) => Number(c || 0))
    for (let i = 0; i < codes.length; i++) {
      const c = codes[i]!
      if (c === 0) style = {}
      else if (c === 1) style.bold = true
      else if (c === 2) style.dim = true
      else if (c === 3) style.italic = true
      else if (c === 4) style.underline = true
      else if (c === 7) style.inverse = true
      else if (c === 22) style.bold = style.dim = false
      else if (c === 23) style.italic = false
      else if (c === 24) style.underline = false
      else if (c === 27) style.inverse = false
      else if (c >= 30 && c <= 37) style.fg = c - 30
      else if (c === 39) style.fg = undefined
      else if (c >= 40 && c <= 47) style.bg = c - 40
      else if (c === 49) style.bg = undefined
      else if (c >= 90 && c <= 97) style.fg = c - 90 + 8
      else if (c >= 100 && c <= 107) style.bg = c - 100 + 8
      else if (c === 38 || c === 48) {
        let v: number | undefined
        if (codes[i + 1] === 5) {
          v = from256(codes[i + 2] ?? 7)
          i += 2
        } else if (codes[i + 1] === 2) {
          v = fromRGB(codes[i + 2] ?? 0, codes[i + 3] ?? 0, codes[i + 4] ?? 0)
          i += 4
        }
        if (c === 38) style.fg = v
        else style.bg = v
      }
    }
  }
  push(line.slice(last))
  return { segments, style }
}

/** The line without escape sequences, for search and copy. */
export function stripAnsi(line: string): string {
  return line.replace(ESC, "")
}
