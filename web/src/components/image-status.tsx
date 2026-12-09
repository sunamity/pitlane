import * as React from "react"
import { Link } from "@tanstack/react-router"
import { useMutation, useQueryClient } from "@tanstack/react-query"
import { LoaderIcon, Trash2Icon } from "lucide-react"
import { toast } from "sonner"
import { DataTable } from "@/components/simple-table"
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog"
import { Button } from "@/components/ui/button"
import * as api from "@/lib/api/client"
import type { ImageBuildSpec, ProjectImage } from "@/lib/api/types"
import { toastError } from "@/lib/errors"
import { formatAgo, formatBytes, formatDateTime } from "@/lib/format"
import { cn } from "@/lib/utils"

/** An image's state as a dot and a word: built (with size), building on a machine, or missing. */
export function ImageState({ im }: { im: ProjectImage }) {
  return (
    <span className="inline-flex items-center gap-1.5" data-image-state={im.state}>
      {im.state === "building" ? (
        <LoaderIcon className="size-3 animate-spin text-st-running" />
      ) : (
        <span className={cn("size-1.5 rounded-full", im.state === "built" ? "bg-st-passed" : "bg-muted-foreground/40")} />
      )}
      {im.state === "built" && <>built <span className="text-muted-foreground tabular">{formatBytes(im.size ?? 0)}</span></>}
      {im.state === "building" && <>building on {im.building_on}</>}
      {im.state === "missing" && <span className="text-muted-foreground">missing</span>}
    </span>
  )
}

/** The build a project or scope declares, in one line. */
export function BuildSpecLine({ build }: { build: ImageBuildSpec }) {
  const context = build.context || "."
  const dockerfile = build.dockerfile || (context === "." ? "Dockerfile" : `${context}/Dockerfile`)
  const args = Object.entries(build.args ?? {})
  return (
    <span className="font-mono text-xs">
      build <span className="text-muted-foreground">context</span> {context} <span className="text-muted-foreground">· dockerfile</span> {dockerfile}
      {args.length > 0 && (
        <>
          {" "}
          <span className="text-muted-foreground">· args</span> {args.map(([k, v]) => `${k}=${v}`).join(" ")}
        </>
      )}
    </span>
  )
}

/** The newest image of each platform: what the project's latest submit asked for. */
export function currentImages(images: ProjectImage[]): ProjectImage[] {
  const newest = new Map<string, ProjectImage>()
  for (const im of images) {
    const cur = newest.get(im.platform)
    if (!cur || Date.parse(im.last_used) > Date.parse(cur.last_used)) newest.set(im.platform, im)
  }
  return [...newest.values()].sort((a, b) => a.platform.localeCompare(b.platform))
}

export function ImagesTable({ images, now, canDelete, showProject }: { images: ProjectImage[]; now: number; canDelete: boolean; showProject?: boolean }) {
  const qc = useQueryClient()
  const [doomed, setDoomed] = React.useState<ProjectImage | null>(null)
  const del = useMutation({
    mutationFn: (im: ProjectImage) => api.imagesDelete(im.key, im.platform),
    onSuccess: (removed) => {
      void qc.invalidateQueries({ queryKey: ["images"] })
      toast(removed.length ? `Deleted ${removed[0].tag} (${removed[0].platform})` : "Nothing to delete")
    },
    onError: (e) => toastError(e, "Delete failed"),
  })
  const head = [...(showProject ? ["Project"] : []), "Key", "Platform", "State", "Built", "Last used", ""]
  return (
    <>
      <DataTable head={head} label="Images">
        {images.map((im) => (
          <tr key={`${im.key}/${im.platform}`} data-image={`${im.project}/${im.platform}`}>
            {showProject && (
              <td>
                <Link to="/projects/$name" params={{ name: im.project }} className="font-medium hover:underline">
                  {im.project}
                </Link>
              </td>
            )}
            <td className="font-mono text-xs" title={im.tag}>
              {im.key.slice(0, 12)}
            </td>
            <td className="text-xs text-muted-foreground">{im.platform}</td>
            <td className="text-xs">
              <ImageState im={im} />
            </td>
            <td className="text-xs text-muted-foreground">
              {im.built_at ? (
                <span title={formatDateTime(im.built_at)}>
                  {formatAgo(im.built_at, now)} on {im.built_by}
                </span>
              ) : (
                "—"
              )}
            </td>
            <td className="text-xs text-muted-foreground" title={formatDateTime(im.last_used)}>
              {formatAgo(im.last_used, now)}
            </td>
            <td className="w-8 text-right">
              {canDelete && im.state === "built" && (
                <Button size="icon-xs" variant="ghost" aria-label={`Delete ${im.tag} (${im.platform})`} onClick={() => setDoomed(im)}>
                  <Trash2Icon />
                </Button>
              )}
            </td>
          </tr>
        ))}
      </DataTable>
      <AlertDialog open={!!doomed} onOpenChange={(o) => !o && setDoomed(null)}>
        <AlertDialogContent className="sm:max-w-md">
          <AlertDialogHeader>
            <AlertDialogTitle className="text-base">Delete this image?</AlertDialogTitle>
            <AlertDialogDescription>
              The server forgets {doomed?.tag} for {doomed?.platform}. Machines keep their copies; the next machine that lacks it builds it again.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel size="sm">Cancel</AlertDialogCancel>
            <AlertDialogAction size="sm" onClick={() => doomed && del.mutate(doomed)}>
              Delete
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  )
}
