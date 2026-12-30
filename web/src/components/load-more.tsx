import { Button } from "@/components/ui/button"
import { cn } from "@/lib/utils"

/** At the end of a list the server has more of: read the next page. */
export function LoadMore({ list, shown, note, className }: { list: { loadMore: () => void; loadingMore: boolean }; shown: number; note?: string; className?: string }) {
  return (
    <div className={cn("flex items-center gap-3 border-b border-border/60 px-4 py-2 md:px-5", className)}>
      <Button variant="outline" size="sm" className="h-7 shadow-none" onClick={list.loadMore} disabled={list.loadingMore} data-load-more>
        {list.loadingMore ? "Loading…" : "Load more"}
      </Button>
      <span className="text-xs text-muted-foreground tabular">
        {note ? `${shown} loaded · ${note}` : `${shown} shown`}
      </span>
    </div>
  )
}
