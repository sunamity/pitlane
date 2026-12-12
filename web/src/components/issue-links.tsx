// What an issue is linked to, with the state of each: a pull request's stage on the Work view, a
// job's state, an approval's. Links carry only a kind and a ref; the states come from the queries
// the pages read anyway (one jobs list, one work list per project), never one request per row.
import * as React from "react"
import { Link } from "@tanstack/react-router"
import { useQueries, useQuery } from "@tanstack/react-query"
import { CircleCheckBigIcon, ExternalLinkIcon, GitBranchIcon, GitPullRequestIcon, SquareTerminalIcon } from "lucide-react"
import { httpUrl } from "@/components/bits"
import { jobLabel } from "@/components/job-name"
import { stateLabel, StatusIcon } from "@/components/status-icon"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import { q } from "@/lib/api/queries"
import type { Approval, Issue, IssueLink, Job, Project, WorkItem } from "@/lib/api/types"
import { formatAgo } from "@/lib/format"
import { latestLink, prNumber } from "@/lib/issues"
import { useSession } from "@/lib/session"
import { canSeeWork } from "@/lib/work"
import { cn } from "@/lib/utils"
import { StageIcon } from "@/routes/work"

const STAGE_TEXT: Record<string, string> = {
  building: "building",
  testing: "testing",
  failed: "failing",
  ready: "ready",
  merged: "merged",
  released: "released",
}

export interface LinkStates {
  job: (id: string) => Job | undefined
  pr: (project: string, n: number) => WorkItem | undefined
  pendingApproval: (project: string, subject: string) => Approval | undefined
}

const LinkCtx = React.createContext<LinkStates>({ job: () => undefined, pr: () => undefined, pendingApproval: () => undefined })

