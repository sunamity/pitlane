import * as React from "react"
import { Link, useNavigate, useSearch } from "@tanstack/react-router"
import { useQuery } from "@tanstack/react-query"
import { BotIcon, ChevronDownIcon, CircleDashedIcon, CircleDotIcon, Columns3Icon, EyeOffIcon, FolderGit2Icon, ListIcon, LockIcon, PlusIcon, SearchIcon, SignalHighIcon, TagIcon, UserIcon } from "lucide-react"
import { useAppActions } from "@/components/app-actions"
import { Avatar } from "@/components/bits"
import { BlockedMark } from "@/components/issue-deps"
import { AssigneeAvatar, IssueLabel, IssueStatusIcon, PriorityIcon } from "@/components/issue-icons"
import { LinkStatesProvider, LinkSummary } from "@/components/issue-links"
import { StatusMenu } from "@/components/issue-pickers"
import { EmptyState, LoadError } from "@/components/load-error"
import { Page } from "@/components/shell"
import { Button } from "@/components/ui/button"
import { DropdownMenuRadioGroup, DropdownMenuRadioItem, DropdownMenuSeparator } from "@/components/ui/dropdown-menu"
import { Kbd } from "@/components/ui/kbd"
import { Skeleton } from "@/components/ui/skeleton"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { useIsMobile } from "@/hooks/use-mobile"
import { useNow } from "@/hooks/use-now"
import { isForbidden } from "@/lib/api/http"
import { q } from "@/lib/api/queries"
import { ISSUE_PRIORITIES, ISSUE_STATUSES, OPEN_STATUSES, type Issue, type IssueFacets, type IssueStatus } from "@/lib/api/types"
import { formatAge, formatDateTime } from "@/lib/format"
import { useHotkeys } from "@/lib/hotkeys"
import { assigneeName, assigneeValue, countText, priorityLabel, statusLabel, useIssueList, useIssueProjects, useIssueUpdate } from "@/lib/issues"
import { useSession } from "@/lib/session"
import { cn, scrollBox } from "@/lib/utils"
import { FilterChip } from "@/routes/queue"

export interface IssuesSearch {
  view?: "board"
  project?: string
  /** open (default), closed, all, or one status */
  status?: string
  priority?: string
  label?: string
  /** me, none, a person's name, or agent:<agent> */
  assignee?: string
  q?: string
  /** blocked (waits for open issues) or ready (todo, waits for none) */
  deps?: "blocked" | "ready"
}

const STATUS_FILTER_LABEL: Record<string, string> = { closed: "Closed", all: "All" }
const DEPS_FILTER_LABEL: Record<string, string> = { blocked: "Blocked", ready: "Ready to start" }

/** The value after it has stopped changing for ms: the text filter asks the server once typing pauses. */
function useDebounced<T>(v: T, ms = 250): T {
  const [d, setD] = React.useState(v)
  React.useEffect(() => {
    const t = window.setTimeout(() => setD(v), ms)
    return () => window.clearTimeout(t)
  }, [v, ms])
  return d
}

/** Per-status counts of the open issues read so far ("12", or "100+" while more are unread). */
function statusCounts(open: Issue[], more: boolean): Record<string, string> {
  const c: Record<string, string> = { open: countText(open.length, more) }
  for (const s of OPEN_STATUSES) c[s] = countText(open.filter((i) => i.status === s).length, more)
  return c
}

// ---- filter bar ----

function ViewSwitch({ board, onChange }: { board: boolean; onChange: (board: boolean) => void }) {
  return (
    <span className="inline-flex h-7 shrink-0 overflow-hidden rounded-md border" role="group" aria-label="View" data-view-switch>
      {([false, true] as const).map((b) => (
        <button
          key={String(b)}
          type="button"
          aria-pressed={board === b}
          onClick={() => onChange(b)}
          className={cn("flex items-center gap-1.5 px-2 text-xs outline-none hover:text-foreground focus-visible:bg-hover", board === b ? "bg-muted font-medium text-foreground" : "text-muted-foreground")}
        >
          {b ? <Columns3Icon className="size-3.5" /> : <ListIcon className="size-3.5" />}
          {b ? "Board" : "List"}
        </button>
      ))}
    </span>
  )
}

