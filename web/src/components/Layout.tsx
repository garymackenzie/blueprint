import { useQueryClient } from "@tanstack/react-query";
import { LogOut } from "lucide-react";
import type { ReactNode } from "react";
import { Link, useNavigate } from "react-router";
import { signOut, type Whoami } from "../lib/api";

export function Logo({ className = "h-8 w-8" }: { className?: string }) {
  return <img src="/favicon.svg" alt="" className={className} />;
}

export function Layout({ who, children }: { who: Whoami; children: ReactNode }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const logout = async () => {
    try {
      await signOut();
    } finally {
      qc.clear();
      navigate("/login");
    }
  };
  return (
    <div className="min-h-full">
      <header className="sticky top-0 z-20 border-b border-white/5 bg-ink-950/70 backdrop-blur-xl">
        <div className="mx-auto flex h-14 max-w-7xl items-center gap-6 px-4 sm:px-6">
          <Link to="/" className="flex items-center gap-2.5">
            <Logo className="h-7 w-7" />
            <span className="text-[15px] font-semibold tracking-tight text-white">Blueprint</span>
          </Link>
          <nav className="flex items-center gap-1 text-sm">
            <Link to="/" className="rounded-md px-3 py-1.5 text-slate-300 hover:bg-white/5 hover:text-white">
              Fleet
            </Link>
            <Link to="/drift" className="rounded-md px-3 py-1.5 text-slate-300 hover:bg-white/5 hover:text-white">
              Drift
            </Link>
          </nav>
          <div className="ml-auto flex items-center gap-3">
            <div className="hidden text-right sm:block">
              <div className="text-sm text-slate-200">{who.name}</div>
              <div className="text-[11px] uppercase tracking-wider text-slate-500">
                {who.role} · {who.fleets.length ? who.fleets.join(", ") : "all fleets"}
              </div>
            </div>
            <button
              type="button"
              onClick={logout}
              title="Sign out"
              className="rounded-lg p-2 text-slate-400 ring-1 ring-white/10 hover:bg-white/5 hover:text-white"
            >
              <LogOut className="h-4 w-4" />
            </button>
          </div>
        </div>
      </header>
      <main className="mx-auto max-w-7xl px-4 py-6 sm:px-6">{children}</main>
    </div>
  );
}
