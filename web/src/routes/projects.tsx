import * as React from "react"
import { Link } from "@tanstack/react-router"
import { useQuery } from "@tanstack/react-query"
import { ChevronRightIcon, FolderGit2Icon, PlusIcon } from "lucide-react"
import { Avatar } from "@/components/bits"
import { LoadError } from "@/components/load-error"
import { EXAMPLE_SPEC, ProjectEditor } from "@/components/project-editor"
import { Page } from "@/components/shell"
import { PageTitle } from "@/components/simple-table"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Skeleton } from "@/components/ui/skeleton"
import { useNow } from "@/hooks/use-now"
import { q } from "@/lib/api/queries"
import { parseSize, type Project } from "@/lib/api/types"
import { formatAgo, formatBytes, formatCpus } from "@/lib/format"
import { useSession } from "@/lib/session"

function ProjectRow({ p, now }: { p: Project; now: number }) {
  const scopes = Object.entries(p.spec.scopes ?? {})
  return (
    <Link
      to="/projects/$name"
      params={{ name: p.name }}
      className="group grid grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-x-4 gap-y-1 border-b border-border/60 px-4 py-3 last:border-0 hover:bg-hover"
    >
      <span className="flex size-8 items-center justify-center rounded-md border bg-subtle text-muted-foreground">
        <FolderGit2Icon className="size-4" />
      </span>
      <span className="min-w-0">
        <span className="flex items-center gap-2">
          <span className="text-sm font-medium">{p.name}</span>
          <span className="rounded-[4px] border px-1 text-2xs text-muted-foreground tabular">v{p.version}</span>
          <span className="hidden min-w-0 truncate font-mono text-xs text-muted-foreground sm:inline">{p.spec.image}</span>
        </span>
        <span className="mt-1 flex flex-wrap gap-1.5">
          {scopes.map(([name, s]) => (
            <span key={name} className="inline-flex h-5 items-center gap-1 rounded-[5px] border px-1.5 text-2xs" title={s.command ?? "any command"}>
              <span className="text-foreground/85">{name}</span>
              <span className="text-muted-foreground tabular">
                {formatCpus(s.cost.cpus)}·{formatBytes(parseSize(s.cost.memory)).replace(" ", "")}
              </span>
            </span>
          ))}
        </span>
      </span>
      <span className="flex items-center gap-3 text-xs text-muted-foreground">
        <span className="hidden items-center gap-1.5 md:flex">
          <Avatar name={p.applied_by} /> {p.applied_by} · {formatAgo(p.applied_at, now)}
        </span>
        <ChevronRightIcon className="size-4 text-faint group-hover:text-foreground" />
      </span>
    </Link>
  )
}

export function ProjectsPage() {
  const now = useNow(30_000)
  const projects = useQuery(q.projects())
  const { can } = useSession()
  const [creating, setCreating] = React.useState(false)
  const list = (projects.data ?? []).slice().sort((a, b) => a.name.localeCompare(b.name))
  return (
    <Page crumbs={[{ label: "Projects" }]}>
      <div className="mx-auto max-w-[1120px] px-4 py-5 md:px-6">
        <PageTitle title="Projects" sub="Each project brings its image and scopes. Jobs freeze the version they were submitted with.">
          {can("admin") && (
            <Button size="sm" onClick={() => setCreating(true)}>
              <PlusIcon /> New project
            </Button>
          )}
        </PageTitle>
        {projects.isError ? (
          <LoadError error={projects.error} what="projects" />
        ) : projects.isPending ? (
          <Skeleton className="h-40 rounded-lg" />
        ) : list.length === 0 ? (
          <div className="flex flex-col items-center gap-2 rounded-lg border border-dashed px-6 py-16 text-center">
            <FolderGit2Icon className="size-6 text-faint" />
            <p className="text-sm font-medium">No projects yet</p>
            <p className="max-w-sm text-sm text-muted-foreground">A project names the image jobs run in and the scopes (commands and their cost) they can run.</p>
            {can("admin") && (
              <Button size="sm" className="mt-2" onClick={() => setCreating(true)}>
                <PlusIcon /> New project
              </Button>
            )}
          </div>
        ) : (
          <div className="rounded-lg border bg-card">{list.map((p) => <ProjectRow key={p.name} p={p} now={now} />)}</div>
        )}
      </div>
      <Dialog open={creating} onOpenChange={setCreating}>
        <DialogContent className="max-h-[calc(100svh-2rem)] grid-cols-[minmax(0,1fr)] overflow-y-auto sm:max-w-3xl">
          <DialogHeader>
            <DialogTitle className="text-base">New project</DialogTitle>
            <DialogDescription>The same YAML `pitlane projects apply` reads. Preview it, then apply it as version 1.</DialogDescription>
          </DialogHeader>
          <ProjectEditor initial={EXAMPLE_SPEC} onApplied={() => setCreating(false)} />
        </DialogContent>
      </Dialog>
    </Page>
  )
}
