import { Link } from "@tanstack/react-router"
import { Page } from "@/components/shell"
import { Button } from "@/components/ui/button"

export function NotFound() {
  return (
    <Page crumbs={[{ label: "Not found" }]}>
      <div className="flex flex-col items-center gap-2 py-24 text-center">
        <p className="text-sm font-medium">Page not found</p>
        <Button asChild variant="outline" size="sm">
          <Link to="/">Go to the queue</Link>
        </Button>
      </div>
    </Page>
  )
}
