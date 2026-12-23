// The menus that set an issue's fields: on the issue page, on a board card and in the New issue
// dialog. Each takes its trigger as a child and calls onChange with the value issues.update takes.
import * as React from "react"
import { Command as CommandPrimitive } from "cmdk"
import { CheckIcon, PlusIcon, UserIcon, UserXIcon } from "lucide-react"
import { Avatar } from "@/components/bits"
import { IssueStatusIcon, PriorityIcon } from "@/components/issue-icons"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover"
import { useQuery } from "@tanstack/react-query"
import * as api from "@/lib/api/client"
import { ApiError } from "@/lib/api/http"
import { ISSUE_PRIORITIES, ISSUE_STATUSES } from "@/lib/api/types"
import { priorityLabel, statusLabel } from "@/lib/issues"
import { cn } from "@/lib/utils"

export function StatusMenu({ value, onChange, children, align = "start" }: { value: string; onChange: (s: string) => void; children: React.ReactNode; align?: "start" | "end" }) {
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>{children}</DropdownMenuTrigger>
      <DropdownMenuContent align={align} className="w-44" data-status-menu>
        <DropdownMenuRadioGroup value={value} onValueChange={onChange}>
          {ISSUE_STATUSES.map((s, i) => (
            <React.Fragment key={s}>
              {i === 4 && <DropdownMenuSeparator />}
              <DropdownMenuRadioItem value={s} data-status-option={s}>
                <IssueStatusIcon status={s} />
                {statusLabel(s)}
              </DropdownMenuRadioItem>
            </React.Fragment>
          ))}
        </DropdownMenuRadioGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

export function PriorityMenu({ value, onChange, children, align = "start" }: { value: string; onChange: (p: string) => void; children: React.ReactNode; align?: "start" | "end" }) {
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>{children}</DropdownMenuTrigger>
      <DropdownMenuContent align={align} className="w-44" data-priority-menu>
        <DropdownMenuRadioGroup value={value} onValueChange={onChange}>
          {ISSUE_PRIORITIES.map((p) => (
            <DropdownMenuRadioItem key={p} value={p} data-priority-option={p}>
              <PriorityIcon priority={p} />
              {priorityLabel(p)}
            </DropdownMenuRadioItem>
          ))}
        </DropdownMenuRadioGroup>
      </DropdownMenuContent>
    </DropdownMenu>
  )
}

function PickerItem({ className, ...props }: React.ComponentProps<typeof CommandPrimitive.Item>) {
  return (
    <CommandPrimitive.Item
      className={cn(
        "flex h-8 cursor-default items-center gap-2 rounded-md px-2 text-sm outline-none select-none data-[selected=true]:bg-accent data-[selected=true]:text-accent-foreground [&>svg]:size-3.5 [&>svg]:shrink-0 [&>svg]:text-muted-foreground",
        className,
      )}
      {...props}
    />
  )
}

/** A search field and a list in a popover: the assignee and label pickers. */
function Picker({ children, trigger, open, onOpenChange, search, onSearch, placeholder, label, shouldFilter = true, align = "start", width, loading }: {
  children: React.ReactNode
  trigger: React.ReactNode
  open: boolean
  onOpenChange: (o: boolean) => void
  search: string
  onSearch: (s: string) => void
  placeholder: string
  label: string
  /** false: the list is already what matches the search (the server filtered it) */
  shouldFilter?: boolean
  align?: "start" | "end"
  /** width classes in place of the default w-60 */
  width?: string
  /** still searching: no "Nothing matches" yet */
  loading?: boolean
}) {
  return (
    <Popover
      // Modal, as the dropdown menus are: inside the New issue dialog its focus trap would
      // otherwise take the focus back from the search field and close the picker.
      modal
      open={open}
      onOpenChange={(o) => {
        onOpenChange(o)
        if (!o) onSearch("")
      }}
    >
      <PopoverTrigger asChild>{trigger}</PopoverTrigger>
      <PopoverContent align={align} className={cn(width ?? "w-60", "gap-0 p-0")} aria-label={label}>
        <CommandPrimitive loop shouldFilter={shouldFilter}>
          <CommandPrimitive.Input
            value={search}
            onValueChange={onSearch}
            placeholder={placeholder}
            className="h-9 w-full border-b bg-transparent px-3 text-sm outline-none placeholder:text-muted-foreground"
          />
          <CommandPrimitive.List className="max-h-64 overflow-y-auto p-1">
            {!loading && <CommandPrimitive.Empty className="py-4 text-center text-xs text-muted-foreground">Nothing matches</CommandPrimitive.Empty>}
            {children}
          </CommandPrimitive.List>
        </CommandPrimitive>
      </PopoverContent>
    </Popover>
  )
}

/**
 * Who to assign: me, no one, a person seen on other issues, or a name typed in. Agent sessions
 * assign themselves (the CLI and MCP send their session); a browser assigns people only.
 */
