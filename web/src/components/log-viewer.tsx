import * as React from "react"
import { useVirtualizer } from "@tanstack/react-virtual"
import { ArrowDownToLineIcon, ChevronDownIcon, ChevronUpIcon, CopyIcon, DownloadIcon, PauseIcon, PlayIcon, SearchIcon, WrapTextIcon, XIcon } from "lucide-react"
import { useCopy } from "@/components/bits"
import { Button } from "@/components/ui/button"
import { Kbd } from "@/components/ui/kbd"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { parseAnsi, stripAnsi, type Segment } from "@/lib/ansi"
import { useHotkeys } from "@/lib/hotkeys"
import { cn, scrollBox } from "@/lib/utils"

const ROW = 20

interface Parsed {
  segments: Segment[]
  plain: string
  pitlane: boolean
}

/** Parses lines incrementally: the log only grows, so only new lines are parsed. */
function useParsed(lines: string[], version: number): Parsed[] {
  const cache = React.useRef<{ src: string[]; out: Parsed[]; style: object }>({ src: [], out: [], style: {} })
  return React.useMemo(() => {
    const c = cache.current
    if (c.src !== lines || lines.length < c.out.length) {
      c.src = lines
      c.out = []
      c.style = {}
    }
    for (let i = c.out.length; i < lines.length; i++) {
      const l = lines[i]!
      const r = parseAnsi(l, c.style)
      c.style = r.style
      const plain = stripAnsi(l)
      c.out.push({ segments: r.segments, plain, pitlane: plain.startsWith("[pitlane]") })
    }
    return c.out.slice()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [lines, version])
}

function IconButton({ label, onClick, children, active, keys }: { label: string; onClick: () => void; children: React.ReactNode; active?: boolean; keys?: string }) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <Button variant="ghost" size="icon-xs" onClick={onClick} aria-label={label} aria-pressed={active} className={cn("text-muted-foreground", active && "bg-accent text-foreground")}>
          {children}
        </Button>
      </TooltipTrigger>
      <TooltipContent>
        {label}
        {keys && <Kbd>{keys}</Kbd>}
      </TooltipContent>
    </Tooltip>
  )
}

/** Highlights search matches inside the styled segments of one line. */
function LineContent({ p, query, current }: { p: Parsed; query: string; current: number | null }) {
  if (p.pitlane) {
    return (
      <>
        <span className="text-brand/80">[pitlane]</span>
        <span className="text-muted-foreground">{highlight(p.plain.slice(9), query, current, 9)}</span>
      </>
    )
  }
  if (!query) return <>{p.segments.map((s, i) => (s.cls ? <span key={i} className={s.cls}>{s.text}</span> : s.text))}</>
  let offset = 0
  return (
    <>
      {p.segments.map((s, i) => {
        const start = offset
        offset += s.text.length
        return (
          <span key={i} className={s.cls || undefined}>
            {highlight(s.text, query, current, start, p.plain)}
          </span>
        )
      })}
    </>
  )
}

function highlight(text: string, query: string, current: number | null, base: number, full?: string): React.ReactNode {
  if (!query) return text
  const lowerFull = (full ?? text).toLowerCase()
  const q = query.toLowerCase()
  const out: React.ReactNode[] = []
  let i = 0
  // Matches that start inside this piece (a match never spans two styled segments in practice).
  let m = lowerFull.indexOf(q, full ? base : 0)
  const end = full ? base + text.length : text.length
  const off = full ? base : 0
  let n = 0
  while (m !== -1 && m < end) {
    const s = m - off
    if (s >= i) {
      out.push(text.slice(i, s))
      const isCur = current !== null && m === current
      out.push(
        <mark key={n++} data-current={isCur || undefined} className={cn("rounded-[2px] bg-st-lost/30 text-inherit", isCur && "bg-st-lost/80 text-black ring-1 ring-st-lost")}>
          {text.slice(s, Math.min(s + q.length, text.length))}
        </mark>,
      )
      i = Math.min(s + q.length, text.length)
    }
    m = lowerFull.indexOf(q, m + q.length)
  }
  out.push(text.slice(i))
  return out
}

