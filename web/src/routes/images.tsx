import { useNavigate, useSearch } from "@tanstack/react-router"
import { useQuery } from "@tanstack/react-query"
import { BoxIcon } from "lucide-react"
import { ImagesTable } from "@/components/image-status"
import { EmptyState, LoadError } from "@/components/load-error"
import { Page } from "@/components/shell"
import { PageTitle } from "@/components/simple-table"
import { Skeleton } from "@/components/ui/skeleton"
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs"
import { useNow } from "@/hooks/use-now"
import { q } from "@/lib/api/queries"
import { formatBytes } from "@/lib/format"
import { useSession } from "@/lib/session"

export function ImagesPage() {
  const search = useSearch({ from: "/app/images" })
  const navigate = useNavigate({ from: "/images" })
  const now = useNow(30_000)
  const { can } = useSession()
  const images = useQuery({ ...q.images(), refetchInterval: (query) => (query.state.data?.some((i) => i.state === "building") ? 5_000 : false) })
  const settings = useQuery(q.settings())
  const all = images.data ?? []
  const projects = [...new Set(all.map((i) => i.project))].sort()
  const shown = search.project ? all.filter((i) => i.project === search.project) : all
  const stored = all.reduce((n, i) => n + (i.state === "built" ? (i.size ?? 0) : 0), 0)
  const s = settings.data
  return (
    <Page crumbs={[{ label: "Images" }]}>
      <div className="mx-auto max-w-[1120px] px-4 py-5 md:px-6">
        <PageTitle
          title="Images"
          sub={
            <>
              Built by machines from project repositories and kept on the server ({formatBytes(stored)}); machines without one load it from here.
              {s && ` Kept while used within ${s.image_retention === "0" ? "forever" : s.image_retention}, plus each project's newest ${s.image_keep} per platform.`}
            </>
          }
        >
          {projects.length > 1 && (
            <Tabs value={search.project ?? ""} onValueChange={(v) => navigate({ search: { project: v || undefined }, replace: true })}>
              <TabsList className="h-7">
                <TabsTrigger value="" className="px-2 text-xs">
                  All
                </TabsTrigger>
                {projects.map((p) => (
                  <TabsTrigger key={p} value={p} className="px-2 text-xs">
                    {p}
                  </TabsTrigger>
                ))}
              </TabsList>
            </Tabs>
          )}
        </PageTitle>
        {images.isError ? (
          <LoadError error={images.error} what="images" />
        ) : images.isPending ? (
          <Skeleton className="h-40 w-full rounded-lg" />
        ) : shown.length === 0 ? (
          <EmptyState icon={BoxIcon} title="No images yet">
            <p className="max-w-md text-sm text-muted-foreground">
              A project with <code className="font-mono text-xs">build:</code> instead of <code className="font-mono text-xs">image:</code> gets its image built by the first machine
              that runs one of its jobs; it appears here once a job asks for it.
            </p>
          </EmptyState>
        ) : (
          <ImagesTable images={shown} now={now} canDelete={can("admin")} showProject />
        )}
      </div>
    </Page>
  )
}
