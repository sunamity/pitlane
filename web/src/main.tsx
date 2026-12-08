import { StrictMode } from "react"
import { createRoot } from "react-dom/client"
import { QueryCache, QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { RouterProvider } from "@tanstack/react-router"
import { Toaster } from "@/components/ui/sonner"
import { TooltipProvider } from "@/components/ui/tooltip"
import { ApiError, isForbidden } from "@/lib/api/http"
import { toastError } from "@/lib/errors"
import { ThemeProvider } from "@/lib/theme"
import { router } from "@/router"
import "./index.css"

const queryClient = new QueryClient({
  // A failed read becomes a toast with the API's message and next step (once per query); a 401
  // is the session ending, which sends the browser to the login page instead.
  queryCache: new QueryCache({
    onError: (err, query) => {
      if (err instanceof ApiError && err.status === 401) return
      if (query.meta?.showsForbidden && isForbidden(err)) return // the page explains it
      if (query.meta?.showsNotFound && err instanceof ApiError && err.status === 404) return // so does this one
      toastError(err, "Could not load data", JSON.stringify(query.queryKey))
    },
  }),
  defaultOptions: {
    queries: {
      staleTime: 10_000,
      refetchOnWindowFocus: true,
      // Don't hammer the server for errors a retry cannot fix.
      retry: (n, err) => !(err instanceof ApiError && err.status >= 400 && err.status < 500) && n < 2,
    },
  },
})

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <ThemeProvider>
      <QueryClientProvider client={queryClient}>
        <TooltipProvider>
          <RouterProvider router={router} />
          <Toaster position="bottom-right" />
        </TooltipProvider>
      </QueryClientProvider>
    </ThemeProvider>
  </StrictMode>,
)