export function LogViewer({
  lines,
  version = 0,
  live,
  startAtEnd,
  notice,
  onDownload,
  className,
}: {
  lines: string[]
  version?: number
  live: boolean
  startAtEnd?: boolean
  notice?: React.ReactNode
  onDownload: () => void
  className?: string
}) {
  const parsed = useParsed(lines, version)
  const scrollRef = React.useRef<HTMLDivElement>(null)
  const searchRef = React.useRef<HTMLInputElement>(null)
  const [follow, setFollow] = React.useState(live)
  const [wrap, setWrap] = React.useState(false)
  const [query, setQuery] = React.useState("")
  const [matchIdx, setMatchIdx] = React.useState(0)
  const { copy } = useCopy()

  const matches = React.useMemo(() => {
    if (query.length < 2) return [] as { line: number; col: number }[]
    const q = query.toLowerCase()
    const out: { line: number; col: number }[] = []
    parsed.forEach((p, line) => {
      const l = p.plain.toLowerCase()
      let c = l.indexOf(q)
      while (c !== -1) {
        out.push({ line, col: c })
        c = l.indexOf(q, c + q.length)
      }
    })
    return out
  }, [parsed, query])

  const v = useVirtualizer({
    count: parsed.length,
    getScrollElement: () => scrollRef.current,
    estimateSize: () => ROW,
    overscan: 30,
    measureElement: wrap ? (el) => el.getBoundingClientRect().height : undefined,
  })

  React.useEffect(() => {
    if (follow && parsed.length) v.scrollToIndex(parsed.length - 1, { align: "end" })
  }, [follow, parsed.length, v])

  // A finished job that failed opens at the end, where the failure summary is (once, when loaded).
  const opened = React.useRef(false)
  React.useEffect(() => {
    if (opened.current || !parsed.length) return
    opened.current = true
    if (startAtEnd) v.scrollToIndex(parsed.length - 1, { align: "end" })
  }, [startAtEnd, parsed.length, v])

  const goto = (i: number) => {
    if (!matches.length) return
    const k = ((i % matches.length) + matches.length) % matches.length
    setMatchIdx(k)
    setFollow(false)
    v.scrollToIndex(matches[k]!.line, { align: "center" })
  }

  React.useEffect(() => {
    setMatchIdx(0)
    if (matches.length) {
      setFollow(false)
      v.scrollToIndex(matches[0]!.line, { align: "center" })
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [query])

  useHotkeys([
    { keys: "mod+f", handler: () => searchRef.current?.focus() },
    { keys: "f", handler: () => live && setFollow((f) => !f) },
    { keys: "w", handler: () => setWrap((w) => !w) },
  ], [live])

  const onScroll = () => {
    const el = scrollRef.current
    if (!el || !live) return
    const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight < ROW * 2
    if (!atBottom && follow) setFollow(false)
  }

  const current = matches[matchIdx]
  const gutter = String(parsed.length).length

  return (
    <div className={cn("relative flex min-h-0 flex-col overflow-hidden rounded-lg border bg-(--log-bg)", className)}>
      <div className="flex h-10 shrink-0 items-center gap-1 border-b bg-background px-2">
        <div className="relative flex h-7 min-w-0 flex-1 items-center sm:max-w-72">
          <SearchIcon className="pointer-events-none absolute left-2 size-3.5 text-muted-foreground" />
          <input
            ref={searchRef}
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                e.preventDefault()
                goto(matchIdx + (e.shiftKey ? -1 : 1))
              } else if (e.key === "Escape") {
                setQuery("")
                e.currentTarget.blur()
              }
            }}
            placeholder="Search log"
            className="h-full w-full rounded-md border border-transparent bg-transparent pr-16 pl-7 text-xs outline-none placeholder:text-muted-foreground hover:bg-hover focus:border-border focus:bg-background"
          />
          {query && (
            <span className="absolute right-1 flex items-center gap-0.5">
              <span className="px-1 text-2xs text-muted-foreground tabular">{matches.length ? `${matchIdx + 1}/${matches.length}` : "0/0"}</span>
              <button type="button" className="rounded p-0.5 text-muted-foreground hover:bg-hover hover:text-foreground" onClick={() => setQuery("")} aria-label="Clear search">
                <XIcon className="size-3" />
              </button>
            </span>
          )}
        </div>
        <IconButton label="Previous match" onClick={() => goto(matchIdx - 1)} keys="⇧↵">
          <ChevronUpIcon />
        </IconButton>
        <IconButton label="Next match" onClick={() => goto(matchIdx + 1)} keys="↵">
          <ChevronDownIcon />
        </IconButton>
        <div className="mx-1 hidden h-4 w-px bg-border sm:block" />
        <span className="hidden text-2xs text-muted-foreground tabular sm:inline">{parsed.length.toLocaleString("en-US")} lines</span>
        <div className="ml-auto flex items-center gap-0.5">
          {live && (
            <Button
              variant="ghost"
              size="xs"
              onClick={() => setFollow((f) => !f)}
              className={cn("gap-1.5 text-xs", follow ? "text-foreground" : "text-muted-foreground")}
              aria-pressed={follow}
            >
              {follow ? <PauseIcon className="size-3" /> : <PlayIcon className="size-3" />}
              <span className="hidden sm:inline">{follow ? "Following" : "Paused"}</span>
            </Button>
          )}
          <IconButton label="Wrap lines" onClick={() => setWrap((w) => !w)} active={wrap} keys="W">
            <WrapTextIcon />
          </IconButton>
          <IconButton label="Copy log" onClick={() => copy(parsed.map((p) => p.plain).join("\n"), "Log copied")}>
            <CopyIcon />
          </IconButton>
          <IconButton label="Download the whole log" onClick={onDownload}>
            <DownloadIcon />
          </IconButton>
        </div>
      </div>
      {notice && <div className="border-b bg-subtle px-3 py-1.5 text-2xs text-muted-foreground">{notice}</div>}
      <div ref={scrollRef} onScroll={onScroll} className={cn("relative min-h-0 flex-1 overflow-auto font-mono text-xs leading-5 [scrollbar-gutter:stable] focus-visible:ring-inset", scrollBox)} tabIndex={0} aria-label="Job log" data-scroll-x>
        <div className={cn("relative", !wrap && "w-max min-w-full")} style={{ height: v.getTotalSize() }}>
          {v.getVirtualItems().map((item) => {
            const p = parsed[item.index]!
            const isMatchLine = current?.line === item.index
            return (
              <div
                key={item.key}
                data-index={item.index}
                ref={wrap ? v.measureElement : undefined}
                className={cn("absolute left-0 flex w-full hover:bg-hover", isMatchLine && "bg-st-lost/10")}
                style={{ transform: `translateY(${item.start}px)`, minHeight: ROW }}
              >
                <span className="sticky left-0 z-[1] shrink-0 border-r border-border/60 bg-(--log-bg) pr-3 pl-3 text-right text-faint select-none" style={{ width: `${gutter + 3}ch` }}>
                  {item.index + 1}
                </span>
                <span className={cn("pr-6 pl-3", wrap ? "break-all whitespace-pre-wrap" : "whitespace-pre")}>
                  <LineContent p={p} query={query.length >= 2 ? query : ""} current={isMatchLine ? current!.col : null} />
                  {p.plain === "" && " "}
                </span>
              </div>
            )
          })}
        </div>
      </div>
      {live && !follow && (
        <div className="pointer-events-none absolute right-6 bottom-4">
          <Button size="xs" variant="outline" className="pointer-events-auto gap-1 bg-background shadow-sm" onClick={() => setFollow(true)}>
            <ArrowDownToLineIcon className="size-3" /> Jump to end
          </Button>
        </div>
      )}
    </div>
  )
}
