import * as React from "react"

export type Theme = "light" | "dark" | "system"
const KEY = "pitlane-theme"

interface ThemeCtx {
  theme: Theme
  resolved: "light" | "dark"
  setTheme: (t: Theme) => void
}

const Ctx = React.createContext<ThemeCtx | null>(null)

function read(): Theme {
  try {
    const t = localStorage.getItem(KEY)
    if (t === "light" || t === "dark") return t
  } catch {
    /* storage blocked */
  }
  return "system"
}

const media = () => window.matchMedia("(prefers-color-scheme: dark)")

export function ThemeProvider({ children }: { children: React.ReactNode }) {
  const [theme, setThemeState] = React.useState<Theme>(read)
  const [systemDark, setSystemDark] = React.useState(() => media().matches)

  React.useEffect(() => {
    const m = media()
    const on = () => setSystemDark(m.matches)
    m.addEventListener("change", on)
    return () => m.removeEventListener("change", on)
  }, [])

  const resolved = theme === "system" ? (systemDark ? "dark" : "light") : theme
  React.useEffect(() => {
    const root = document.documentElement
    root.classList.toggle("dark", resolved === "dark")
    root.style.colorScheme = resolved
  }, [resolved])

  const setTheme = React.useCallback((t: Theme) => {
    try {
      if (t === "system") localStorage.removeItem(KEY)
      else localStorage.setItem(KEY, t)
    } catch {
      /* storage blocked */
    }
    setThemeState(t)
  }, [])

  const value = React.useMemo(() => ({ theme, resolved, setTheme }), [theme, resolved, setTheme])
  return <Ctx.Provider value={value}>{children}</Ctx.Provider>
}

export function useTheme() {
  const c = React.useContext(Ctx)
  if (!c) throw new Error("useTheme outside ThemeProvider")
  return c
}
