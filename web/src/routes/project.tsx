import * as React from "react"
import { Link, useNavigate, useParams, useSearch } from "@tanstack/react-router"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { ChevronRightIcon, RotateCcwIcon } from "lucide-react"
import { toast } from "sonner"
import { Avatar, CopyButton } from "@/components/bits"
import { BuildSpecLine, currentImages, ImageState } from "@/components/image-status"
import { DiffBlock, ProjectEditor } from "@/components/project-editor"
import { Page } from "@/components/shell"
import { DataTable } from "@/components/simple-table"
import { YamlBlock } from "@/components/yaml-block"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import { Button } from "@/components/ui/button"
import { Skeleton } from "@/components/ui/skeleton"
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { useNow } from "@/hooks/use-now"
import * as api from "@/lib/api/client"
import { q } from "@/lib/api/queries"
import { parseSize, readyLabel, type ProjectSpec, type ProjectVersion } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { formatAgo, formatBytes, formatCpus, formatDateTime } from "@/lib/format"
import { useSession } from "@/lib/session"
import { cn } from "@/lib/utils"

export interface ProjectSearch {
  tab?: "config" | "history" | "apply"
  from?: number
}

function Version({ v, current, now, canRollback, onRollback }: { v: ProjectVersion; current: boolean; now: number; canRollback: boolean; onRollback: () => void }) {
  const [open, setOpen] = React.useState(current)
  return (
    <li className="border-b border-border/60 last:border-0">
      <div className="flex items-center gap-3 px-4 py-2.5">
        <button type="button" onClick={() => setOpen((o) => !o)} className="flex min-w-0 flex-1 items-center gap-2 text-left text-sm" aria-expanded={open}>
          <ChevronRightIcon className={cn("size-3.5 shrink-0 text-muted-foreground transition-transform", open && "rotate-90")} />
          <span className="font-medium tabular">v{v.version}</span>
          {current && <span className="rounded-[4px] border border-brand/40 px-1 text-2xs text-brand">current</span>}
          <span className="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
            <Avatar name={v.applied_by} /> <span className="truncate">{v.applied_by}</span>
          </span>
          <span className="text-xs text-muted-foreground" title={formatDateTime(v.applied_at)}>
            {formatAgo(v.applied_at, now)}
          </span>
        </button>
        {canRollback && !current && (
          <Button size="xs" variant="outline" className="shadow-none" onClick={onRollback}>
            <RotateCcwIcon /> Roll back to v{v.version}
          </Button>
        )}
      </div>
      {open && <DiffBlock diff={v.diff} className="mx-4 mb-3 max-h-[420px]" />}
    </li>
  )
}

function hasBuild(spec: ProjectSpec): boolean {
  return !!spec.build || Object.values(spec.scopes ?? {}).some((s) => !!s.build || Object.values(s.services ?? {}).some((v) => !!v.build))
}

/** The image the project's latest submit asked for, per platform: built, building on a machine, or missing. */
function ProjectImages({ project, now, builds }: { project: string; now: number; builds: boolean }) {
  const images = useQuery({ ...q.images(project), enabled: builds })
  if (!builds) return null
  const cur = currentImages(images.data ?? [])
  return (
    <div className="rounded-lg border bg-card" data-testid="project-images">
      <div className="flex items-center justify-between gap-3 border-b px-4 py-2">
        <span className="min-w-0 text-xs font-medium text-muted-foreground">Image · built by the machines, shared through the server</span>
        <Link to="/images" search={{ project }} className="shrink-0 text-xs text-muted-foreground hover:text-foreground hover:underline">
          All images
        </Link>
      </div>
      {images.isPending ? (
        <Skeleton className="m-4 h-10" />
      ) : cur.length === 0 ? (
        <p className="px-4 py-3 text-sm text-muted-foreground">No job has asked for an image yet: the first one builds it.</p>
      ) : (
        <ul className="divide-y divide-border/60">
          {cur.map((im) => (
            <li key={im.platform} className="flex flex-wrap items-center gap-x-4 gap-y-1 px-4 py-2 text-sm" data-image-platform={im.platform}>
              <span className="w-24 text-xs text-muted-foreground">{im.platform}</span>
              <ImageState im={im} />
              <span className="font-mono text-xs text-muted-foreground" title={im.tag}>
                {im.key.slice(0, 12)}
              </span>
              {im.built_at && (
                <span className="text-xs text-muted-foreground">
                  {formatAgo(im.built_at, now)} on {im.built_by}
                </span>
              )}
            </li>
          ))}
        </ul>
      )}
    </div>
  )
}

