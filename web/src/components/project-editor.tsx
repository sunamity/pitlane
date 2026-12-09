import * as React from "react"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { CheckIcon, EyeIcon } from "lucide-react"
import { toast } from "sonner"
import { Button } from "@/components/ui/button"
import * as api from "@/lib/api/client"
import { ApiError } from "@/lib/api/http"
import type { ApplyResult } from "@/lib/api/types"
import { cn, scrollBox } from "@/lib/utils"

/** A unified diff with added and removed lines tinted. */
export function DiffBlock({ diff, className }: { diff: string; className?: string }) {
  if (!diff.trim()) return <p className={cn("text-xs text-muted-foreground", className)}>No changes.</p>
  return (
    <pre tabIndex={0} role="region" aria-label="Changes" className={cn("overflow-x-auto rounded-md border bg-subtle py-2 font-mono text-xs leading-5", scrollBox, className)}>
      {diff.replace(/\n$/, "").split("\n").map((l, i) => (
        <div
          key={i}
          className={cn(
            "px-3 whitespace-pre",
            l.startsWith("+++") || l.startsWith("---") ? "text-muted-foreground" : l.startsWith("+") ? "bg-st-passed/10 text-st-passed" : l.startsWith("-") ? "bg-st-failed/10 text-st-failed" : l.startsWith("@@") ? "text-brand/80" : "text-foreground/80",
          )}
        >
          {l || " "}
        </div>
      ))}
    </pre>
  )
}

export const EXAMPLE_SPEC = `project: web-app
image: registry.example.com/web-app-test:2026-12
caches:
  deps: /root/.cache/deps
env:
  CI: "true"
setup:
  - npm ci
scopes:
  unit:
    command: npm test
    cost: { cpus: 2, memory: 4GiB }
  e2e:
    command: npm run e2e
    cost: { cpus: 4, memory: 8GiB, class: full }
  run:
    allow_command: true
    cost: { cpus: 2, memory: 4GiB }
`

/** Edit a project's YAML: preview the change (dry run), then apply it as a new version. */
export function ProjectEditor({ project, initial, onApplied }: { project?: string; initial: string; onApplied?: (r: ApplyResult) => void }) {
  const qc = useQueryClient()
  const [yaml, setYaml] = React.useState(initial)
  const [preview, setPreview] = React.useState<{ yaml: string; result: ApplyResult } | null>(null)
  const [error, setError] = React.useState<ApiError | null>(null)
  React.useEffect(() => setYaml(initial), [initial])

  const name = () => project ?? /^project:\s*([^\s#]+)/m.exec(yaml)?.[1]?.replace(/^["']|["']$/g, "") ?? ""
  const run = useMutation({
    mutationFn: ({ dry }: { dry: boolean }) => {
      const n = name()
      if (!n) throw new ApiError(400, { code: "invalid_spec", message: "`project:` is required" })
      return api.projectsApply(n, yaml, dry)
    },
    onMutate: () => setError(null),
    onSuccess: (r, { dry }) => {
      if (dry) {
        setPreview({ yaml, result: r })
        return
      }
      setPreview(null)
      void qc.invalidateQueries({ queryKey: ["projects"] })
      toast(r.changed ? `Applied ${r.project.name} as version ${r.project.version}` : `No changes: ${r.project.name} stays at version ${r.project.version}`, {
        description: r.note,
      })
      onApplied?.(r)
    },
    onError: (e) => setError(e instanceof ApiError ? e : new ApiError(0, { code: "error", message: String(e) })),
  })
  const stale = preview && preview.yaml !== yaml
  return (
    <div className="grid grid-cols-1 gap-3">
      <textarea
        value={yaml}
        onChange={(e) => setYaml(e.target.value)}
        spellCheck={false}
        aria-label="Project YAML"
        className="min-h-[340px] w-full resize-y rounded-md border border-input bg-subtle p-3 font-mono text-xs leading-5 outline-none focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/50"
      />
      {error && (
        <p role="alert" className="rounded-md border border-destructive/30 bg-destructive/8 px-3 py-2 text-xs text-destructive">
          {error.message}
          {error.next && <span className="text-muted-foreground"> · Next: {error.next}</span>}
        </p>
      )}
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="outline" className="shadow-none" disabled={run.isPending} onClick={() => run.mutate({ dry: true })}>
          <EyeIcon /> Preview changes
        </Button>
        <Button size="sm" disabled={run.isPending || !preview || !!stale || !preview.result.changed} onClick={() => run.mutate({ dry: false })}>
          <CheckIcon /> Apply{preview?.result.changed ? ` as v${preview.result.project.version}` : ""}
        </Button>
        <span className="text-xs text-muted-foreground">
          {stale ? "The YAML changed since the preview; preview again." : !preview ? "Preview first: queued jobs keep the version they were submitted with." : !preview.result.changed ? "Nothing to apply." : ""}
        </span>
      </div>
      {preview && !stale && (
        <div className="grid grid-cols-1 gap-1.5">
          {preview.result.note && <p className="text-xs text-st-lost">{preview.result.note}</p>}
          <DiffBlock diff={preview.result.diff} className="max-h-[360px]" />
        </div>
      )}
    </div>
  )
}
