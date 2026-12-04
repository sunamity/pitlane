import { useQuery } from "@tanstack/react-query"
import { q } from "@/lib/api/queries"
import { scopeAllows, type Project } from "@/lib/api/types"
import { useSession } from "@/lib/session"

/** Whether a login with these scopes may read the project's Work view: the server's rule
 * (vcs.expose, default operate; a project without vcs shows only its jobs' branches). */
export const canSeeWork = (p: Project, scopes: readonly string[] | null | undefined) => !p.spec.vcs || scopeAllows(scopes, p.spec.vcs.expose || "operate")

/** Whether the Work page has anything this login may see (the sidebar, palette and `g w`). An
 * operate login always may; others ask the projects list. */
export function useWorkVisible(): boolean {
  const { session, can } = useSession()
  const operate = can("operate")
  const some = useQuery({ ...q.projects(), enabled: !operate, select: (ps) => ps.some((p) => canSeeWork(p, session.scopes)) })
  return operate || !!some.data
}
