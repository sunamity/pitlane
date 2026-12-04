import { useNavigate } from "@tanstack/react-router"
import { ArrowUpToLineIcon, BanIcon, CopyIcon, ExternalLinkIcon, FilterIcon, GitCommitHorizontalIcon, MoreHorizontalIcon } from "lucide-react"
import { useAppActions } from "@/components/app-actions"
import { useCopy } from "@/components/bits"
import { Button } from "@/components/ui/button"
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuShortcut,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu"
import type { Job } from "@/lib/api/types"
import { useSession } from "@/lib/session"
import { cn } from "@/lib/utils"

export function JobRowMenu({ job, className }: { job: Job; className?: string }) {
  const navigate = useNavigate()
  const { requestCancel, prioritize } = useAppActions()
  const { copy } = useCopy()
  const { can, canCancel } = useSession()
  const active = (job.state === "queued" || job.state === "running") && canCancel(job)
  const l = job.labels ?? {}
  const filterLabel = l.pr ? `pr=${l.pr}` : l.session ? `session=${l.session}` : l.branch ? `branch=${l.branch}` : undefined
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button variant="ghost" size="icon-xs" className={cn("text-muted-foreground", className)} aria-label="Job actions" onClick={(e) => e.stopPropagation()}>
          <MoreHorizontalIcon />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-52" onClick={(e) => e.stopPropagation()}>
        <DropdownMenuItem onSelect={() => navigate({ to: "/jobs/$id", params: { id: job.id } })}>
          <ExternalLinkIcon /> Open
          <DropdownMenuShortcut>↵</DropdownMenuShortcut>
        </DropdownMenuItem>
        <DropdownMenuItem onSelect={() => copy(job.id, "Job id copied")}>
          <CopyIcon /> Copy id
        </DropdownMenuItem>
        <DropdownMenuItem onSelect={() => copy(job.commit, "Commit copied")}>
          <GitCommitHorizontalIcon /> Copy commit
        </DropdownMenuItem>
        {filterLabel && (
          <DropdownMenuItem onSelect={() => navigate({ to: "/", search: { label: filterLabel } })}>
            <FilterIcon /> Only {filterLabel}
          </DropdownMenuItem>
        )}
        {job.state === "queued" && can("operate") && (
          <DropdownMenuItem onSelect={() => prioritize(job)}>
            <ArrowUpToLineIcon /> Move to front
          </DropdownMenuItem>
        )}
        {active && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem variant="destructive" onSelect={() => requestCancel(job)}>
              <BanIcon /> Cancel…
              <DropdownMenuShortcut>C</DropdownMenuShortcut>
            </DropdownMenuItem>
          </>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  )
}