/** Reads the states of the issues' links for the rows and cards below it. */
export function LinkStatesProvider({ projects, children }: { projects: Project[]; children: React.ReactNode }) {
  const { session } = useSession()
  const jobs = useQuery(q.jobs({ limit: 200 }))
  const approvals = useQuery(q.approvals())
  const withWork = projects.filter((p) => p.spec.vcs && canSeeWork(p, session.scopes))
  const work = useQueries({ queries: withWork.map((p) => ({ ...q.work(p.name), meta: { showsForbidden: true }, retry: false })) })
  const workData = work.map((w) => w.data)
  const value = React.useMemo<LinkStates>(() => {
    const byJob = new Map((jobs.data ?? []).map((j) => [j.id, j]))
    const byPR = new Map<string, WorkItem>()
    for (const w of workData) for (const s of w?.stages ?? []) for (const it of s.items ?? []) if (it.number) byPR.set(`${w!.project}#${it.number}`, it)
    const pending = new Map((approvals.data ?? []).map((a) => [`${a.project} ${a.subject}`, a]))
    return { job: (id) => byJob.get(id), pr: (p, n) => byPR.get(`${p}#${n}`), pendingApproval: (p, s) => pending.get(`${p} ${s}`) }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [jobs.data, approvals.data, ...workData])
  return <LinkCtx.Provider value={value}>{children}</LinkCtx.Provider>
}

export const useLinkStates = () => React.useContext(LinkCtx)

/** In a row or card: the latest pull request with its stage, and the latest job with its state;
 * else a pending approval. Nothing when the issue has no links. */
export function LinkSummary({ issue: i, className }: { issue: Issue; className?: string }) {
  const s = useLinkStates()
  const pr = latestLink(i, "pr")
  const job = latestLink(i, "job")
  const n = pr ? prNumber(pr.ref) : undefined
  const item = n ? s.pr(i.project, n) : undefined
  const j = job ? s.job(job.ref) : undefined
  const approval = !pr && !job ? (i.links ?? []).map((l) => (l.kind === "approval" ? s.pendingApproval(i.project, l.ref) : undefined)).find(Boolean) : undefined
  if (!n && !job && !approval) return null
  return (
    <span className={cn("flex min-w-0 shrink-0 items-center gap-2.5 font-mono text-2xs text-muted-foreground", className)} data-link-summary>
      {n && (
        <span className="inline-flex items-center gap-1" title={item ? `#${n} ${item.title} · ${STAGE_TEXT[item.stage] ?? item.stage}` : `#${n}`} data-link-pr={n}>
          <GitPullRequestIcon className="size-3 text-faint" />#{n}
          {item && <StageIcon stage={item.stage} className="size-3" />}
        </span>
      )}
      {job && (
        <span className="inline-flex min-w-0 items-center gap-1" title={j ? `${jobLabel(j)} · ${stateLabel(j.state).toLowerCase()}` : job.ref} data-link-job={j?.state ?? ""}>
          {j ? <StatusIcon state={j.state} size={12} /> : <SquareTerminalIcon className="size-3 text-faint" />}
          <span className="max-w-24 truncate font-sans">{j ? j.title || j.scope : job.ref.slice(0, 8)}</span>
          {j && (j.state === "failed" || j.state === "error" || j.state === "lost") && <span className="font-sans text-st-failed">{j.state}</span>}
        </span>
      )}
      {approval && (
        <span className="inline-flex items-center gap-1.5 font-sans" data-link-approval>
          <span className="size-1.5 rounded-full bg-st-lost" />
          needs approval
        </span>
      )}
    </span>
  )
}

function LinkRow({ icon, children, state, to, href, title }: { icon: React.ReactNode; children: React.ReactNode; state?: React.ReactNode; to?: { to: string; search?: Record<string, string>; hash?: string; params?: Record<string, string> }; href?: string; title?: string }) {
  const body = (
    <>
      <span className="grid size-4 shrink-0 place-items-center text-muted-foreground">{icon}</span>
      <span className="min-w-0 flex-1 truncate">{children}</span>
      {state && <span className="flex shrink-0 items-center gap-1 text-2xs text-muted-foreground">{state}</span>}
    </>
  )
  const cls = "-mx-1.5 flex h-7 min-w-0 items-center gap-2 rounded-md px-1.5 text-sm hover:bg-hover"
  if (to) {
    return (
      // eslint-disable-next-line @typescript-eslint/no-explicit-any
      <Link {...(to as any)} className={cls} title={title}>
        {body}
      </Link>
    )
  }
  if (href) {
    return (
      <a href={href} target="_blank" rel="noopener noreferrer" className={cls} title={title}>
        {body}
      </a>
    )
  }
  return (
    <div className={cls} title={title}>
      {body}
    </div>
  )
}

function ApprovalLink({ project, l }: { project: string; l: IssueLink }) {
  const a = useQuery({ ...q.approval(project, l.ref), retry: false, meta: { showsForbidden: true, showsNotFound: true } })
  const state = a.data?.state
  const stale = state === "pending" && a.data?.stale
  const tab = stale || state === "draft" ? "all" : state === "approved" || state === "changes_requested" ? "decided" : undefined
  const label = stale ? "pending (stale)" : state === "pending" ? "needs approval" : state === "approved" ? "approved" : state === "changes_requested" ? "changes requested" : state ?? ""
  const dot = state === "pending" ? "bg-st-lost" : state === "approved" ? "bg-st-passed" : state === "changes_requested" ? "bg-st-failed" : "bg-st-queued"
  return (
    <LinkRow
      icon={<CircleCheckBigIcon className="size-3.5" />}
      to={{ to: "/approvals", search: { project, ...(tab ? { tab } : {}) }, hash: a.data ? `approval-${a.data.id}` : undefined }}
      state={
        state && (
          <>
            <span className={cn("size-1.5 rounded-full", dot)} />
            {label}
          </>
        )
      }
    >
      Approval <span className="font-mono text-xs text-muted-foreground">{l.ref.replace(/^branch:/, "")}</span>
    </LinkRow>
  )
}

function JobLink({ l, now }: { l: IssueLink; now: number }) {
  const s = useLinkStates()
  const listed = s.job(l.ref)
  const isGroup = l.ref.startsWith("g")
  const one = useQuery({ ...q.job(l.ref), enabled: !listed && !isGroup, retry: false, meta: { showsNotFound: true } })
  const grp = useQuery({ ...q.group(l.ref), enabled: isGroup, retry: false, meta: { showsNotFound: true } })
  const j = listed ?? one.data ?? grp.data
  return (
    <LinkRow
      icon={j ? <StatusIcon state={j.state} /> : <SquareTerminalIcon className="size-3.5" />}
      to={isGroup ? { to: "/groups/$id", params: { id: l.ref } } : { to: "/jobs/$id", params: { id: l.ref } }}
      title={j ? jobLabel(j) : l.ref}
      state={j && <>{stateLabel(j.state).toLowerCase()} · {formatAgo(j.finished_at ?? j.started_at ?? j.created_at, now)}</>}
    >
      {j ? jobLabel(j) : <span className="font-mono text-xs">{l.ref}</span>}
    </LinkRow>
  )
}

/** The side panel's list: every link with its state, each to its page. */
export function IssueLinks({ issue: i, now }: { issue: Issue; now: number }) {
  const s = useLinkStates()
  const links = i.links ?? []
  if (links.length === 0) return <p className="text-xs text-muted-foreground">None yet. Pull requests and jobs that name {i.key} show up here.</p>
  return (
    <div className="grid grid-cols-1 gap-px" data-issue-links>
      {links.map((l) => {
        const k = `${l.kind}:${l.ref}`
        if (l.kind === "pr") {
          const n = prNumber(l.ref)
          const it = n ? s.pr(i.project, n) : undefined
          const url = httpUrl(it?.url)
          return (
            <div key={k} className="flex min-w-0 items-center gap-1" data-link={k}>
              <div className="min-w-0 flex-1">
                <LinkRow
                  icon={<GitPullRequestIcon className="size-3.5" />}
                  to={{ to: "/work", search: { project: i.project, q: `#${n}` } }}
                  title={it?.title}
                  state={it && (
                    <>
                      <StageIcon stage={it.stage} className="size-3" />
                      {STAGE_TEXT[it.stage] ?? it.stage}
                    </>
                  )}
                >
                  <span className="font-mono text-xs text-muted-foreground">#{n}</span> {it?.title}
                </LinkRow>
              </div>
              {url && (
                <Tooltip>
                  <TooltipTrigger asChild>
                    <a href={url} target="_blank" rel="noopener noreferrer" className="grid size-6 shrink-0 place-items-center rounded-md text-muted-foreground hover:bg-hover hover:text-foreground" aria-label={`Open #${n}`}>
                      <ExternalLinkIcon className="size-3" />
                    </a>
                  </TooltipTrigger>
                  <TooltipContent>Open the pull request</TooltipContent>
                </Tooltip>
              )}
            </div>
          )
        }
        if (l.kind === "job")
          return (
            <div key={k} data-link={k}>
              <JobLink l={l} now={now} />
            </div>
          )
        if (l.kind === "approval")
          return (
            <div key={k} data-link={k}>
              <ApprovalLink project={i.project} l={l} />
            </div>
          )
        return (
          <div key={k} data-link={k}>
            <LinkRow icon={<GitBranchIcon className="size-3.5" />} to={{ to: "/work", search: { project: i.project, q: l.ref.replace(/^branch:/, "") } }}>
              <span className="font-mono text-xs">{l.ref.replace(/^branch:/, "")}</span>
            </LinkRow>
          </div>
        )
      })}
    </div>
  )
}