export function ProjectPage() {
  const { name } = useParams({ from: "/app/projects/$name" })
  const search = useSearch({ from: "/app/projects/$name" })
  const navigate = useNavigate()
  const now = useNow(30_000)
  const qc = useQueryClient()
  const { can } = useSession()
  const hist = useQuery(q.history(name))
  const [rollback, setRollback] = React.useState<ProjectVersion | null>(null)
  const roll = useMutation({
    mutationFn: (v: number) => api.projectsRollback(name, v),
    onSuccess: (r) => {
      void qc.invalidateQueries({ queryKey: ["projects"] })
      toast(`Rolled ${name} back: now version ${r.project.version}`)
    },
    onError: (e) => toastError(e, "Rollback failed"),
  })
  const tab = search.tab ?? "config"
  const setTab = (t: string) => navigate({ to: "/projects/$name", params: { name }, search: { tab: t as ProjectSearch["tab"] }, replace: true })
  const cur = hist.data?.[0]

  return (
    <Page crumbs={[{ label: "Projects", to: "/projects" }, { label: name }]}>
      <div className="mx-auto max-w-[1120px] px-4 py-5 md:px-6">
        {hist.isError ? (
          <p className="py-16 text-center text-sm text-muted-foreground">{(hist.error as Error).message}</p>
        ) : !cur ? (
          <Skeleton className="h-64 rounded-lg" />
        ) : (
          <>
            <div className="mb-4 flex flex-wrap items-end justify-between gap-3">
              <div className="min-w-0">
                <h1 className="flex items-center gap-2 text-base font-semibold">
                  {name} <span className="rounded-[4px] border px-1 text-2xs font-normal text-muted-foreground tabular">v{cur.version}</span>
                </h1>
                <p className="mt-0.5 truncate text-muted-foreground">
                  {cur.spec.build ? <BuildSpecLine build={cur.spec.build} /> : <span className="font-mono text-xs">{cur.spec.image ?? "image per scope"}</span>}
                </p>
              </div>
              <span className="flex items-center gap-1.5 text-xs text-muted-foreground">
                <Avatar name={cur.applied_by} /> {cur.applied_by} applied {formatAgo(cur.applied_at, now)}
              </span>
            </div>
            <Tabs value={tab} onValueChange={setTab} className="gap-4">
              <TabsList>
                <TabsTrigger value="config">Configuration</TabsTrigger>
                <TabsTrigger value="history">History · {hist.data!.length}</TabsTrigger>
                {can("admin") && <TabsTrigger value="apply">Edit</TabsTrigger>}
              </TabsList>
              <TabsContent value="config" className="grid grid-cols-1 gap-4">
                <ProjectImages project={name} now={now} builds={hasBuild(cur.spec)} />
                <DataTable head={["Scope", "Command", "Image", "Cost", "Services", "Requires"]} label="Scopes">
                  {Object.entries(cur.spec.scopes ?? {}).map(([sname, s]) => (
                    <tr key={sname}>
                      <td className="font-medium">{sname}</td>
                      <td className="max-w-[420px] truncate font-mono text-xs text-muted-foreground">{s.allow_command ? <span className="italic">any command (pitlane run)</span> : s.command}</td>
                      <td className="max-w-[240px] truncate text-xs text-muted-foreground">
                        {s.build ? <BuildSpecLine build={s.build} /> : s.image ? <span className="font-mono">{s.image}</span> : "project's"}
                      </td>
                      <td className="text-xs tabular">
                        {formatCpus(s.cost.cpus)} CPU · {formatBytes(parseSize(s.cost.memory))}
                        {s.cost.class && <span className="ml-1.5 rounded-[4px] bg-muted px-1 text-2xs text-muted-foreground">class {s.cost.class}</span>}
                      </td>
                      <td className="text-xs text-muted-foreground">
                        {Object.keys(s.services ?? {}).length
                          ? Object.entries(s.services ?? {}).map(([svc, def], i) => (
                              <React.Fragment key={svc}>
                                {i > 0 && ", "}
                                <span className="text-foreground/85">{svc}</span>
                                {def.ready && <span className="ml-1 text-2xs text-faint" title="Readiness check: the job waits until it passes">{readyLabel(def.ready)}</span>}
                              </React.Fragment>
                            ))
                          : "—"}
                      </td>
                      <td className="text-xs text-muted-foreground">{(s.requires ?? []).join(", ") || "—"}</td>
                    </tr>
                  ))}
                </DataTable>
                <div className="rounded-lg border bg-card">
                  <div className="flex items-center justify-between border-b px-4 py-2">
                    <span className="text-xs font-medium text-muted-foreground">YAML · v{cur.version}</span>
                    <CopyButton text={cur.yaml} label="Copy YAML" message="YAML copied" />
                  </div>
                  <YamlBlock source={cur.yaml.replace(/\n$/, "")} className="max-h-[520px] p-4" />
                </div>
              </TabsContent>
              <TabsContent value="history">
                <ol className="rounded-lg border bg-card">
                  {hist.data!.map((v) => (
                    <Version key={v.version} v={v} current={v.version === cur.version} now={now} canRollback={can("admin")} onRollback={() => setRollback(v)} />
                  ))}
                </ol>
              </TabsContent>
              {can("admin") && (
                <TabsContent value="apply">
                  <ProjectEditor project={name} initial={cur.yaml} onApplied={() => setTab("history")} />
                </TabsContent>
              )}
            </Tabs>
          </>
        )}
      </div>
      <AlertDialog open={!!rollback} onOpenChange={(o) => !o && setRollback(null)}>
        <AlertDialogContent className="sm:max-w-md">
          <AlertDialogHeader>
            <AlertDialogTitle className="text-base">Roll back to v{rollback?.version}?</AlertDialogTitle>
            <AlertDialogDescription>
              This applies v{rollback?.version}&apos;s configuration as a new version. Queued and running jobs keep the version they were submitted with.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel size="sm">Cancel</AlertDialogCancel>
            <AlertDialogAction size="sm" onClick={() => rollback && roll.mutate(rollback.version)}>
              Roll back
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </Page>
  )
}
