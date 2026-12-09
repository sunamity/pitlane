import * as React from "react"
import ReactMarkdown, { type Components, defaultUrlTransform } from "react-markdown"
import remarkGfm from "remark-gfm"
import { cn, scrollBox } from "@/lib/utils"

// Job descriptions come from submitters (mostly agents), so they are untrusted. Raw HTML is
// dropped (skipHtml), images are not loaded, and links keep only http(s) and mailto targets.
const SAFE_URL = /^(https?:|mailto:)/i

function urlTransform(url: string): string {
  const u = defaultUrlTransform(url)
  return SAFE_URL.test(u) ? u : ""
}

const components: Components = {
  p: ({ children }) => <p className="my-2 first:mt-0 last:mb-0">{children}</p>,
  a: ({ href, children }) =>
    href ? (
      <a href={href} target="_blank" rel="noopener noreferrer nofollow" className="text-foreground underline decoration-foreground/25 underline-offset-[3px] hover:decoration-foreground/70">
        {children}
      </a>
    ) : (
      <span className="text-foreground">{children}</span>
    ),
  ul: ({ children }) => <ul className="my-2 list-disc space-y-0.5 pl-5 marker:text-faint">{children}</ul>,
  ol: ({ children }) => <ol className="my-2 list-decimal space-y-0.5 pl-5 marker:text-faint">{children}</ol>,
  li: ({ children }) => <li className="pl-0.5">{children}</li>,
  strong: ({ children }) => <strong className="font-semibold text-foreground">{children}</strong>,
  code: ({ children, className }) =>
    className ? (
      <code className="font-mono text-xs">{children}</code>
    ) : (
      <code className="rounded-[4px] border border-border/70 bg-muted px-1 py-px font-mono text-[0.92em] box-decoration-clone wrap-anywhere">{children}</code>
    ),
  // A code block keeps its lines and scrolls sideways inside its own box.
  pre: ({ children }) => (
    <pre tabIndex={0} role="region" aria-label="Code block" className={cn("my-2 max-w-full overflow-x-auto rounded-md border bg-subtle p-3 text-xs leading-5 wrap-normal", scrollBox)}>
      {children}
    </pre>
  ),
  h1: ({ children }) => <h3 className="mt-3 mb-1 text-sm font-semibold text-foreground first:mt-0">{children}</h3>,
  h2: ({ children }) => <h3 className="mt-3 mb-1 text-sm font-semibold text-foreground first:mt-0">{children}</h3>,
  h3: ({ children }) => <h3 className="mt-3 mb-1 text-sm font-semibold text-foreground first:mt-0">{children}</h3>,
  blockquote: ({ children }) => <blockquote className="my-2 border-l-2 pl-3 text-muted-foreground">{children}</blockquote>,
  hr: () => <hr className="my-3 border-border" />,
  // A table wider than the text scrolls sideways inside its own box; its words do not break.
  table: ({ children }) => (
    <div tabIndex={0} role="region" aria-label="Table" className={cn("my-2 max-w-full overflow-x-auto rounded-[2px]", scrollBox)} data-scroll-x>
      <table className="text-xs wrap-normal [&_td]:border [&_td]:px-2 [&_td]:py-1 [&_th]:border [&_th]:px-2 [&_th]:py-1 [&_th]:text-left">{children}</table>
    </div>
  ),
}

export function Markdown({ source, className }: { source: string; className?: string }) {
  return (
    // Long words, URLs and inline code wrap anywhere rather than widen the page.
    <div className={cn("min-w-0 text-sm leading-6 wrap-anywhere text-foreground/85", className)}>
      <ReactMarkdown remarkPlugins={[remarkGfm]} skipHtml urlTransform={urlTransform} disallowedElements={["img"]} unwrapDisallowed components={components}>
        {source}
      </ReactMarkdown>
    </div>
  )
}

/** A description that collapses to a few lines when it is long. */
export function CollapsibleMarkdown({ source, collapsedHeight = 104, className, ...rest }: { source: string; collapsedHeight?: number; className?: string } & React.HTMLAttributes<HTMLDivElement> & { "data-description"?: boolean }) {
  const ref = React.useRef<HTMLDivElement>(null)
  const [overflows, setOverflows] = React.useState(false)
  const [open, setOpen] = React.useState(false)
  React.useLayoutEffect(() => {
    const el = ref.current
    if (!el) return
    const check = () => setOverflows(el.scrollHeight > collapsedHeight + 24)
    check()
    const ro = new ResizeObserver(check)
    ro.observe(el)
    return () => ro.disconnect()
  }, [source, collapsedHeight])
  const clamped = overflows && !open
  return (
    <div className={className} {...rest}>
      <div ref={ref} className={cn("overflow-hidden", clamped && "mask-b-from-40%")} style={clamped ? { maxHeight: collapsedHeight } : undefined}>
        <Markdown source={source} />
      </div>
      {overflows && (
        <button type="button" onClick={() => setOpen((o) => !o)} className="mt-1 text-xs font-medium text-muted-foreground hover:text-foreground">
          {open ? "Show less" : "Show more"}
        </button>
      )}
    </div>
  )
}
