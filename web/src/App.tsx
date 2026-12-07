import { Navigate, Route, Routes } from "react-router";
import { Layout } from "./components/Layout";
import { Skeleton } from "./components/Ui";
import { HubError, useWhoami } from "./lib/api";
import { AgentPage } from "./pages/Agent";
import { DriftFleetPage, DriftFleetsPage } from "./pages/Drift";
import { DriftTargetPage } from "./pages/DriftTarget";
import { Login } from "./pages/Login";
import { Overview } from "./pages/Overview";
import { SitePage } from "./pages/Site";

export function App() {
  return (
    <Routes>
      <Route path="/login" element={<Login />} />
      <Route path="*" element={<Authed />} />
    </Routes>
  );
}

function Authed() {
  const who = useWhoami();
  if (who.isPending) {
    return (
      <div className="mx-auto max-w-7xl space-y-4 p-6">
        <Skeleton className="h-10 w-48" />
        <Skeleton className="h-64" />
      </div>
    );
  }
  if (who.error) {
    if (who.error instanceof HubError && who.error.status === 401) return <Navigate to="/login" replace />;
    return <div className="p-6 text-rose-300">Can't reach the hub: {who.error.message}</div>;
  }
  return (
    <Layout who={who.data}>
      <Routes>
        <Route path="/" element={<Overview />} />
        <Route path="/sites/:fleet/:site" element={<SitePage />} />
        <Route path="/agents/:fleet/:site/:cluster/:node" element={<AgentPage />} />
        <Route path="/drift" element={<DriftFleetsPage />} />
        <Route path="/drift/:fleet" element={<DriftFleetPage />} />
        <Route path="/drift/:fleet/:site" element={<DriftTargetPage />} />
        <Route path="*" element={<Navigate to="/" replace />} />
      </Routes>
    </Layout>
  );
}
