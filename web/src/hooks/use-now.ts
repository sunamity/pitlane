import * as React from "react"

/** The current time, re-rendering every `ms` (for elapsed durations and "3m ago"). */
export function useNow(ms = 1000): number {
  const [t, setT] = React.useState(Date.now)
  React.useEffect(() => {
    const id = window.setInterval(() => setT(Date.now()), ms)
    return () => window.clearInterval(id)
  }, [ms])
  return t
}