function FilterBar({ search, facets, counts, projects, showStatus }: { search: IssuesSearch; facets?: IssueFacets; counts: Record<string, string>; projects: string[]; showStatus: boolean }) {
  const navigate = useNavigate({ from: "/issues" })
  const set = (patch: Partial<IssuesSearch>) => navigate({ search: (s) => ({ ...s, ...patch }), replace: true })
  const { session } = useSession()
  const inputRef = React.useRef<HTMLInputElement>(null)
  const [text, setText] = React.useState(search.q ?? "")
  React.useEffect(() => setText(search.q ?? ""), [search.q])
  useHotkeys([{ keys: "/", handler: () => inputRef.current?.focus() }])

  // Every open issue's labels and assignees (issues.facets), not only the page read.
  const labels = React.useMemo(() => (facets?.labels ?? []).map((l) => l.label).sort((a, b) => a.localeCompare(b)), [facets])
  const assignees = React.useMemo(
    () =>
      (facets?.assignees ?? [])
        .map(({ assignee: a }) => ({ value: assigneeValue(a), name: assigneeName(a), agent: a.kind === "agent" }))
        .filter((a) => a.value !== session.user)
        .sort((a, b) => Number(a.agent) - Number(b.agent) || a.name.localeCompare(b.name)),
    [facets, session.user],
  )
  const assigneeShown = search.assignee === "me" ? "Me" : search.assignee === "none" ? "No one" : search.assignee?.replace(/^agent:/, "")
  return (
    <div className="flex flex-wrap items-center gap-1.5">
      {projects.length > 1 && (
        <FilterChip icon={FolderGit2Icon} label="Project" value={search.project} onClear={() => set({ project: undefined })}>
          <DropdownMenuRadioGroup value={search.project ?? ""} onValueChange={(v) => set({ project: v || undefined })}>
            <DropdownMenuRadioItem value="">All projects</DropdownMenuRadioItem>
            <DropdownMenuSeparator />
            {projects.map((p) => (
              <DropdownMenuRadioItem key={p} value={p}>
                {p}
              </DropdownMenuRadioItem>
            ))}
          </DropdownMenuRadioGroup>
        </FilterChip>
      )}
      {showStatus && (
        <FilterChip icon={CircleDashedIcon} label="Status" value={search.status ? (STATUS_FILTER_LABEL[search.status] ?? statusLabel(search.status)) : undefined} onClear={() => set({ status: undefined })}>
          <DropdownMenuRadioGroup value={search.status ?? ""} onValueChange={(v) => set({ status: v || undefined })}>
            <DropdownMenuRadioItem value="">
              Open <span className="ml-auto text-2xs text-muted-foreground tabular">{counts.open}</span>
            </DropdownMenuRadioItem>
            {OPEN_STATUSES.map((s) => (
              <DropdownMenuRadioItem key={s} value={s} data-status-filter={s}>
                <IssueStatusIcon status={s} />
                {statusLabel(s)}
                <span className="ml-auto text-2xs text-muted-foreground tabular">{counts[s]}</span>
              </DropdownMenuRadioItem>
            ))}
            <DropdownMenuSeparator />
            <DropdownMenuRadioItem value="closed" data-status-filter="closed">
              Closed
            </DropdownMenuRadioItem>
            {(["done", "cancelled"] as const).map((s) => (
              <DropdownMenuRadioItem key={s} value={s} data-status-filter={s}>
                <IssueStatusIcon status={s} />
                {statusLabel(s)}
              </DropdownMenuRadioItem>
            ))}
            <DropdownMenuSeparator />
            <DropdownMenuRadioItem value="all">All issues</DropdownMenuRadioItem>
          </DropdownMenuRadioGroup>
        </FilterChip>
      )}
      <FilterChip icon={SignalHighIcon} label="Priority" value={search.priority ? priorityLabel(search.priority) : undefined} onClear={() => set({ priority: undefined })}>
        <DropdownMenuRadioGroup value={search.priority ?? ""} onValueChange={(v) => set({ priority: v || undefined })}>
          <DropdownMenuRadioItem value="">Any priority</DropdownMenuRadioItem>
          <DropdownMenuSeparator />
          {ISSUE_PRIORITIES.map((p) => (
            <DropdownMenuRadioItem key={p} value={p}>
              <PriorityIcon priority={p} />
              {priorityLabel(p)}
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </FilterChip>
      <FilterChip icon={TagIcon} label="Label" value={search.label} onClear={() => set({ label: undefined })}>
        <div className="max-h-80 overflow-y-auto">
          <DropdownMenuRadioGroup value={search.label ?? ""} onValueChange={(v) => set({ label: v || undefined })}>
            <DropdownMenuRadioItem value="">Any label</DropdownMenuRadioItem>
            {labels.length > 0 && <DropdownMenuSeparator />}
            {labels.map((l) => (
              <DropdownMenuRadioItem key={l} value={l} data-label-filter={l}>
                <span className="truncate">{l}</span>
              </DropdownMenuRadioItem>
            ))}
          </DropdownMenuRadioGroup>
        </div>
      </FilterChip>
      <FilterChip icon={UserIcon} label="Assignee" value={assigneeShown} onClear={() => set({ assignee: undefined })}>
        <div className="max-h-80 overflow-y-auto">
          <DropdownMenuRadioGroup value={search.assignee ?? ""} onValueChange={(v) => set({ assignee: v || undefined })}>
            <DropdownMenuRadioItem value="">Anyone</DropdownMenuRadioItem>
            <DropdownMenuSeparator />
            <DropdownMenuRadioItem value="me" data-assignee-filter="me">
              <Avatar name={session.user} className="size-4 text-[8px]" />
              Me
            </DropdownMenuRadioItem>
            <DropdownMenuRadioItem value="none" data-assignee-filter="none">
              <span className="size-4 rounded-full border border-dashed border-faint" />
              No one
            </DropdownMenuRadioItem>
            {assignees.length > 0 && <DropdownMenuSeparator />}
            {assignees.map((a) => (
              <DropdownMenuRadioItem key={a.value} value={a.value} data-assignee-filter={a.value}>
                {a.agent ? <BotIcon className="text-muted-foreground" /> : <Avatar name={a.name} className="size-4 text-[8px]" />}
                <span className="truncate">{a.name}</span>
              </DropdownMenuRadioItem>
            ))}
          </DropdownMenuRadioGroup>
        </div>
      </FilterChip>
      <FilterChip icon={LockIcon} label="Dependencies" value={search.deps ? DEPS_FILTER_LABEL[search.deps] : undefined} onClear={() => set({ deps: undefined })}>
        <DropdownMenuRadioGroup value={search.deps ?? ""} onValueChange={(v) => set({ deps: v === "blocked" || v === "ready" ? v : undefined })}>
          <DropdownMenuRadioItem value="">Any</DropdownMenuRadioItem>
          <DropdownMenuSeparator />
          <DropdownMenuRadioItem value="blocked" data-deps-filter="blocked">
            Blocked
            <span className="ml-auto text-2xs text-muted-foreground">waits for open issues</span>
          </DropdownMenuRadioItem>
          <DropdownMenuRadioItem value="ready" data-deps-filter="ready">
            Ready to start
            <span className="ml-auto text-2xs text-muted-foreground">todo, waits for none</span>
          </DropdownMenuRadioItem>
        </DropdownMenuRadioGroup>
      </FilterChip>
      <div className="relative flex h-7 min-w-0 basis-full items-center sm:ml-1 sm:max-w-64 sm:basis-auto sm:flex-1">
        <SearchIcon className="pointer-events-none absolute left-2 size-3.5 text-muted-foreground" />
        <input
          ref={inputRef}
          value={text}
          onChange={(e) => {
            setText(e.target.value)
            set({ q: e.target.value || undefined })
          }}
          onKeyDown={(e) => {
            if (e.key === "Escape") {
              setText("")
              set({ q: undefined })
              e.currentTarget.blur()
            }
          }}
          aria-label="Filter issues"
          placeholder="Filter by title, id, label…"
          className="h-full w-full rounded-md border border-transparent bg-transparent pr-7 pl-7 text-xs outline-none placeholder:text-muted-foreground hover:bg-hover focus:border-border focus:bg-background"
        />
        {!text && <Kbd className="absolute right-1.5">/</Kbd>}
      </div>
    </div>
  )
}

// ---- list ----

// The key column is as wide as the longest key shown (--key-w on the table), so every row's title starts
// at the same place.
const COLS = "grid-cols-[14px_14px_var(--key-w,6ch)_minmax(0,1fr)_auto_18px_32px]"

function Age({ issue: i, now }: { issue: Issue; now: number }) {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className="shrink-0 text-right text-xs text-muted-foreground tabular">{formatAge(i.updated_at, now)}</span>
      </TooltipTrigger>
      <TooltipContent side="left" className="flex-col items-start gap-0.5 tabular">
        <span>Updated {formatDateTime(i.updated_at)}</span>
        <span className="text-muted-foreground">Created {formatDateTime(i.created_at)} by {i.created_by}</span>
      </TooltipContent>
    </Tooltip>
  )
}

/** A row: one line of cells on a wide screen, two short lines on a phone. */
function Row({ issue: i, now, phone, selected }: { issue: Issue; now: number; phone: boolean; selected: boolean }) {
  const labels = i.labels ?? []
  const cls = cn("relative border-b border-border/60 text-sm outline-none focus-visible:bg-hover", selected ? "bg-accent" : "hover:bg-hover")
  if (phone) {
    return (
      <Link to="/issues/$key" params={{ key: i.key }} role="row" data-issue={i.key} data-status={i.status} aria-selected={selected} className={cn(cls, "block px-4 py-2.5")}>
        <div className="flex min-w-0 items-center gap-2">
          <IssueStatusIcon status={i.status} />
          <span className="min-w-0 truncate font-medium text-foreground">{i.title}</span>
          <span className="ml-auto shrink-0 text-xs text-muted-foreground tabular">{formatAge(i.updated_at, now)}</span>
        </div>
        <div className="mt-1 flex min-w-0 items-center gap-2 pl-[22px]">
          <PriorityIcon priority={i.priority} size={12} />
          <span className="shrink-0 font-mono text-2xs text-muted-foreground">{i.key}</span>
          <BlockedMark issue={i} />
          {labels.slice(0, 1).map((l) => (
            <IssueLabel key={l} label={l} className="max-w-24" />
          ))}
          <LinkSummary issue={i} className="min-w-0" />
          <span className="ml-auto">
            <AssigneeAvatar a={i.assignee} tooltip={false} />
          </span>
        </div>
      </Link>
    )
  }
  return (
    <Link
      to="/issues/$key"
      params={{ key: i.key }}
      role="row"
      data-issue={i.key}
      data-status={i.status}
      aria-selected={selected}
      className={cn(cls, "grid h-10 items-center gap-x-2.5 pr-4 pl-5", COLS)}
    >
      {selected && <span className="absolute inset-y-0 left-0 w-0.5 bg-brand" aria-hidden />}
      <span role="cell" className="flex">
        <PriorityIcon priority={i.priority} />
      </span>
      <span role="cell" className="flex">
        <IssueStatusIcon status={i.status} />
      </span>
      <span role="cell" className="truncate font-mono text-xs text-muted-foreground" data-key>
        {i.key}
      </span>
      <span role="cell" className="flex min-w-0 items-center gap-2">
        <span className="min-w-0 truncate font-medium text-foreground" title={i.title}>
          {i.title}
        </span>
        {labels.slice(0, 3).map((l) => (
          <IssueLabel key={l} label={l} />
        ))}
        {labels.length > 3 && <span className="shrink-0 text-2xs text-muted-foreground">+{labels.length - 3}</span>}
      </span>
      <span role="cell" className="flex min-w-0 items-center justify-end gap-2.5">
        <BlockedMark issue={i} />
        <LinkSummary issue={i} />
      </span>
      <span role="cell" className="flex justify-end">
        <AssigneeAvatar a={i.assignee} />
      </span>
      <span role="cell" className="flex justify-end">
        <Age issue={i} now={now} />
      </span>
    </Link>
  )
}

const GROUP_PAGE = 50
const FOLD_KEY = "pitlane-issues-folded"

function readFolds(): Record<string, boolean> {
  try {
    return JSON.parse(localStorage.getItem(FOLD_KEY) ?? "{}") as Record<string, boolean>
  } catch {
    return {}
  }
}

/** A status's issues under a header that folds them (remembered), shown GROUP_PAGE at a time. */
function StatusGroup({ status, items, now, selected }: { status: IssueStatus; items: Issue[]; now: number; selected: string | null }) {
  const [folded, setFolded] = React.useState(() => readFolds()[status] ?? false)
  const [limit, setLimit] = React.useState(GROUP_PAGE)
  const toggle = () => {
    const next = !folded
    setFolded(next)
    try {
      localStorage.setItem(FOLD_KEY, JSON.stringify({ ...readFolds(), [status]: next }))
    } catch {
      /* remembered for this page only */
    }
  }
  const left = items.length - limit
  return (
    <div role="rowgroup" data-status-group={status} data-open={!folded || undefined}>
      <div role="row">
        <button
          type="button"
          onClick={toggle}
          aria-expanded={!folded}
          data-group-toggle={status}
          className="sticky top-0 z-10 flex h-8 w-full items-center gap-2 border-b border-border/60 bg-subtle/95 pr-4 pl-4 text-left outline-none backdrop-blur-sm hover:bg-hover focus-visible:bg-hover md:pl-5"
        >
          <ChevronDownIcon className={cn("-ml-1 size-3.5 shrink-0 text-faint transition-transform", folded && "-rotate-90")} />
          <IssueStatusIcon status={status} />
          <span className="text-xs font-medium text-foreground">{statusLabel(status)}</span>
          <span className="text-xs text-muted-foreground tabular">{items.length}</span>
        </button>
      </div>
      {!folded && items.slice(0, limit).map((i) => <Row key={i.key} issue={i} now={now} phone={false} selected={selected === i.key} />)}
      {!folded && left > 0 && (
        <div role="row" className="border-b border-border/60">
          <button
            type="button"
            onClick={() => setLimit((n) => n + GROUP_PAGE)}
            className="flex h-9 w-full items-center gap-2 pr-4 pl-5 text-left text-xs text-muted-foreground outline-none hover:bg-hover hover:text-foreground focus-visible:bg-hover"
          >
            Show {Math.min(GROUP_PAGE, left)} more
            <span className="text-faint tabular">· {left} not shown</span>
          </button>
        </div>
      )}
    </div>
  )
}

/** On a phone: tabs for the open statuses instead of group headers. */
function PhoneTabs({ search, counts }: { search: IssuesSearch; counts: Record<string, string> }) {
  const navigate = useNavigate({ from: "/issues" })
  const tabs: { value?: string; label: string; n?: string }[] = [
    { label: "Open", n: counts.open },
    ...OPEN_STATUSES.map((s) => ({ value: s, label: statusLabel(s), n: counts[s] })),
    { value: "closed", label: "Closed" },
  ]
  return (
    <div role="tablist" aria-label="Status" className="flex items-center gap-1 overflow-x-auto border-b px-3 py-1.5 [scrollbar-width:none]" data-status-tabs data-scroll-x>
      {tabs.map((t) => {
        const on = search.status === t.value
        return (
          <button
            key={t.label}
            type="button"
            role="tab"
            aria-selected={on}
            data-status-tab={t.value ?? "open"}
            onClick={() => navigate({ search: (s) => ({ ...s, status: t.value }), replace: true })}
            className={cn("flex h-7 shrink-0 items-center gap-1.5 rounded-md px-2 text-xs", on ? "bg-accent font-medium text-foreground" : "text-muted-foreground hover:bg-hover")}
          >
            {t.value && t.value !== "closed" && <IssueStatusIcon status={t.value} />}
            {t.label}
            {t.n !== undefined && <span className={cn("tabular", t.n !== "0" ? "text-muted-foreground" : "text-faint")}>{t.n}</span>}
          </button>
        )
      })}
    </div>
  )
}

// ---- board ----

const COLUMNS: IssueStatus[] = ["todo", "in_progress", "in_review", "backlog"]
const COLUMN_PAGE = 25
const DRAG_TYPE = "application/x-pitlane-issue"

function Card({ issue: i, canEdit, onStatus, onDrag }: { issue: Issue; canEdit: boolean; onStatus: (s: string) => void; onDrag: (key: string | null) => void }) {
  const labels = i.labels ?? []
  return (
    <div
      data-issue-card={i.key}
      data-status={i.status}
      draggable={canEdit}
      onDragStart={(e) => {
        e.dataTransfer.setData(DRAG_TYPE, i.key)
        e.dataTransfer.setData("text/plain", i.key)
        e.dataTransfer.effectAllowed = "move"
        onDrag(i.key)
      }}
      onDragEnd={() => onDrag(null)}
      className={cn("group relative rounded-lg border bg-card px-2.5 pt-2 pb-2.5 text-sm shadow-xs transition-colors hover:border-foreground/15", canEdit && "cursor-grab active:cursor-grabbing")}
    >
      <Link to="/issues/$key" params={{ key: i.key }} draggable={false} className="absolute inset-0 rounded-lg outline-none focus-visible:ring-2 focus-visible:ring-ring" aria-label={`${i.key} ${i.title}`} />
      <div className="flex h-5 items-center gap-1.5">
        <span className="font-mono text-2xs text-muted-foreground">{i.key}</span>
        {canEdit ? (
          <StatusMenu value={i.status} onChange={onStatus} align="end">
            <button
              type="button"
              className="relative z-10 -mr-1 ml-auto grid size-6 place-items-center rounded-md outline-none hover:bg-hover focus-visible:ring-2 focus-visible:ring-ring data-[state=open]:bg-hover"
              aria-label={`Status of ${i.key}: ${statusLabel(i.status)}`}
              data-card-status
            >
              <IssueStatusIcon status={i.status} />
            </button>
          </StatusMenu>
        ) : (
          <IssueStatusIcon status={i.status} className="ml-auto" />
        )}
      </div>
      <p className="mt-0.5 line-clamp-3 leading-snug font-medium text-foreground">{i.title}</p>
      {/* Wraps rather than overflows: the blocked sign, two labels and the links can outgrow a phone's column. */}
      <div className="mt-2 flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-1" data-card-meta>
        <PriorityIcon priority={i.priority} />
        <BlockedMark issue={i} />
        {labels.slice(0, 2).map((l) => (
          <IssueLabel key={l} label={l} className="max-w-24" />
        ))}
        <LinkSummary issue={i} className="min-w-0" />
        <span className="ml-auto">
          <AssigneeAvatar a={i.assignee} tooltip={false} />
        </span>
      </div>
    </div>
  )
}

function Column({ status, items, more, canEdit, closed, phone, dragging, onDrag, onMove, closedLink }: {
  status: IssueStatus
  items: Issue[]
  /** Not every open issue is read yet: the count is a lower bound. */
  more: boolean
  canEdit: boolean
  closed?: string
  phone: boolean
  dragging: string | null
  onDrag: (key: string | null) => void
  onMove: (i: Issue, status: string) => void
  closedLink?: React.ReactNode
}) {
  const [over, setOver] = React.useState(false)
  const [limit, setLimit] = React.useState(COLUMN_PAGE)
  const { newIssue } = useAppActions()
  const { project } = useSearch({ from: "/app/issues" })
  const left = items.length - limit
  return (
    <section
      aria-label={statusLabel(status)}
      data-column={status}
      data-drop-over={over || undefined}
      onDragOver={(e) => {
        if (!canEdit || !Array.from(e.dataTransfer.types).includes(DRAG_TYPE)) return
        e.preventDefault()
        e.dataTransfer.dropEffect = "move"
        setOver(true)
      }}
      onDragLeave={(e) => {
        if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setOver(false)
      }}
      onDrop={(e) => {
        setOver(false)
        const key = e.dataTransfer.getData(DRAG_TYPE)
        if (!key) return
        e.preventDefault()
        onDrag(null)
        onMove({ key } as Issue, status)
      }}
      className={cn(
        "flex min-h-40 min-w-0 flex-col rounded-lg p-1.5 transition-colors",
        phone && "w-[82vw] max-w-80 shrink-0 snap-start",
        over ? "bg-accent ring-1 ring-border" : dragging ? "bg-subtle" : "",
      )}
    >
      <header className="flex h-8 items-center gap-2 px-1">
        <IssueStatusIcon status={status} />
        <h2 className="text-xs font-medium text-foreground">{statusLabel(status)}</h2>
        <span className="text-xs text-muted-foreground tabular">{countText(items.length, more)}</span>
        {newIssue && (
          <Tooltip>
            <TooltipTrigger asChild>
              <Button variant="ghost" size="icon-xs" className="ml-auto text-muted-foreground" onClick={() => newIssue({ project, status })} aria-label={`New issue in ${statusLabel(status)}`}>
                <PlusIcon />
              </Button>
            </TooltipTrigger>
            <TooltipContent>New issue in {statusLabel(status)}</TooltipContent>
          </Tooltip>
        )}
      </header>
      <div className="grid grid-cols-1 gap-1.5">
        {items.slice(0, limit).map((i) => (
          <Card key={i.key} issue={i} canEdit={canEdit} onDrag={onDrag} onStatus={(s) => onMove(i, s)} />
        ))}
        {(left > 0 || closed !== undefined) && (
          <div className="flex min-h-9 items-center justify-center gap-1.5 rounded-lg border border-dashed px-2 py-1.5 text-xs text-muted-foreground" data-column-more={status}>
            {left > 0 && (
              <button type="button" onClick={() => setLimit((n) => n + COLUMN_PAGE)} className="rounded px-1 hover:text-foreground">
                + {left} more
              </button>
            )}
            {left > 0 && closed !== undefined && <span className="text-faint">·</span>}
            {closedLink}
          </div>
        )}
      </div>
    </section>
  )
}

function Board({ issues, more, closed, canEdit, phone, search }: { issues: Issue[]; more: boolean; closed?: string; canEdit: boolean; phone: boolean; search: IssuesSearch }) {
  const update = useIssueUpdate()
  const [dragging, setDragging] = React.useState<string | null>(null)
  const move = (ref: Issue, status: string) => {
    const i = issues.find((x) => x.key === ref.key)
    if (i && i.status !== status) update.mutate({ issue: i, patch: { status } })
  }
  return (
    // On a phone the columns scroll sideways: a tab stop, so the arrow keys scroll them too.
    <div
      className={cn(phone ? "flex snap-x gap-2 overflow-x-auto px-2 py-2 [scrollbar-width:none] focus-visible:ring-inset" : "grid grid-cols-4 items-start gap-2 px-3 py-3", phone && scrollBox)}
      {...(phone && { tabIndex: 0, role: "region", "aria-label": "Board" })}
      data-board
      data-scroll-x
    >
      {COLUMNS.map((s) => (
        <Column
          key={s}
          status={s}
          items={issues.filter((i) => i.status === s)}
          more={more}
          canEdit={canEdit}
          phone={phone}
          dragging={dragging}
          onDrag={setDragging}
          onMove={move}
          closed={s === "backlog" ? closed : undefined}
          closedLink={
            s === "backlog" && closed !== undefined ? (
              <Link to="/issues" search={{ ...search, view: undefined, status: "closed" }} className="rounded px-1 hover:text-foreground" data-closed-count={closed}>
                {closed} closed
              </Link>
            ) : undefined
          }
        />
      ))}
    </div>
  )
}

// ---- page ----

/** At the end of a list the server has more of: read the next page. */
function LoadMore({ list }: { list: ReturnType<typeof useIssueList> }) {
  return (
    <div className="flex items-center gap-3 border-b border-border/60 px-4 py-2 md:px-5">
      <Button variant="outline" size="sm" className="h-7 shadow-none" onClick={list.loadMore} disabled={list.loadingMore} data-load-more>
        {list.loadingMore ? "Loading…" : "Load more"}
      </Button>
      <span className="text-xs text-muted-foreground tabular">{list.issues.length} shown</span>
    </div>
  )
}

export function IssuesPage() {
  const search = useSearch({ from: "/app/issues" })
  const navigate = useNavigate({ from: "/issues" })
  const now = useNow(30_000)
  const phone = useIsMobile()
  const { session, can } = useSession()
  const { newIssue } = useAppActions()
  const projects = useIssueProjects()
  const board = search.view === "board"
  // Every filter applies on the server; the text once typing pauses.
  const words = useDebounced(search.q ?? "")
  const filter = { project: search.project, priority: search.priority, label: search.label, assignee: search.assignee, q: words || undefined, deps: search.deps }
  const status = board || !search.status ? "open" : search.status
  const open = useIssueList({ ...filter, status: "open" })
  const other = useIssueList({ ...filter, status }, status !== "open")
  const closed = useIssueList({ ...filter, status: "closed" }, board)
  const facets = useQuery(q.issueFacets(search.project)) // what the Label and Assignee filters offer
  const list = status === "open" ? open : other
  const counts = React.useMemo(() => statusCounts(open.issues, open.more), [open.issues, open.more])
  // A change made here (a status, say) shows before the lists are read again.
  const one = (ISSUE_STATUSES as string[]).includes(search.status ?? "") ? search.status : undefined
  const shown = React.useMemo(
    () => list.issues.filter((i) => (one ? i.status === one : status !== "open" || OPEN_STATUSES.includes(i.status))),
    [list.issues, one, status],
  )
  const groups = React.useMemo(() => ISSUE_STATUSES.map((s) => ({ status: s, items: shown.filter((i) => i.status === s) })).filter((g) => g.items.length > 0), [shown])
  const keyWidth = shown.reduce((w, i) => Math.max(w, i.key.length), 5)

  const flat = phone ? shown : groups.flatMap((g) => g.items)
  const [selected, setSelected] = React.useState<string | null>(null)
  const selIndex = flat.findIndex((i) => i.key === selected)
  const moveSel = (d: number) => {
    const i = selIndex < 0 ? (d > 0 ? 0 : flat.length - 1) : Math.min(flat.length - 1, Math.max(0, selIndex + d))
    const key = flat[i]?.key
    if (!key) return
    setSelected(key)
    document.querySelector(`[data-issue="${key}"]`)?.scrollIntoView({ block: "nearest" })
  }
  useHotkeys(
    [
      ...(newIssue ? [{ keys: "c", handler: () => newIssue({ project: search.project }) }] : []),
      ...(board
        ? []
        : [
            { keys: "j", handler: () => moveSel(1) },
            { keys: "k", handler: () => moveSel(-1) },
            { keys: "Enter", handler: () => selected && navigate({ to: "/issues/$key", params: { key: selected } }) },
            { keys: "Escape", handler: () => setSelected(null) },
          ]),
    ],
    [newIssue, search.project, board, selected, selIndex, flat.length],
  )

  const filteredBy = !!(search.priority || search.label || search.assignee || search.q || search.status || search.deps)
  const setView = (b: boolean) => navigate({ search: (s) => ({ ...s, view: b ? "board" : undefined, ...(b ? { status: undefined } : {}) }), replace: true })
  const canEdit = can("submit")
  const projectNames = (projects ?? []).map((p) => p.name).sort((a, b) => a.localeCompare(b))
  const keys = [...new Set((projects ?? []).filter((p) => !search.project || p.name === search.project).map((p) => p.spec.issues?.key).filter(Boolean))]

  const actions = newIssue && (
    <Tooltip>
      <TooltipTrigger asChild>
        <Button size="sm" className="mr-1 h-7 gap-1.5 px-2.5" onClick={() => newIssue({ project: search.project })} data-new-issue-button>
          <PlusIcon />
          <span className="hidden sm:inline">New issue</span>
          <span className="sm:hidden">New</span>
        </Button>
      </TooltipTrigger>
      <TooltipContent>
        New issue <Kbd>C</Kbd>
      </TooltipContent>
    </Tooltip>
  )

  let body: React.ReactNode
  if (projects && projects.length === 0) {
    body = (
      <div className="p-4">
        <EmptyState icon={EyeOffIcon} title="Issues are not shown to this login">
          <p className="max-w-md text-sm text-muted-foreground" data-issues-hidden>
            Each project says who reads its issues (issues.expose, submit unless set). This login has {(session.scopes ?? []).join(", ") || "no scope"}. Next: ask an admin to set issues.expose: read in the project, or log in with a token
            with submit scope.
          </p>
        </EmptyState>
      </div>
    )
  } else if (isForbidden(list.error)) {
    body = (
      <div className="p-4">
        <EmptyState icon={EyeOffIcon} title="These issues are not shown to this login">
          <p className="max-w-md text-sm text-muted-foreground" data-issues-hidden>
            {list.error.message}. {list.error.next && <>Next: {list.error.next}.</>}
          </p>
        </EmptyState>
      </div>
    )
  } else if (list.error) {
    body = (
      <div className="p-4">
        <LoadError error={list.error} what="issues" />
      </div>
    )
  } else if (list.isPending || !projects) {
    body = (
      <div className="space-y-px p-4">
        {Array.from({ length: 8 }, (_, i) => (
          <Skeleton key={i} className="h-9 w-full" />
        ))}
      </div>
    )
  } else if (board) {
    body = <Board issues={open.issues} more={open.more} closed={closed.isPending ? undefined : countText(closed.issues.length, closed.more)} canEdit={canEdit} phone={phone} search={search} />
  } else if (shown.length === 0 && filteredBy) {
    body = (
      <div className="p-4">
        <EmptyState icon={CircleDotIcon} title="No issues match these filters">
          <Button variant="outline" size="sm" onClick={() => navigate({ search: { project: search.project }, replace: true })}>
            Clear filters
          </Button>
        </EmptyState>
      </div>
    )
  } else if (shown.length === 0) {
    body = (
      <div className="p-4">
        <EmptyState icon={CircleDotIcon} title="No open issues">
          <p className="max-w-md text-sm text-muted-foreground">People file them here; agents with the CLI or over MCP.</p>
          <code className="mt-1 rounded-md border bg-subtle px-3 py-2 text-left font-mono text-xs">pitlane issue create --title &quot;What is wrong&quot;</code>
          {newIssue && (
            <Button size="sm" variant="outline" className="mt-2" onClick={() => newIssue({ project: search.project })}>
              <PlusIcon /> New issue
            </Button>
          )}
        </EmptyState>
      </div>
    )
  } else if (phone) {
    body = shown.map((i) => <Row key={i.key} issue={i} now={now} phone selected={selected === i.key} />)
  } else {
    body = (
      <>
        {groups.map((g) => (
          <StatusGroup key={g.status} status={g.status} items={g.items} now={now} selected={selected} />
        ))}
        <div className="flex items-center gap-4 px-5 py-3 text-2xs text-faint">
          <span className="flex items-center gap-1">
            <Kbd>J</Kbd>
            <Kbd>K</Kbd> move
          </span>
          <span className="flex items-center gap-1">
            <Kbd>↵</Kbd> open
          </span>
          {newIssue && (
            <span className="flex items-center gap-1">
              <Kbd>C</Kbd> new issue
            </span>
          )}
          <span className="flex items-center gap-1">
            <Kbd>/</Kbd> filter
          </span>
        </div>
      </>
    )
  }

  return (
    <Page crumbs={[{ label: "Issues" }]} actions={actions}>
      <LinkStatesProvider projects={projects ?? []}>
        <div className="flex min-h-full flex-col">
          <div className="flex flex-col gap-2 border-b px-4 py-2.5 md:px-5 lg:flex-row lg:items-center lg:gap-4">
            <div className="flex min-w-0 flex-1 flex-wrap items-center gap-1.5">
              <ViewSwitch board={board} onChange={setView} />
              <span className="mx-1 hidden h-4 w-px bg-border sm:block" />
              <FilterBar search={search} facets={facets.data} counts={counts} projects={projectNames} showStatus={!board && !phone} />
            </div>
            {keys.length > 0 && (
              <span className="hidden shrink-0 items-center gap-1.5 text-xs text-muted-foreground lg:flex">
                {keys.map((k) => (
                  <span key={k} className="rounded-[5px] border px-1.5 py-px font-mono text-2xs">
                    {k}
                  </span>
                ))}
                <span className="tabular">
                  <span className="font-medium text-foreground">{counts.open}</span> open
                </span>
              </span>
            )}
          </div>
          {phone && !board && !open.isPending && <PhoneTabs search={search} counts={counts} />}
          <div role={board ? undefined : "table"} aria-label={board ? undefined : "Issues"} className="flex-1" style={{ "--key-w": `${keyWidth}ch` } as React.CSSProperties}>
            {body}
            {!list.error && (board ? open : list).more && <LoadMore list={board ? open : list} />}
          </div>
        </div>
      </LinkStatesProvider>
    </Page>
  )
}
