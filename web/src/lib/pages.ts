import * as React from "react"
import type { InfiniteData, UseInfiniteQueryResult } from "@tanstack/react-query"

/**
 * A list read a page at a time, as one list: the pages read so far in the server's order, each
 * item once (a page boundary can move under a change).
 */
export function usePages<T>(r: UseInfiniteQueryResult<InfiniteData<T[]>>, idOf: (t: T) => string | number) {
  const pages = r.data?.pages
  const items = React.useMemo(
    () => [...new Map((pages ?? []).flat().map((t) => [idOf(t), t])).values()],
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [pages],
  )
  return {
    items,
    /** The server has more than the pages read so far. */
    more: !!r.hasNextPage,
    loadMore: () => void r.fetchNextPage(),
    loadingMore: r.isFetchingNextPage,
    isPending: r.isPending,
    error: r.error,
  }
}
