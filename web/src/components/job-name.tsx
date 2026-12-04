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

type Named = Pick<Job, "title" | "project" | "scope">

/** The job's title, or project/scope when it has none. */
export function JobName({ job }: { job: Named }) {
  return job.title ? <>{job.title}</> : <ScopeName job={job} />
}

/** JobName as text, for toasts, tooltips and labels. */
export const jobLabel = (j: Named) => j.title || `${j.project}/${j.scope}`
