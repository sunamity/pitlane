import * as React from "react"
import { useMutation } from "@tanstack/react-query"
import { CheckIcon, CopyIcon, TerminalIcon } from "lucide-react"
import { CopyButton, useCopy } from "@/components/bits"
import { toastError } from "@/lib/errors"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { Input } from "@/components/ui/input"
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select"
import * as api from "@/lib/api/client"
import { formatDateTime } from "@/lib/format"
import { cn } from "@/lib/utils"

function Field({ label, hint, children, className }: { label: string; hint?: string; children: React.ReactNode; className?: string }) {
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
  const invite = useMutation({ mutationFn: () => api.machinesInvite(labelList(labels), ttl), onError: (e) => toastError(e, "Could not create a join code") })

  React.useEffect(() => {
    if (!open) invite.reset()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])

  const inv = invite.data
  // The budget flags apply to `pitlane machine join` (and the installer passes them through).
  const budget = [cpus.trim() && `--cpus ${cpus.trim()}`, memory.trim() && `--memory ${memory.trim()}`].filter((x): x is string => !!x)
  const joinParts = inv
    ? [
        "pitlane machine join",
        `--server ${inv.server}`,
        `--code ${inv.code}`,
        ...budget,
      ] // the invite's labels come with the code
    : []
  // A newer server returns ready commands: install_command installs pitlane and joins in one go.
  const primary = inv?.install_command ? [inv.install_command, ...budget].join(" ") : joinParts.join(" ")
  const secondary = inv?.install_command ? (inv.join_command ? [inv.join_command, ...budget].join(" ") : joinParts.join(" ")) : ""
  const command = primary
  // Shown one flag per line with continuations; copied as one line.
  const pretty = inv?.install_command ? primary : joinParts.length ? [joinParts[0], ...pairs(joinParts.slice(1))].join(" \\\n    ") : ""

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-h-[calc(100svh-2rem)] grid-cols-[minmax(0,1fr)] gap-0 overflow-y-auto p-0 sm:max-w-[560px]">
        <DialogHeader className="gap-1 border-b px-5 pt-4 pb-3.5">
          <DialogTitle className="text-base">Add a machine</DialogTitle>
          <DialogDescription className="text-sm">
            Create a one-time join code, then run the command on the machine. It pulls jobs that fit the budget you give it.
          </DialogDescription>
        </DialogHeader>
        <div className="flex min-w-0 flex-col gap-4 px-5 py-4">
          <div className="grid grid-cols-2 gap-3 sm:grid-cols-[1fr_88px_104px]">
            <Field label="Labels" hint="Jobs can require these" className="col-span-2 sm:col-span-1">
              <Input value={labels} onChange={(e) => setLabels(e.target.value)} placeholder="mac, arm64" className="h-8 text-sm" disabled={!!inv} />
            </Field>
            <Field label="CPUs">
              <Input value={cpus} onChange={(e) => setCpus(e.target.value)} inputMode="decimal" placeholder="all" className="h-8 text-sm tabular" />
            </Field>
            <Field label="Memory">
              <Input value={memory} onChange={(e) => setMemory(e.target.value)} placeholder="8GiB" className="h-8 text-sm" />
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
          {inv && (
            <div className="flex min-w-0 flex-col gap-2">
              <div className="flex items-start justify-between gap-3">
                <span className="flex shrink-0 items-center gap-1.5 text-xs font-medium whitespace-nowrap text-foreground/90">
                  <TerminalIcon className="size-3.5 text-muted-foreground" />
                  {inv.install_command ? "Install and join" : "Run on the new machine"}
                </span>
                <span className="text-right text-2xs text-muted-foreground">Works once · expires {formatDateTime(inv.expires_at)}</span>
              </div>
              <div className="group relative rounded-md border bg-subtle">
                <pre className="overflow-x-auto px-3 py-2.5 pr-20 font-mono text-xs leading-5">
                  <span className="text-faint select-none">$ </span>
                  {pretty}
                </pre>
                <Button size="xs" variant="outline" className="absolute top-2 right-2 bg-background shadow-none" onClick={() => copy(command, "Join command copied")}>
                  {copied ? <CheckIcon /> : <CopyIcon />}
                  {copied ? "Copied" : "Copy"}
                </Button>
              </div>
              {inv.warning && <p className="rounded-md border border-st-lost/30 bg-st-lost/8 px-2.5 py-1.5 text-xs text-foreground/90">{inv.warning}</p>}
              {secondary && (
                <div className="grid gap-1">
                  <span className="text-2xs text-muted-foreground">Pitlane already installed there:</span>
                  <div className="flex items-start gap-2 rounded-md border bg-subtle px-3 py-2">
                    <code className="min-w-0 flex-1 font-mono text-xs break-all">{secondary}</code>
                    <CopyButton text={secondary} label="Copy join command" message="Join command copied" />
                  </div>
                </div>
              )}
              {(inv.steps ?? []).length > 0 && (
                <ol className="list-decimal space-y-0.5 pl-4 text-2xs text-muted-foreground">
                  {(inv.steps ?? []).map((s, i) => (
                    <li key={i}>{s}</li>
                  ))}
                </ol>
              )}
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

/** Groups the flags two per line where they are short (--cpus 6 --memory 16GiB). */
function pairs(flags: string[]): string[] {
  const out: string[] = []
  for (const f of flags) {
    const last = out[out.length - 1]
    if (last && f.length < 18 && last.length < 18 && !last.includes(" --")) out[out.length - 1] = `${last} ${f}`
    else out.push(f)
  }
  return out
}

function labelList(s: string) {
  return s
    .split(/[,\s]+/)
    .map((x) => x.trim())
    .filter(Boolean)
}
