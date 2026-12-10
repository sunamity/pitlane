import type { Job } from "@/lib/api/types"

/** project/scope with a quiet slash. */
export function ScopeName({ job: j }: { job: Pick<Job, "project" | "scope"> }) {
  return (
    <>
      {j.project}
      <span className="px-0.5 font-normal text-faint">/</span>
      {j.scope}
    </>
  )
}

type Named = Pick<Job, "title" | "project" | "scope" | "shard" | "shards">

/** "2/4" for a shard, else nothing. */
export const shardLabel = (j: Pick<Job, "shard" | "shards">) => (j.shards && j.shards > 1 && j.shard ? `${j.shard}/${j.shards}` : "")

/** The job's title, or project/scope when it has none. */
export function JobName({ job }: { job: Named }) {
  const n = shardLabel(job)
  return (
    <>
      {job.title ? job.title : <ScopeName job={job} />}
      {n && <span className="pl-1.5 font-normal text-muted-foreground tabular-nums">{n}</span>}
    </>
  )
}

/** JobName as text, for toasts, tooltips and labels. */
export const jobLabel = (j: Named) => `${j.title || `${j.project}/${j.scope}`}${shardLabel(j) ? ` ${shardLabel(j)}` : ""}`
