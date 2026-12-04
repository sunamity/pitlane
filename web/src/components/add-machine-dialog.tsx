import * as React from "react"
import { useMutation } from "@tanstack/react-query"
import { CheckIcon, CopyIcon, TerminalIcon } from "lucide-react"
import { CopyButton, useCopy } from "@/components/bits"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import * as api from "@/lib/api/client"
import { ApiError } from "@/lib/api/http"
import { formatDateTime } from "@/lib/format"
import { cn } from "@/lib/utils"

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
  const [cpus, setCpus] = React.useState("")
  const [memory, setMemory] = React.useState("")
  const [ttl, setTtl] = React.useState("24h")
  const { copied, copy } = useCopy()
  // The server puts the budget into the commands (quoted), for `pitlane machine join`.
  const invite = useMutation({
    // A refusal (e.g. no public_url behind the tunnel) shows in the dialog, next to the button.
    mutationFn: () => api.machinesInvite({ labels: labelList(labels), ttl, cpus: Number(cpus) || undefined, memory: memory.trim() || undefined }),
  })

  React.useEffect(() => {
    if (!open) invite.reset()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])

  const inv = invite.data
  // The join code stays in the environment (PITLANE_JOIN_CODE), never on a command line.
  const command = inv?.install_command ?? ""
  const gh = inv?.gh_install_command ?? ""
  const join = inv?.join_command ?? ""

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[calc(100svh-2rem)] grid-cols-[minmax(0,1fr)] gap-0 overflow-y-auto p-0 sm:max-w-[560px]">
        <DialogHeader className="gap-1 border-b px-5 pt-4 pb-3.5">
          <DialogTitle className="text-base">Add a machine</DialogTitle>
          <DialogDescription className="text-sm">
            Create a one-time join code, then run the command on the machine. It pulls jobs that fit the budget you give it.
            <span data-invite-no-code className="mt-1 block text-xs">
              No code? Or run the installer with only <code className="font-mono text-2xs">--server</code> and approve it here, under Pending, with the verification code it shows (its digits appear only on the machine).
            </span>
          </DialogDescription>
        </DialogHeader>
        <div className="flex min-w-0 flex-col gap-4 px-5 py-4">
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-[1fr_88px_104px]">
            <Field label="Labels" hint="Jobs can require these" className="col-span-2 sm:col-span-1">
              <Input value={labels} onChange={(e) => setLabels(e.target.value)} placeholder="mac, arm64" className="h-8 text-sm" disabled={!!inv} />
            </Field>
            <Field label="CPUs">
              <Input value={cpus} onChange={(e) => setCpus(e.target.value)} inputMode="decimal" placeholder="all" className="h-8 text-sm tabular" disabled={!!inv} />
            </Field>
            <Field label="Memory">
              <Input value={memory} onChange={(e) => setMemory(e.target.value)} placeholder="half" className="h-8 text-sm" disabled={!!inv} />
            </Field>
          </div>
          <div className="flex items-end gap-3">
            <Field label="Code expires after" className="w-40">
              <Select value={ttl} onValueChange={setTtl} disabled={!!inv}>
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
            {!inv && (
              <Button size="sm" onClick={() => invite.mutate()} disabled={invite.isPending} className="ml-auto">
                Create join code
              </Button>
            )}
          </div>
          {invite.error && (
            <p role="alert" data-invite-error className="rounded-md border border-st-failed/30 bg-st-failed/8 px-2.5 py-1.5 text-xs text-pretty text-foreground/90">
              {invite.error instanceof ApiError ? invite.error.message : String(invite.error)}
            </p>
          )}
          {inv && (
            <div className="flex min-w-0 flex-col gap-2">
              <div className="flex items-start justify-between gap-3">
                <span className="flex shrink-0 items-center gap-1.5 text-xs font-medium whitespace-nowrap text-foreground/90">
                  <TerminalIcon className="size-3.5 text-muted-foreground" />
                  Install and join

                </span>
                <span className="text-right text-2xs text-muted-foreground">Works once · expires {formatDateTime(inv.expires_at)}</span>
              </div>
              <div className="group relative rounded-md border bg-subtle">
                <pre className="overflow-x-auto px-3 py-2.5 pr-20 font-mono text-xs leading-5">
                  <span className="text-faint select-none">$ </span>
                  {breakCommand(command)}
                </pre>
                <Button size="xs" variant="outline" className="absolute top-2 right-2 bg-background shadow-none" onClick={() => copy(command, "Join command copied")}>
                  {copied ? <CheckIcon /> : <CopyIcon />}
                  {copied ? "Copied" : "Copy"}
                </Button>
              </div>
              {inv.warning && <p className="rounded-md border border-st-lost/30 bg-st-lost/8 px-2.5 py-1.5 text-xs text-foreground/90">{inv.warning}</p>}
              {(inv.steps ?? []).length > 0 && (
                <div className="grid gap-1">
                  <span className="text-2xs font-medium text-foreground/80">The machine must reach the server first:</span>
                  <ul data-invite-steps className="space-y-1 text-2xs text-muted-foreground">
                    {(inv.steps ?? []).map((s, i) => (
                      <li key={i} className="text-pretty break-words">
                        {s}
                      </li>
                    ))}
                  </ul>
                </div>
              )}
              {[
                { label: "Not on the tailnet yet, with gh signed in:", cmd: gh, what: "gh install command" },
                { label: "Pitlane already installed there:", cmd: join, what: "join command" },
              ]
                .filter((c) => c.cmd)
                .map((c) => (
                  <div key={c.what} className="grid gap-1">
                    <span className="text-2xs text-muted-foreground">{c.label}</span>
                    <div className="flex items-start gap-2 rounded-md border bg-subtle px-3 py-2">
                      <code className="min-w-0 flex-1 font-mono text-xs break-all">{c.cmd}</code>
                      <CopyButton text={c.cmd} label={`Copy ${c.what}`} message="Command copied" />
                    </div>
                  </div>
                ))}
              <p className="text-2xs text-muted-foreground">
                Needs OrbStack, Docker Desktop or Docker Engine on the machine. Leave CPUs and memory empty to use all CPUs and half the RAM. The machine appears in
                this list once it has joined.
              </p>
            </div>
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
