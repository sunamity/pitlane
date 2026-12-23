// Dependencies between issues: the quiet sign on a row or card that an issue waits for open
// issues, and the issue page's lists of what it is blocked by and what it blocks.
import type * as React from "react"
import { Link } from "@tanstack/react-router"
import { LockIcon, PlusIcon, XIcon } from "lucide-react"
import { IssueStatusIcon } from "@/components/issue-icons"
import { IssuePicker } from "@/components/issue-pickers"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import type { Issue, IssueDep } from "@/lib/api/types"
import { blockedText, openBlockers, statusLabel, useIssueDeps } from "@/lib/issues"
import { cn } from "@/lib/utils"

/** On a row or card: that the issue waits for open issues, and how many. Nothing otherwise. */
export function BlockedMark({ issue: i, className }: { issue: Issue; className?: string }) {
  const open = openBlockers(i)
  if (open.length === 0) return null
  const text = blockedText(open.length)
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span className={cn("inline-flex shrink-0 items-center gap-1 text-2xs whitespace-nowrap text-muted-foreground", className)} data-blocked={open.length} role="img" aria-label={text}>
          <LockIcon className="size-3 shrink-0" aria-hidden />
          <span aria-hidden>Blocked by {open.length}</span>
        </span>
      </TooltipTrigger>
      <TooltipContent className="flex-col items-start gap-0.5">
        <span>{text}</span>
        {open.map((d) => (
          <span key={d.key} className="text-muted-foreground">
            <span className="font-mono">{d.key}</span> {d.title}
          </span>
        ))}
      </TooltipContent>
    </Tooltip>
  )
}

/** One dependency: the other issue's status, key and title, and (canEdit) a remove button that
 * shows on hover or focus, and always on a touch screen. */
function DepRow({ d, onRemove, removeLabel }: { d: IssueDep; onRemove?: () => void; removeLabel: string }) {
  const closed = d.status === "done" || d.status === "cancelled"
  return (
    <div className="group/dep -mx-1.5 flex h-7 min-w-0 items-center gap-1 rounded-md hover:bg-hover focus-within:bg-hover" data-dep={d.key} data-dep-status={d.status}>
      <Link
        to="/issues/$key"
        params={{ key: d.key }}
        className="flex h-full min-w-0 flex-1 items-center gap-2 rounded-md pl-1.5 text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring"
        title={`${d.key} ${d.title} · ${statusLabel(d.status)}${d.status === "cancelled" ? ": no longer blocks" : ""}`}
      >
        <IssueStatusIcon status={d.status} />
        <span className="shrink-0 font-mono text-xs text-muted-foreground">{d.key}</span>
        <span className={cn("min-w-0 truncate", closed && "text-muted-foreground", d.status === "cancelled" && "line-through decoration-faint")}>{d.title}</span>
      </Link>
      {onRemove && (
        <button
          type="button"
          onClick={onRemove}
          aria-label={removeLabel}
          className="mr-0.5 grid size-6 shrink-0 place-items-center rounded-md text-muted-foreground opacity-0 outline-none group-focus-within/dep:opacity-100 group-hover/dep:opacity-100 hover:bg-accent hover:text-foreground focus:opacity-100 focus-visible:ring-2 focus-visible:ring-ring pointer-coarse:opacity-60"
          data-dep-remove={d.key}
        >
          <XIcon className="size-3.5" />
        </button>
      )}
    </div>
  )
}

function Group({ title, add, children, empty }: { title: string; add?: React.ReactNode; children: React.ReactNode; empty: boolean }) {
  return (
    <div>
      <div className="flex h-6 items-center gap-2">
        <h2 className="text-xs font-medium text-muted-foreground">{title}</h2>
        {add && <span className="ml-auto">{add}</span>}
      </div>
      {!empty && <div className="grid grid-cols-1 gap-px">{children}</div>}
    </div>
  )
}

function AddButton({ label, ...props }: { label: string } & React.ComponentProps<"button">) {
  return (
    <button
      type="button"
      aria-label={label}
      className="-mr-1 grid size-6 place-items-center rounded-md text-muted-foreground outline-none hover:bg-hover hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring data-[state=open]:bg-hover"
      {...props}
    >
      <PlusIcon className="size-3.5" />
    </button>
  )
}

/**
 * The side panel's dependencies: what the issue is blocked by and what it blocks, each with an
 * Add (an issue of the same project) and a remove per row. Nothing when there are none and the
 * login may not change them.
 */
export function IssueDeps({ issue: i, canEdit }: { issue: Issue; canEdit: boolean }) {
  const deps = useIssueDeps()
  const blockedBy = i.blocked_by ?? []
  const blocks = i.blocks ?? []
  if (!canEdit && blockedBy.length === 0 && blocks.length === 0) return null
  const taken = [i.key, ...blockedBy.map((d) => d.key), ...blocks.map((d) => d.key)]
  const open = openBlockers(i)
  return (
    <section className="border-b px-4 py-3" aria-label="Dependencies" data-issue-deps>
      <div className="grid grid-cols-1 gap-2">
        <Group
          title={open.length > 0 ? `Blocked by · ${open.length} open` : "Blocked by"}
          empty={blockedBy.length === 0}
          add={
            canEdit && (
              <IssuePicker project={i.project} exclude={taken} label={`${i.key} is blocked by`} placeholder="Waits for…" onPick={(k) => deps.mutate({ issue: i.key, blocker: k })}>
                <AddButton label={`Add an issue ${i.key} is blocked by`} data-dep-add="blocked_by" />
              </IssuePicker>
            )
          }
        >
          {blockedBy.map((d) => (
            <DepRow key={d.key} d={d} removeLabel={`${i.key} is no longer blocked by ${d.key}`} onRemove={canEdit ? () => deps.mutate({ issue: i.key, blocker: d.key, remove: true }) : undefined} />
          ))}
        </Group>
        <Group
          title="Blocks"
          empty={blocks.length === 0}
          add={
            canEdit && (
              <IssuePicker project={i.project} exclude={taken} label={`${i.key} blocks`} placeholder="Blocks…" onPick={(k) => deps.mutate({ issue: k, blocker: i.key })}>
                <AddButton label={`Add an issue ${i.key} blocks`} data-dep-add="blocks" />
              </IssuePicker>
            )
          }
        >
          {blocks.map((d) => (
            <DepRow key={d.key} d={d} removeLabel={`${d.key} is no longer blocked by ${i.key}`} onRemove={canEdit ? () => deps.mutate({ issue: d.key, blocker: i.key, remove: true }) : undefined} />
          ))}
        </Group>
      </div>
    </section>
  )
}
