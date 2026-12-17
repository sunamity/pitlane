import * as React from "react"
import { useMutation } from "@tanstack/react-query"
import { BotIcon, CheckIcon, CopyIcon, LinkIcon, TerminalIcon } from "lucide-react"
import { CopyButton, useCopy } from "@/components/bits"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import * as api from "@/lib/api/client"
import { ApiError } from "@/lib/api/http"
import { formatDateTime } from "@/lib/format"
import { cn, scrollBox } from "@/lib/utils"

export function Field({ label, hint, children, className }: { label: string; hint?: string; children: React.ReactNode; className?: string }) {
  return (
    <label className={cn("grid content-start gap-1.5", className)}>
      <span className="text-xs font-medium text-foreground/90">{label}</span>
      {children}
      {hint && <span className="text-2xs text-muted-foreground">{hint}</span>}
    </label>
  )
}

export function AddMachineDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (o: boolean) => void }) {
  const [labels, setLabels] = React.useState("")
  // Short by default: the code also goes into a coding agent's chat with the prompt.
  const [ttl, setTtl] = React.useState("1h")
  const invite = useMutation({
    // A refusal (e.g. no public_url behind the tunnel) shows in the dialog, next to the button.
    mutationFn: () => api.machinesInvite({ labels: labelList(labels), ttl }),
  })

  React.useEffect(() => {
    if (!open) invite.reset()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])

  const inv = invite.data
  // The join code stays in the environment (PITLANE_JOIN_CODE), never on a command line.
  const command = inv?.install_command ?? inv?.join_command ?? ""
  const prompt = inv?.agent_prompt ?? ""
  const gh = inv?.gh_install_command ?? ""
  const join = inv?.join_command ?? ""
  const link = inv?.join_link ?? ""
  // The server answers over TLS from anywhere (serve.yaml tls): no tailnet to join first.
  const direct = (inv?.server ?? "").startsWith("https://")

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[calc(100svh-2rem)] grid-cols-[minmax(0,1fr)] gap-0 overflow-y-auto p-0 sm:max-w-[560px]">
        <DialogHeader className="gap-1 border-b px-5 pt-4 pb-3.5">
          <DialogTitle className="text-base">Add a machine</DialogTitle>
          <DialogDescription className="text-sm text-pretty">
            {inv
              ? "Give the prompt to a coding agent on the machine, or run the command there yourself. The machine appears in this list once it has joined."
              : "Create a one-time join code. You get a prompt for a coding agent on the machine, and the install command."}
          </DialogDescription>
        </DialogHeader>
        <div className="flex min-w-0 flex-col gap-4 px-5 py-4">
          {!inv && (
            <>
              <Field label="Labels" hint="Jobs can require these">
                <Input value={labels} onChange={(e) => setLabels(e.target.value)} placeholder="mac, arm64" className="h-8 text-sm" />
              </Field>
              <div className="flex items-end gap-3">
                <Field label="Code expires after" className="w-40">
                  <Select value={ttl} onValueChange={setTtl}>
                    <SelectTrigger className="w-full text-sm">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value="1h">1 hour</SelectItem>
                      <SelectItem value="24h">24 hours</SelectItem>
                      <SelectItem value="168h">7 days</SelectItem>
                    </SelectContent>
                  </Select>
                </Field>
                <Button size="sm" onClick={() => invite.mutate()} disabled={invite.isPending} className="ml-auto">
                  Create join code
                </Button>
              </div>
              <p data-invite-no-code className="text-2xs text-pretty text-muted-foreground">
                Without a code: run the installer with only <code className="font-mono">--server</code>, then approve the machine here under Pending with the verification code it shows.
              </p>
            </>
          )}
          {invite.error && (
            <p role="alert" data-invite-error className="rounded-md border border-st-failed/30 bg-st-failed/8 px-2.5 py-1.5 text-xs text-pretty text-foreground/90">
              {invite.error instanceof ApiError ? invite.error.message : String(invite.error)}
            </p>
          )}
          {inv && (
            <>
              {inv.warning && <p className="rounded-md border border-st-lost/30 bg-st-lost/8 px-2.5 py-1.5 text-xs text-foreground/90">{inv.warning}</p>}
              {link && (
                <Block icon={<LinkIcon />} title="Link to send" text={link} what="Join link" primary copyLabel="Copy link">
                  <div data-invite-link className="grid gap-1 px-3 py-2.5">
                    <code className="font-mono text-xs break-all text-foreground">{link}</code>
                    <span className="text-2xs text-pretty text-muted-foreground">
                      For the computer's owner, from anywhere: it shows the one command for Windows, macOS or Linux
                      {direct ? "." : inv.tailnet_keys ? ", and the computer joins the tailnet by itself." : "; they sign in to Tailscale once."} On Windows it keeps running with nobody signed in.
                    </span>
                  </div>
                </Block>
              )}
              {prompt && (
                <Block icon={<BotIcon />} title="Prompt for a coding agent" text={prompt} what="Agent prompt" primary={!link}>
                  <pre tabIndex={0} role="region" aria-label="Agent prompt" className={cn("max-h-56 overflow-y-auto px-3 py-2.5 font-sans text-xs leading-5 whitespace-pre-wrap [overflow-wrap:anywhere]", scrollBox)}>
                    {prompt}
                  </pre>
                </Block>
              )}
              <Block icon={<TerminalIcon />} title={prompt ? "Or run it yourself" : "Install and join"} text={command} what="Install command">
                <pre tabIndex={0} role="region" aria-label="Install command" className={cn("overflow-x-auto px-3 py-2.5 font-mono text-xs leading-5", scrollBox)}>
                  <span className="text-faint select-none">$ </span>
                  {breakCommand(command)}
                </pre>
              </Block>
              <details data-invite-other className="group rounded-md border px-3 py-2 text-2xs text-muted-foreground">
                <summary className="cursor-pointer text-xs font-medium text-foreground/90 select-none">Other ways to join</summary>
                <div className="mt-2 grid min-w-0 gap-2.5">
                  {[
                    { label: "Windows, in PowerShell as administrator (what the link shows):", cmd: inv.windows_command ?? "", what: "Windows command" },
                    { label: direct ? "macOS or Linux (what the link shows):" : "macOS or Linux not on the server's tailnet yet (what the link shows):", cmd: inv.public_install_command ?? "", what: "public install command" },
                    { label: direct ? "With gh signed in (the installer from the GitHub release):" : "Not on the server's tailnet yet, with gh signed in (it sets up Tailscale first):", cmd: gh, what: "gh install command" },
                    { label: "Pitlane already installed on the machine:", cmd: join, what: "join command" },
                  ]
                    .filter((c) => c.cmd && c.cmd !== command)
                    .map((c) => (
                      <div key={c.what} className="grid min-w-0 gap-1">
                        <span className="text-pretty">{c.label}</span>
                        <div className="flex min-w-0 items-start gap-2 rounded-md border bg-subtle px-3 py-2">
                          <code className="min-w-0 flex-1 font-mono text-xs break-all text-foreground">{c.cmd}</code>
                          <CopyButton text={c.cmd} label={`Copy ${c.what}`} message="Command copied" />
                        </div>
                      </div>
                    ))}
                  {direct ? (
                    <p className="text-pretty">
                      For a CPU or memory budget, create the invite with <code className="font-mono break-words">pitlane machine invite --cpus N --memory 8GiB</code>.
                    </p>
                  ) : (
                    <p className="text-pretty">
                      Own Tailscale account: ask the server's admin to share the server machine with you, accept the share link, then run the install command. For a CPU or memory budget, or a share link inside the gh command, create the invite with{" "}
                      <code className="font-mono break-words">pitlane machine invite --cpus N --memory 8GiB --share-link URL</code>.
                    </p>
                  )}
                </div>
              </details>
              <p data-invite-meta className="text-2xs text-pretty text-muted-foreground">
                Works once · expires {formatDateTime(inv.expires_at)}.{" "}
                {direct
                  ? `The command reaches the server over the internet${inv.server_pin ? ", trusting only its pinned key" : ""}.`
                  : "The command needs the server's tailnet; the prompt also covers a machine that is not on it yet."}{" "}
                Jobs get all CPUs and half the memory; change that on this page later.
              </p>
            </>
          )}
        </div>
        <DialogFooter className="mx-0 mb-0 rounded-b-xl border-t bg-subtle px-5 py-3">
          <Button variant="ghost" size="sm" onClick={() => onOpenChange(false)}>
            {inv ? "Done" : "Cancel"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

/** A titled box of text to copy: the agent prompt or the install command. */
function Block({ icon, title, text, what, primary, copyLabel = "Copy prompt", children }: { icon: React.ReactNode; title: string; text: string; what: string; primary?: boolean; copyLabel?: string; children: React.ReactNode }) {
  const { copied, copy } = useCopy()
  return (
    <div className="grid min-w-0 gap-1.5">
      <div className="flex items-center justify-between gap-3">
        <span className="flex items-center gap-1.5 text-xs font-medium text-foreground/90 [&_svg]:size-3.5 [&_svg]:text-muted-foreground">
          {icon}
          {title}
        </span>
        <Button size="xs" variant={primary ? "default" : "outline"} className={primary ? undefined : "bg-background shadow-none"} onClick={() => copy(text, `${what} copied`)} aria-label={primary || copied ? undefined : `Copy ${what.toLowerCase()}`}>
          {copied ? <CheckIcon /> : <CopyIcon />}
          {copied ? "Copied" : primary ? copyLabel : "Copy"}
        </Button>
      </div>
      <div className="min-w-0 rounded-md border bg-subtle">{children}</div>
    </div>
  )
}

/** The install command over lines, at the pipe and before the flags, for reading; copied as one line. */
function breakCommand(cmd: string): string {
  return cmd.replace(" | ", " \\\n  | ").replace(" sh -s -- ", " sh -s -- \\\n    ")
}

export function labelList(s: string) {
  return s
    .split(/[,\s]+/)
    .map((x) => x.trim())
    .filter(Boolean)
}
