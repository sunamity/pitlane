// File an issue (issues.create) from the Issues pages, the command palette or `c` there. Screenshots
// pasted or dropped into the description are attached to the new issue's body.
import * as React from "react"
import { useNavigate } from "@tanstack/react-router"
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query"
import { ChevronDownIcon, FolderGit2Icon, TagIcon } from "lucide-react"
import { toast } from "sonner"
import { Avatar } from "@/components/bits"
import { failedText, PendingFiles, uploadAll, useFileDrop, usePendingFiles } from "@/components/issue-composer"
import { IssueStatusIcon, PriorityIcon } from "@/components/issue-icons"
import { AssigneePicker, LabelsPicker, PriorityMenu, StatusMenu } from "@/components/issue-pickers"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { DropdownMenu, DropdownMenuContent, DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuTrigger } from "@/components/ui/dropdown-menu"
import { Input } from "@/components/ui/input"
import { Kbd } from "@/components/ui/kbd"
import { Textarea } from "@/components/ui/textarea"
import * as api from "@/lib/api/client"
import { q } from "@/lib/api/queries"
import type { Issue } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { plural } from "@/lib/format"
import { priorityLabel, refreshIssues, statusLabel, useIssueProjects } from "@/lib/issues"
import { useSession } from "@/lib/session"
import { cn } from "@/lib/utils"

export interface NewIssueDefaults {
  project?: string
  status?: string
}

/** A field's button in the dialog: an outlined chip like the filter bars'. */
export const chipClass = "inline-flex h-7 max-w-48 min-w-0 items-center gap-1.5 rounded-md border px-2 text-xs text-foreground/90 outline-none hover:bg-hover focus-visible:ring-2 focus-visible:ring-ring data-[state=open]:bg-hover"

/** The labels of the project's open issues and the people they are assigned to (all of them,
 * issues.facets), for the pickers: most used first. */
export function useKnown(project?: string) {
  const labels = useQuery({ ...q.issueFacets(project), enabled: !!project })
  const people = useQuery(q.issueFacets())
  return React.useMemo(
    () => ({
      labels: (labels.data?.labels ?? []).map((l) => l.label),
      people: (people.data?.assignees ?? []).flatMap((a) => (a.assignee.kind === "person" && a.assignee.name ? [a.assignee.name] : [])),
    }),
    [labels.data, people.data],
  )
}