export function AssigneePicker({ value, me, people, onChange, children }: { value: string; me: string; people: string[]; onChange: (v: string) => void; children: React.ReactNode }) {
  const [open, setOpen] = React.useState(false)
  const [search, setSearch] = React.useState("")
  const pick = (v: string) => {
    setOpen(false)
    setSearch("")
    if (v !== value) onChange(v)
  }
  const typed = search.trim()
  const others = people.filter((p) => p !== me)
  const known = typed && [me, ...others].some((p) => p.toLowerCase() === typed.toLowerCase())
  const check = (v: string) => <CheckIcon className={cn("ml-auto size-3.5!", value === v ? "opacity-100" : "opacity-0")} />
  return (
    <Picker trigger={children} open={open} onOpenChange={setOpen} search={search} onSearch={setSearch} placeholder="Assign to…" label="Assignee">
      <PickerItem value="none no one unassigned" onSelect={() => pick("none")}>
        <UserXIcon />
        No one
        {check("none")}
      </PickerItem>
      <PickerItem value={`me ${me}`} onSelect={() => pick(me)} data-assign={me}>
        <Avatar name={me} className="size-4 text-[8px]" />
        <span className="truncate">{me}</span>
        <span className="shrink-0 text-2xs text-muted-foreground">me</span>
        {check(me)}
      </PickerItem>
      {others.map((p) => (
        <PickerItem key={p} value={p} onSelect={() => pick(p)} data-assign={p}>
          <Avatar name={p} className="size-4 text-[8px]" />
          <span className="truncate">{p}</span>
          {check(p)}
        </PickerItem>
      ))}
      {typed && !known && (
        <PickerItem value={`assign ${typed}`} onSelect={() => pick(typed)} forceMount>
          <UserIcon />
          <span className="truncate">
            Assign to <span className="font-medium">{typed}</span>
          </span>
        </PickerItem>
      )}
    </Picker>
  )
}

/** Labels: the issue's checked, the project's others to add, or a new one typed in. */
export function LabelsPicker({ value, known, onToggle, children }: { value: string[]; known: string[]; onToggle: (label: string, on: boolean) => void; children: React.ReactNode }) {
  const [open, setOpen] = React.useState(false)
  const [search, setSearch] = React.useState("")
  const has = (l: string) => value.some((v) => v.toLowerCase() === l.toLowerCase())
  const all = [...value, ...known.filter((k) => !has(k))]
  const typed = search.trim()
  const exists = typed && all.some((l) => l.toLowerCase() === typed.toLowerCase())
  return (
    <Picker trigger={children} open={open} onOpenChange={setOpen} search={search} onSearch={setSearch} placeholder="Add or remove labels…" label="Labels">
      {all.map((l) => (
        <PickerItem key={l} value={l} onSelect={() => onToggle(l, !has(l))} data-label-option={l}>
          <span className={cn("grid size-3.5 shrink-0 place-items-center rounded-[4px] border", has(l) ? "border-foreground bg-foreground text-background" : "border-input")}>
            {has(l) && <CheckIcon className="size-2.5! text-background!" strokeWidth={3} />}
          </span>
          <span className="truncate">{l}</span>
        </PickerItem>
      ))}
      {typed && !exists && (
        <PickerItem
          value={`new ${typed}`}
          forceMount
          onSelect={() => {
            onToggle(typed, true)
            setSearch("")
          }}
        >
          <PlusIcon />
          <span className="truncate">
            Add label <span className="font-medium">{typed}</span>
          </span>
        </PickerItem>
      )}
    </Picker>
  )
}

/**
 * Another issue of a project, found by its id or words of its title (issues.list, every status):
 * the dependencies' Add. exclude are keys not offered (the issue itself, those listed already).
 */
export function IssuePicker({ project, exclude, label, placeholder, onPick, children }: {
  project: string
  exclude: string[]
  label: string
  placeholder: string
  onPick: (key: string) => void
  children: React.ReactNode
}) {
  const [open, setOpen] = React.useState(false)
  const [search, setSearch] = React.useState("")
  const words = search.trim()
  const found = useQuery({
    queryKey: ["issues", "pick", project, words],
    queryFn: () => api.issuesList({ project, status: "all", q: words || undefined }, { limit: 20 }),
    enabled: open,
    staleTime: 10_000,
  })
  // An id typed whole is looked up by itself: among many issues it may not be in the first page of
  // matches (WEB-1 also matches WEB-10..WEB-19 and so on).
  const id = /^[a-z][a-z0-9]*-\d+$/i.test(words) ? words.toUpperCase() : ""
  const exact = useQuery({
    queryKey: ["issues", "pick-id", id],
    queryFn: () => api.issuesGet(id, { activityLimit: 1 }).catch((e) => (e instanceof ApiError && e.status < 500 ? null : Promise.reject(e))),
    enabled: open && id !== "",
    staleTime: 10_000,
  })
  const skip = new Set(exclude.map((k) => k.toUpperCase()))
  const hit = id && exact.data?.project === project ? [exact.data] : []
  // Nothing to pick until the lookup answers: a match shown before it would keep the keyboard's
  // selection (WEB-10, say) when the id itself arrives on top, and Enter would take the wrong one.
  const waiting = found.isPending || (id !== "" && exact.isPending)
  const issues = waiting ? [] : [...hit, ...(found.data?.issues ?? []).filter((i) => i.key !== id)].filter((i) => !skip.has(i.key))
  return (
    <Picker trigger={children} open={open} onOpenChange={setOpen} search={search} onSearch={setSearch} placeholder={placeholder} label={label} shouldFilter={false} align="end" loading={waiting}
      // As wide as the titles need, so similar ones can be told apart; nearly full width on phones.
      width="w-[calc(100vw-1rem)] sm:w-max sm:min-w-60 sm:max-w-[360px]">
      {waiting && <div className="py-4 text-center text-xs text-muted-foreground">Searching…</div>}
      {issues.map((i) => (
        <PickerItem
          key={i.key}
          value={i.key}
          onSelect={() => {
            setOpen(false)
            setSearch("")
            onPick(i.key)
          }}
          data-pick-issue={i.key}
        >
          <IssueStatusIcon status={i.status} />
          <span className="shrink-0 font-mono text-2xs text-muted-foreground">{i.key}</span>
          <span className="min-w-0 truncate">{i.title}</span>
        </PickerItem>
      ))}
      {found.data?.next && <div className="px-2 py-1.5 text-2xs text-muted-foreground" data-pick-more>More match: type more of the title, or the id</div>}
    </Picker>
  )
}
