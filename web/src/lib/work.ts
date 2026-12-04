import { useQuery } from "@tanstack/react-query"
import { q } from "@/lib/api/queries"
import type { Project } from "@/lib/api/types"
import { useSession } from "@/lib/session"

type Can = ReturnType<typeof useSession>["can"]

/** Whether this login may read the project's Work view: a project with vcs shows its pull
 * requests to its vcs.expose scope and above (default operate); one without, to everyone. */
export const canSeeWork = (p: Project, can: Can) => !p.spec.vcs || can(p.spec.vcs.expose === "read" ? "read" : "operate")

/** Whether the Work page has anything this login may see (the sidebar, palette and `g w`). */
export function useWorkVisible(): boolean {
  const { can } = useSession()
  const projects = useQuery(q.projects())
  return can("operate") || (projects.data ?? []).some((p) => canSeeWork(p, can))
}
