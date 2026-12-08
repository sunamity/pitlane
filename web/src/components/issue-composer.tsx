// Screenshots pasted or dropped into a comment or a new issue's description: kept here with a
// preview until the comment or issue exists, then uploaded to it (issues.attach) one by one.
import * as React from "react"
import { FilmIcon, XIcon } from "lucide-react"
import * as api from "@/lib/api/client"
import { formatBytes } from "@/lib/format"
import { cn } from "@/lib/utils"

const ACCEPTED = ["image/png", "image/jpeg", "image/webp", "image/gif", "video/mp4", "video/webm"]

export interface Pending {
  id: number
  file: File
  /** A data: URL of an image, for its preview (the page's CSP allows data: images, not blob:);
   * empty while it is read, and for a video. */
  url: string
}

/** The images and videos of a paste or drop (anything else is left to the text field). */
export function mediaFiles(dt: DataTransfer | null): File[] {
  return Array.from(dt?.files ?? []).filter((f) => ACCEPTED.includes(f.type))
}

let nextId = 1

const dataUrl = (f: File) =>
  new Promise<string>((resolve) => {
    const r = new FileReader()
    r.onload = () => resolve(typeof r.result === "string" ? r.result : "")
    r.onerror = () => resolve("")
    r.readAsDataURL(f)
  })

export function usePendingFiles() {
  const [files, setFiles] = React.useState<Pending[]>([])
  return {
    files,
    add: (fs: File[]) => {
      const added = fs.map((file) => ({ id: nextId++, file, url: "" }))
      setFiles((cur) => [...cur, ...added])
      for (const p of added) {
        if (!p.file.type.startsWith("image/")) continue
        void dataUrl(p.file).then((url) => setFiles((cur) => cur.map((x) => (x.id === p.id ? { ...x, url } : x))))
      }
    },
    remove: (id: number) => setFiles((cur) => cur.filter((p) => p.id !== id)),
    clear: () => setFiles([]),
  }
}

/** Uploads the files to the issue (to the comment with that seq, else its body), one at a time:
 * the server limits how fast one caller uploads. Returns the ones that failed, with why. */
export async function uploadAll(key: string, files: Pending[], comment?: number): Promise<{ file: Pending; error: unknown }[]> {
  const failed: { file: Pending; error: unknown }[] = []
  for (const p of files) {
    try {
      await api.issuesAttach(key, p.file, { comment })
    } catch (error) {
      failed.push({ file: p, error })
    }
  }
  return failed
}

/** The waiting files as small tiles, each with a remove button. */
export function PendingFiles({ files, onRemove, className }: { files: Pending[]; onRemove: (id: number) => void; className?: string }) {
  if (files.length === 0) return null
  return (
    <div className={cn("flex flex-wrap gap-2", className)} data-pending-files>
      {files.map((p) => (
        <figure key={p.id} className="group relative h-14 w-20 overflow-hidden rounded-md border bg-subtle" title={`${p.file.name} · ${formatBytes(p.file.size)}`}>
          {p.url ? (
            <img src={p.url} alt={p.file.name} className="size-full object-cover object-top" />
          ) : (
            <span className="grid size-full place-items-center gap-0.5 px-1 text-center">
              {p.file.type.startsWith("video/") && <FilmIcon className="size-4 text-muted-foreground" />}
              <span className="w-full truncate text-2xs text-muted-foreground">{p.file.name}</span>
            </span>
          )}
          <button
            type="button"
            onClick={() => onRemove(p.id)}
            aria-label={`Remove ${p.file.name}`}
            className="absolute top-0.5 right-0.5 grid size-5 place-items-center rounded-full bg-background/90 text-muted-foreground opacity-0 ring-1 ring-border group-hover:opacity-100 hover:text-foreground focus-visible:opacity-100 max-md:opacity-100"
          >
            <XIcon className="size-3" />
          </button>
        </figure>
      ))}
    </div>
  )
}

/** Props for a textarea (and its frame) that take pasted and dropped files; `dragging` is true
 * while files are held over it. */
export function useFileDrop(onFiles: (fs: File[]) => void, enabled = true) {
  const [dragging, setDragging] = React.useState(false)
  const depth = React.useRef(0)
  const hasFiles = (e: React.DragEvent) => Array.from(e.dataTransfer.types).includes("Files")
  return {
    dragging,
    frame: enabled
      ? {
          onDragEnter: (e: React.DragEvent) => {
            if (!hasFiles(e)) return
            depth.current++
            setDragging(true)
          },
          onDragLeave: (e: React.DragEvent) => {
            if (!hasFiles(e)) return
            depth.current = Math.max(0, depth.current - 1)
            if (depth.current === 0) setDragging(false)
          },
          onDragOver: (e: React.DragEvent) => {
            if (hasFiles(e)) e.preventDefault()
          },
          onDrop: (e: React.DragEvent) => {
            depth.current = 0
            setDragging(false)
            const fs = mediaFiles(e.dataTransfer)
            if (fs.length) {
              e.preventDefault()
              onFiles(fs)
            }
          },
        }
      : {},
    onPaste: (e: React.ClipboardEvent) => {
      if (!enabled) return
      const fs = mediaFiles(e.clipboardData)
      if (fs.length) {
        e.preventDefault()
        onFiles(fs)
      }
    },
  }
}
