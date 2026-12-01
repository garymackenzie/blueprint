import { QueryCache, QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { BrowserRouter } from "react-router";
import { App } from "./App";
import { HubError } from "./lib/api";
import "./index.css";

const queryClient = new QueryClient({
  queryCache: new QueryCache({
    // A session that expires mid-use sends the user back to sign in.
    onError: (err) => {
      if (err instanceof HubError && err.status === 401 && location.pathname !== "/login") location.assign("/login");
    },
  }),
  defaultOptions: { queries: { refetchOnWindowFocus: true, staleTime: 2000, placeholderData: (prev: unknown) => prev } },
});

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <BrowserRouter>
        <App />
      </BrowserRouter>
    </QueryClientProvider>
  </StrictMode>,
);