export function NewIssueDialog({ defaults, onClose }: { defaults: NewIssueDefaults | null; onClose: () => void }) {
  const open = !!defaults
  const qc = useQueryClient()
  const navigate = useNavigate()
  const { session } = useSession()
  const projects = useIssueProjects() ?? []
  const [project, setProject] = React.useState("")
  const [title, setTitle] = React.useState("")
  const [body, setBody] = React.useState("")
  const [status, setStatus] = React.useState("todo")
  const [priority, setPriority] = React.useState("none")
  const [assignee, setAssignee] = React.useState("none")
  const [labels, setLabels] = React.useState<string[]>([])
  const pending = usePendingFiles()
  const drop = useFileDrop(pending.add)
  const known = useKnown(project)

  React.useEffect(() => {
    if (!defaults) return
    setProject(defaults.project && projects.some((p) => p.name === defaults.project) ? defaults.project : (projects[0]?.name ?? ""))
    setTitle("")
    setBody("")
    setStatus(defaults.status ?? "todo")
    setPriority("none")
    setAssignee("none")
    setLabels([])
    pending.clear()
    setCreated(null)
    create.reset()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [defaults])

  // The issue, once created while some screenshots failed to attach: the dialog stays open with
  // those, to retry them on it (or close and leave them).
  const [created, setCreated] = React.useState<Issue | null>(null)
  const done = (issue: Issue, failed: Awaited<ReturnType<typeof uploadAll>>) => {
    void refreshIssues(qc, [issue.key])
    if (failed.length) {
      pending.keepFailed(failed)
      setCreated(issue)
      toastError(failed[0]!.error, failedText(failed))
      return
    }
    toast(`Created ${issue.key}`, {
      description: issue.title,
      action: { label: "Open", onClick: () => void navigate({ to: "/issues/$key", params: { key: issue.key } }) },
    })
    onClose()
  }
  const create = useMutation({
    mutationFn: async () => {
      const issue = created ?? (await api.issuesCreate(project, { title: title.trim(), body: body.trim() || undefined, status, priority, labels, assignee }))
      return { issue, failed: await uploadAll(issue.key, pending.files) }
    },
    onSuccess: ({ issue, failed }) => done(issue, failed),
    onError: (e) => toastError(e, "Could not create the issue"),
  })

  const valid = !!project && title.trim().length > 0 && !title.includes("\n")
  const submit = () => (valid || created) && !create.isPending && create.mutate()
  const toggleLabel = (l: string, on: boolean) => setLabels((cur) => (on ? [...cur, l] : cur.filter((x) => x.toLowerCase() !== l.toLowerCase())))

  return (
    <Dialog open={open} onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="grid-cols-[minmax(0,1fr)] gap-0 p-0 sm:max-w-[600px]" data-new-issue>
        <DialogHeader className="flex-row items-center gap-2 border-b px-5 pt-4 pb-3.5">
          {projects.length > 1 ? (
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <button type="button" className={cn(chipClass, "h-6")} data-project-picker>
                  <FolderGit2Icon className="size-3.5 text-muted-foreground" />
                  <span className="truncate">{project}</span>
                  <ChevronDownIcon className="size-3 text-faint" />
                </button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start" className="w-56">
                <DropdownMenuRadioGroup value={project} onValueChange={setProject}>
                  {projects.map((p) => (
                    <DropdownMenuRadioItem key={p.name} value={p.name}>
                      {p.name}
                    </DropdownMenuRadioItem>
                  ))}
                </DropdownMenuRadioGroup>
              </DropdownMenuContent>
            </DropdownMenu>
          ) : (
            <span className="inline-flex h-6 items-center gap-1.5 text-xs text-muted-foreground">
              <FolderGit2Icon className="size-3.5" />
              {project}
            </span>
          )}
          <DialogTitle className="text-base">New issue</DialogTitle>
          <DialogDescription className="sr-only">A title, and optionally a description in Markdown, a status, priority, assignee and labels.</DialogDescription>
        </DialogHeader>
        <form
          className="contents"
          onSubmit={(e) => {
            e.preventDefault()
            submit()
          }}
          onKeyDown={(e) => {
            if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
              e.preventDefault()
              submit()
            }
          }}
        >
          <div className="grid grid-cols-1 gap-3 px-5 py-4" {...drop.frame}>
            <Input
              value={title}
              onChange={(e) => setTitle(e.target.value.replace(/\n/g, " "))}
              placeholder="Title"
              aria-label="Title"
              autoFocus
              maxLength={200}
              className="h-9 text-[15px] font-medium md:text-[15px]"
              data-new-issue-title
            />
            <Textarea
              value={body}
              onChange={(e) => setBody(e.target.value)}
              onPaste={drop.onPaste}
              placeholder="Add a description… (Markdown; paste or drop screenshots)"
              aria-label="Description"
              rows={6}
              className={cn("max-h-[45vh] min-h-32 text-sm", drop.dragging && "border-ring ring-3 ring-ring/50")}
              data-new-issue-body
            />
            <PendingFiles files={pending.files} onRemove={pending.remove} />
            <div className="flex flex-wrap items-center gap-1.5">
              <StatusMenu value={status} onChange={setStatus}>
                <button type="button" className={chipClass} data-field="status">
                  <IssueStatusIcon status={status} />
                  {statusLabel(status)}
                </button>
              </StatusMenu>
              <PriorityMenu value={priority} onChange={setPriority}>
                <button type="button" className={chipClass} data-field="priority">
                  <PriorityIcon priority={priority} />
                  {priority === "none" ? "Priority" : priorityLabel(priority)}
                </button>
              </PriorityMenu>
              <AssigneePicker value={assignee} me={session.user} people={known.people} onChange={setAssignee}>
                <button type="button" className={chipClass} data-field="assignee">
                  {assignee === "none" ? <span className="size-3.5 rounded-full border border-dashed border-faint" /> : <Avatar name={assignee} className="size-4 text-[8px]" />}
                  <span className="truncate">{assignee === "none" ? "Assignee" : assignee}</span>
                </button>
              </AssigneePicker>
              <LabelsPicker value={labels} known={known.labels} onToggle={toggleLabel}>
                <button type="button" className={chipClass} data-field="labels">
                  <TagIcon className="size-3.5 text-muted-foreground" />
                  <span className="truncate">{labels.length ? labels.join(", ") : "Labels"}</span>
                </button>
              </LabelsPicker>
            </div>
          </div>
          <DialogFooter className="mx-0 mb-0 items-center rounded-b-xl border-t bg-subtle px-5 py-3">
            {!created && (
              <span className="mr-auto hidden items-center gap-1 text-2xs text-muted-foreground sm:flex">
                <Kbd>⌘</Kbd>
                <Kbd>↵</Kbd> to create
              </span>
            )}
            {created ? (
              <>
                <span role="alert" className="mr-auto min-w-0 text-xs text-foreground/90" data-upload-failed>
                  Created {created.key}; {plural(pending.files.length, "file")} could not be attached.
                </span>
                <Button type="button" variant="ghost" size="sm" onClick={onClose}>
                  Close
                </Button>
                <Button type="submit" size="sm" disabled={create.isPending || pending.files.length === 0} data-retry-upload>
                  {create.isPending ? "Attaching…" : "Retry"}
                </Button>
              </>
            ) : (
              <>
                <Button type="button" variant="ghost" size="sm" onClick={onClose}>
                  Cancel
                </Button>
                <Button type="submit" size="sm" disabled={!valid || create.isPending} data-create-issue>
                  {create.isPending ? "Creating…" : "Create issue"}
                </Button>
              </>
            )}
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
