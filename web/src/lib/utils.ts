export { cn } from "cn"

/** A box that scrolls sideways (a code block, a wide table, the board, the log): a tab stop, so the
 * arrow keys scroll it, with the app's focus ring. Goes with tabIndex={0}, a role and a label. */
export const scrollBox = "outline-none focus-visible:ring-3 focus-visible:ring-ring/50"
