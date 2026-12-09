import { cn, scrollBox } from "@/lib/utils"

/** Read-only YAML with quiet highlighting: keys muted, strings normal, numbers and booleans accented. */
export function YamlBlock({ source, className }: { source: string; className?: string }) {
  return (
    <pre tabIndex={0} role="region" aria-label="YAML" className={cn("overflow-x-auto font-mono text-xs leading-5", scrollBox, className)}>
      {source.split("\n").map((line, i) => {
        const m = /^(\s*)(- )?([^:]+?):( .*)?$/.exec(line)
        if (!m) {
          const d = /^(\s*)(- )(.*)$/.exec(line)
          return (
            <div key={i}>
              {d ? (
                <>
                  {d[1]}
                  <span className="text-faint">- </span>
                  <Value v={d[3]!} />
                </>
              ) : (
                line
              )}
            </div>
          )
        }
        return (
          <div key={i}>
            {m[1]}
            {m[2] && <span className="text-faint">- </span>}
            <span className="text-muted-foreground">{m[3]}</span>
            <span className="text-faint">:</span>
            {m[4] && (
              <>
                {" "}
                <Value v={m[4].slice(1)} />
              </>
            )}
          </div>
        )
      })}
    </pre>
  )
}

function Value({ v }: { v: string }) {
  if (/^-?\d+(\.\d+)?$/.test(v) || /^(true|false|null)$/.test(v)) return <span className="text-brand">{v}</span>
  return <span className="text-foreground">{v}</span>
}
