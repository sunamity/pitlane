import * as React from "react"

/** True when a key press belongs to a text field, an open menu, dialog or the palette. */
export function isTyping(e: KeyboardEvent): boolean {
  const t = e.target as HTMLElement | null
  if (!t) return false
  if (t.isContentEditable) return true
  const tag = t.tagName
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return true
  return false
}

function overlayOpen(): boolean {
  return !!document.querySelector('[role="dialog"], [role="alertdialog"], [role="menu"], [role="listbox"]')
}

type Binding = { keys: string; handler: (e: KeyboardEvent) => void; allowInOverlay?: boolean }

/**
 * Global single keys and two-key sequences ("g q"). Ignored while typing or while a dialog,
 * menu or the command palette is open. Modifier combos are written "mod+k" (⌘ or Ctrl).
 */
export function useHotkeys(bindings: Binding[], deps: React.DependencyList = []) {
  const ref = React.useRef(bindings)
  ref.current = bindings
  React.useEffect(() => {
    let pending: string | null = null
    let timer: number | undefined
    const onKey = (e: KeyboardEvent) => {
      if (e.defaultPrevented) return
      const mod = e.metaKey || e.ctrlKey
      const key = e.key.length === 1 ? e.key.toLowerCase() : e.key
      for (const b of ref.current) {
        if (b.keys.startsWith("mod+") && mod && key === b.keys.slice(4)) {
          e.preventDefault()
          b.handler(e)
          return
        }
      }
      if (mod || e.altKey || isTyping(e)) return
      // Enter and Space belong to a focused button, link or menu item, not to the page.
      if ((key === "Enter" || key === " ") && (e.target as HTMLElement | null)?.closest?.('button, a[href], [role="button"], [role="menuitem"], [role="option"], [role="tab"], summary')) return
      const blocked = overlayOpen()
      const combo = pending ? `${pending} ${key}` : key
      for (const b of ref.current) {
        if (b.keys === combo && (!blocked || b.allowInOverlay)) {
          e.preventDefault()
          pending = null
          b.handler(e)
          return
        }
      }
      if (!blocked && ref.current.some((b) => b.keys.startsWith(`${key} `))) {
        pending = key
        window.clearTimeout(timer)
        timer = window.setTimeout(() => (pending = null), 1200)
        return
      }
      pending = null
    }
    window.addEventListener("keydown", onKey)
    return () => {
      window.removeEventListener("keydown", onKey)
      window.clearTimeout(timer)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, deps)
}
